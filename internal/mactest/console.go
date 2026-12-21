package mactest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	_ "embed"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"html/template"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

type consolePolicy struct {
	Projects map[string]projectRule `json:"projects,omitempty"`
	Nodes    []string               `json:"owner_node_ids"`
	SHA256   string                 `json:"helper_sha256,omitempty"`
	Jump     *jumpPolicy            `json:"jump,omitempty"`
}

func (p *consolePolicy) valid() bool {
	if p == nil || len(p.Nodes) == 0 || p.Jump == nil && !digest.MatchString(p.SHA256) || p.Jump != nil && (!p.Jump.valid() || p.SHA256 != "" && !digest.MatchString(p.SHA256)) {
		return false
	}
	for i, id := range p.Nodes {
		if !localName.MatchString(id) || slices.Contains(p.Nodes[:i], id) {
			return false
		}
	}
	for name, rule := range p.Projects {
		if !rule.valid(name) {
			return false
		}
	}
	return true
}

func (h *host) helper(ctx context.Context, cfg *consolePolicy) string {
	if !cfg.valid() {
		return ""
	}
	const name = "mac-test-console"
	f := openHomeFile(h.home, ".config", "atelier", name)
	if f == nil {
		return ""
	}
	defer f.Close()
	st, e := f.Stat()
	if e != nil || !regular(st) || st.Mode().Perm() != 0700 || st.Size() < 1 || st.Size() > 64<<20 {
		return ""
	}
	sum := sha256.New()
	if n, err := io.Copy(sum, io.LimitReader(f, st.Size()+1)); err != nil || n != st.Size() || hex.EncodeToString(sum.Sum(nil)) != cfg.SHA256 {
		return ""
	}
	path := filepath.Join(h.home, ".config/atelier", name)
	if h.verifyHelper == nil || !h.verifyHelper(ctx, path) {
		return ""
	}
	after, e := os.Lstat(path)
	if e != nil || !os.SameFile(st, after) || after.Size() != st.Size() || !st.ModTime().Equal(after.ModTime()) {
		return ""
	}
	return path
}

func verifyConsoleHelper(ctx context.Context, path string) bool {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	cmd := exec.CommandContext(ctx, "/usr/bin/codesign", "--verify", "--strict", path)
	cmd.Env = []string{systemPath}
	return cmd.Run() == nil
}

type consoleLink struct {
	URL  string      `json:"url" doc:"Private owner controls. Never include in reports."`
	Jump *jumpStatus `json:"jump,omitempty" doc:"Private Jump Desktop handoff. Relay ready once per attempt only to the owner."`
}

//go:embed console.html
var consoleHTML string
var consoleTemplate = template.Must(template.New("guest").Parse(consoleHTML))

func (h *host) consoleRequest(ctx context.Context, p requestRef, cfg policy) (preparation, *rpc.Error) {
	unavailable := func(message string) (preparation, *rpc.Error) {
		return preparation{}, rpc.NewError(rpc.CodeUnavailable, message)
	}
	if !h.supported || p.HostID != h.id {
		return unavailable("check the selected Mac and host_id")
	}
	if !cfg.Console.valid() {
		return unavailable("ask the owner to configure trusted console devices and a Jump seed or signed helper in mac-test.json")
	}
	db, e := h.records()
	if e != nil {
		return preparation{}, e
	}
	for _, r := range db.Requests {
		if r.ID != p.ID {
			continue
		}
		if _, reason := r.changedBinding(cfg, db); reason != "" {
			return unavailable(reason)
		}
		switch {
		case r.Artifact == nil:
			return unavailable("stage a signed ZIP and repeat mac_test.prepare with expected_request_id and artifact")
		case !r.permitted(cfg):
			return unavailable("ask the owner to check the project app identity and ordered permission checks")
		}
		// A started Jump job owns its verified inputs. Status polling and
		// handoff must not keep reading the full ZIP during preparation.
		if cfg.Console.Jump != nil {
			h.admission.Lock()
			j := h.jump
			h.admission.Unlock()
			if j != nil && j.request.ID == r.ID {
				if !cfg.equal(j.cfg) || !r.matches(j.request.prepareParams) || *r.Artifact != *j.request.Artifact {
					return unavailable("approval inputs changed. Check cleanup and the original request")
				}
				return r, nil
			}
		}
		a := attendance{staging: &staging{host: h}, cfg: cfg, request: r}
		if !a.readInstaller(cfg.Console.Projects[r.Image].Installer) {
			return unavailable("check the private installer file and its owner-reviewed SHA-256 pin")
		}
		if seed := cfg.Console.Jump; seed != nil {
			if h.bridge(seed) == nil {
				return unavailable("check the private Jump bridge and its SHA-256 pin. See mac-test-setup")
			}
			if seed.Clean != cfg.SessionImage || !h.seedAvailable() {
				return unavailable("prepare the private Jump seed matching this clean image. See mac-test-setup")
			}
		} else if h.helper(ctx, cfg.Console) == "" {
			return unavailable("check the mode-0700 signed console helper and its SHA-256 pin. See mac-test-setup")
		}
		if h.requestZIP(r) == nil {
			return unavailable(restoreZIP)
		}
		return r, nil
	}
	return unavailable("check the pending request ID with mac_test.inventory")
}

func (h *host) registerConsole(s *server.Server) {
	rpc.Register(s.Registry(), rpc.Spec{Name: "mac_test.console", RequireRevision: true, Summary: "Retrieve private owner controls and Jump readiness. No VM starts.", Safety: rpc.ReadOnly, Capability: "mac_test", Examples: []rpc.Example{{Title: "Retrieve approval instructions", Params: requestRef{"HOST_ID", "REQUEST_ID"}}}}, func(ctx context.Context, p requestRef) (consoleLink, error) {
		cfg, e := h.sessionPolicy(ctx)
		if e != nil {
			return consoleLink{}, e
		}
		address := s.ConsoleAddress()
		req, err := h.consoleRequest(ctx, p, cfg)
		if err != nil {
			return consoleLink{}, err
		}
		if address == "" {
			return consoleLink{}, rpc.NewError(rpc.CodeUnavailable, "restore the private Tailscale listener on the selected Mac")
		}
		link := consoleLink{URL: "http://" + address + server.ConsolePath + p.ID}
		if cfg.Console.Jump != nil {
			status := h.jumpStatus(req)
			if status.Recovery != "" {
				return consoleLink{}, rpc.NewError(rpc.CodeUnavailable, status.Recovery)
			}
			link.Jump = &status
		}
		return link, nil
	})
	s.SetConsole(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		ref := requestRef{h.id, strings.TrimPrefix(r.URL.Path, server.ConsolePath)}
		cfg, ok := h.policy()
		if !ok || !cfg.Console.valid() || !slices.Contains(cfg.Console.Nodes, server.PersonalNode(ctx)) {
			http.NotFound(w, r)
			return
		}
		req, failure := h.consoleRequest(ctx, ref, cfg)
		if failure != nil {
			http.NotFound(w, r)
			return
		}
		if cfg.Console.Jump != nil {
			h.jumpControl(s, w, r, ref, req, cfg)
			return
		}
		if r.Method != "GET" {
			http.NotFound(w, r)
			return
		}
		if r.Header.Get("Upgrade") == "" {
			nonce := rand.Text()
			w.Header().Set("Content-Type", "text/html; charset=utf-8")
			w.Header().Set("Content-Security-Policy", "default-src 'none'; connect-src ws://"+r.Host+"; img-src blob:; style-src 'nonce-"+nonce+"'; script-src 'nonce-"+nonce+"'; frame-ancestors 'none'; base-uri 'none'; form-action 'none'")
			consoleTemplate.Execute(w, struct {
				Nonce, App, Checks, Name string
				Artifact                 *artifact
			}{nonce, req.AppName, strings.Join(req.Permissions, ", "), req.Image, req.Artifact})
			return
		}
		if r.Header.Get("Origin") != "http://"+r.Host || !s.ConsoleAuthorized(ctx) {
			w.Header().Set("Connection", "close")
			http.NotFound(w, r)
			return
		}
		conn, e := websocket.Accept(w, r, nil)
		if e != nil {
			return
		}
		defer conn.CloseNow()
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		idle := h.consoleIdle
		if idle <= 0 {
			idle = 2 * time.Minute
		}
		v := &viewer{reauthorize: func() bool { return ctx.Err() == nil && s.ConsoleAuthorized(ctx) }, idle: idle, ctx: ctx, end: cancel, conn: conn, policy: cfg, events: make(chan []byte, 32)}
		session, err := h.startAttendance(ctx, s.Jobs(), ref, v)
		if err != nil {
			conn.Close(websocket.StatusTryAgainLater, "Check slot and approval status")
			return
		}
		go v.read()
		tick := time.NewTicker(3 * time.Second)
		defer tick.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
				current, ok := h.policy()
				if !ok || !cfg.equal(current) || !s.ConsoleAuthorized(ctx) || v.ready.Load() && time.Since(time.Unix(0, v.last.Load())) >= v.idle {
					return
				}
				// Base verification and guest boot can leave a mobile socket
				// silent for over 30 seconds. Only send fixed, public labels.
				if !v.ready.Load() {
					snapshot, err := s.Jobs().Get(session.JobID, false)
					if err != nil || snapshot.Progress != nil && !v.sendStartup(snapshot.Progress.Message) {
						return
					}
				}
			}
		}
	}))
}

func (v *viewer) sendStartup(step string) bool {
	status := "Preparing the offline Mac…"
	switch step {
	case "verify_clean_base":
		status = "Verifying the clean image…"
	case "launch_tart", "guest_agent_aqua":
		status = "Starting the offline Mac…"
	case "stage_reviewed_inputs":
		status = "Preparing the approval prompt…"
	}
	ctx, cancel := context.WithTimeout(v.ctx, 3*time.Second)
	defer cancel()
	return v.conn.Write(ctx, websocket.MessageText, []byte(status)) == nil
}

// The browser never obtains an exec channel. Only small, typed input
// records reach the helper. Captures and input never go through a job.
type viewer struct {
	jump        *jumpSession
	reauthorize func() bool
	idle        time.Duration
	last        atomic.Int64
	ctx         context.Context
	end         context.CancelFunc
	conn        *websocket.Conn
	policy      policy
	ready       atomic.Bool
	events      chan []byte
	done        func() bool
}

type inputEvent struct {
	Type   string  `json:"type"`
	Action string  `json:"action"`
	Code   string  `json:"code"`
	Key    string  `json:"key"`
	Text   string  `json:"text"`
	X      float64 `json:"x"`
	Y      float64 `json:"y"`
	DY     float64 `json:"dy"`
	Shift  bool    `json:"shift"`
	Ctrl   bool    `json:"ctrl"`
	Alt    bool    `json:"alt"`
	Meta   bool    `json:"meta"`
}

func (e inputEvent) valid() bool {
	if e.X < 0 || e.X > 1 || e.Y < 0 || e.Y > 1 || len(e.Code) > 40 || len(e.Key) > 32 || len(e.Text) > 1 {
		return false
	}
	switch e.Type {
	case "pointer":
		return e.Action == "up" || e.Action == "down" || e.Action == "move"
	case "scroll":
		return e.DY >= -1000 && e.DY <= 1000
	case "key":
		return e.Code != "" && (e.Action == "up" || e.Action == "down")
	case "text":
		return len(e.Text) == 1 && e.Text[0] >= 32 && e.Text[0] < 127
	}
	return false
}
func (v *viewer) read() {
	defer v.end()
	v.conn.SetReadLimit(1024)
	for {
		kind, b, err := v.conn.Read(v.ctx)
		if err != nil || kind != websocket.MessageText || !v.ready.Load() {
			return
		}
		var e inputEvent
		if json.Unmarshal(b, &e) != nil || !e.valid() {
			return
		}
		v.last.Store(time.Now().UnixNano())
		data, _ := json.Marshal(e)
		if len(data) >= 1024 {
			return
		}
		select {
		case v.events <- append(data, '\n'):
		case <-v.ctx.Done():
			return
		}
	}
}

// Only the launched helper receives these pipes. Losing the service
// closes its stdin. EOF is also the helper's independent shutdown signal.
func (v *viewer) attach(cmd *exec.Cmd) *os.File {
	in, err := cmd.StdinPipe()
	if err != nil {
		return nil
	}
	out, writer, err := os.Pipe()
	if err != nil {
		in.Close()
		return nil
	}
	cmd.Stdout = writer
	go func() {
		defer v.end()
		defer out.Close()

		tick := time.NewTicker(200 * time.Millisecond)
		defer tick.Stop()
		v.stream(in, out, tick.C)
	}()
	return writer
}

func (v *viewer) stream(in io.Writer, out io.Reader, ticks <-chan time.Time) {
	// Do not close stdin on Done. The guest still needs to shut down.
	// Finish reading an outstanding frame without forwarding it on
	// disconnect. Closing the pipe mid-frame could interrupt shutdown.
	for {
		select {
		case <-v.ctx.Done():
			return
		case data := <-v.events:
			if v.ctx.Err() != nil {
				return
			}
			if _, err := in.Write(data); err != nil {
				return
			}
		case <-ticks:
			if !v.ready.Load() {
				continue
			}
			if v.ctx.Err() != nil {
				return
			}
			if _, err := io.WriteString(in, "{\"type\":\"frame\"}\n"); err != nil {
				return
			}
			var n uint32
			if binary.Read(out, binary.BigEndian, &n) != nil || n > 4<<20 {
				return
			}
			if n == 0 {
				continue
			}
			frame := make([]byte, n)
			if _, err := io.ReadFull(out, frame); err != nil || v.ctx.Err() != nil {
				return
			}
			ctx, cancel := context.WithTimeout(v.ctx, 5*time.Second)
			err := v.conn.Write(ctx, websocket.MessageBinary, frame)
			cancel()
			if err != nil {
				return
			}
		}
	}
}

// A project rule is a standing owner choice of app identity, reviewed
// installer and checks. It never authorizes a particular ZIP by itself.
// The owner reviews that pin in the browser and confirms inside the guest.
type projectRule struct {
	AppName   string   `json:"app_name"`
	TeamID    string   `json:"team_id"`
	BundleID  string   `json:"bundle_id"`
	Checks    []string `json:"checks"`
	Installer string   `json:"installer_sha256"`
}

func (p projectRule) valid(name string) bool {
	return validApprovalName(name) && appName.MatchString(p.AppName) && teamID.MatchString(p.TeamID) &&
		len(p.BundleID) <= 200 && bundleID.MatchString(p.BundleID) && validChecks(p.Checks) && digest.MatchString(p.Installer)
}

func (p projectRule) changes(old projectRule) string {
	var changes []string
	if p.AppName != old.AppName || p.TeamID != old.TeamID || p.BundleID != old.BundleID {
		changes = append(changes, "app signing identity")
	}
	if !slices.Equal(p.Checks, old.Checks) {
		changes = append(changes, "permission checks")
	}
	if p.Installer != old.Installer {
		changes = append(changes, "reviewed installer")
	}
	return strings.Join(changes, ", ")
}

type activation struct {
	Rule  projectRule `json:"rule"`
	Image string      `json:"image"`
}

func (r preparation) permitted(cfg policy) bool {
	if !cfg.Console.valid() || r.Artifact == nil || r.Clean != cfg.SessionImage {
		return false
	}
	p, ok := cfg.Console.Projects[r.Image]
	return ok && r.AppName == p.AppName && r.TeamID == p.TeamID && r.BundleID == p.BundleID && slices.Equal(r.Permissions, p.Checks) && digest.MatchString(p.Installer)
}

// The activation index is separate from the operator's policy so an
// interrupted install cannot overwrite changes or restore a revoked grant.
func (h *host) resolveActivations(p *policy) bool {
	if p.Console == nil {
		return true
	}
	if !p.Console.valid() || slices.Contains(p.Console.Nodes, p.Peer) {
		return false
	}
	if len(p.Console.Projects) == 0 {
		return true
	}
	for name := range p.Console.Projects {
		if _, manual := p.Approvals[name]; manual {
			return false
		}
	}
	// Broken request storage disables named sessions at admission. It
	// must not prevent use of the independently configured clean image.
	db, e := h.records()
	if e != nil {
		return true
	}
	for name, rule := range p.Console.Projects {
		installed, ok := db.Active[name]
		if !ok || rule.changes(installed.Rule) != "" {
			continue
		}
		if p.Approvals == nil {
			p.Approvals = make(map[string]approval)
		}
		p.Approvals[name] = approval{installed.Image, rule.TeamID, rule.BundleID, rule.Checks}
	}
	return true
}
