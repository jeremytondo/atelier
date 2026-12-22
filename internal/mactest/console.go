package mactest

import (
	"context"
	"net/http"
	"slices"
	"strings"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

const setupJump = "ask the owner to configure console.jump in mac-test.json using mac-test-setup, then retry the same request"

type consolePolicy struct {
	Projects map[string]projectRule `json:"projects,omitempty"`
	Nodes    []string               `json:"owner_node_ids"`
	SHA256   string                 `json:"helper_sha256,omitempty"` // Accept revision 13 policy during migration. Never execute the helper.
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

type consoleLink struct {
	URL  string      `json:"url" doc:"Private owner controls. Never include in reports."`
	Jump *jumpStatus `json:"jump,omitempty" doc:"Private Jump Desktop handoff. Relay ready once per attempt only to the owner."`
}

func (h *host) consoleRequest(p requestRef, cfg policy) (preparation, *rpc.Error) {
	unavailable := func(message string) (preparation, *rpc.Error) {
		return preparation{}, rpc.NewError(rpc.CodeUnavailable, message)
	}
	if !h.supported || p.HostID != h.id {
		return unavailable("check the selected Mac and host_id")
	}
	if !cfg.Console.valid() {
		return unavailable("ask the owner to configure trusted owner devices and console.jump in mac-test.json. See mac-test-setup")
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
		case cfg.Console.Jump == nil:
			return unavailable(setupJump)
		case !r.permitted(cfg):
			return unavailable("ask the owner to check the project app identity and ordered permission checks")
		}
		// A started Jump job owns its verified inputs. Status polling and
		// handoff must not keep reading the full ZIP during preparation.
		h.admission.Lock()
		j := h.jump
		h.admission.Unlock()
		if j != nil && j.request.ID == r.ID {
			if !cfg.equal(j.cfg) || !r.matches(j.request.prepareParams) || *r.Artifact != *j.request.Artifact {
				return unavailable("approval inputs changed. Check cleanup and the original request")
			}
			return r, nil
		}
		a := attendance{staging: &staging{host: h}, cfg: cfg, request: r}
		if !a.readInstaller(cfg.Console.Projects[r.Image].Installer) {
			return unavailable("check the private installer file and its owner-reviewed SHA-256 pin")
		}
		seed := cfg.Console.Jump
		if h.bridge(seed) == nil {
			return unavailable("check the private Jump bridge and its SHA-256 pin. See mac-test-setup")
		}
		if seed.Clean != cfg.SessionImage || !h.seedAvailable() {
			return unavailable("prepare the private Jump seed matching this clean image. See mac-test-setup")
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
		req, err := h.consoleRequest(p, cfg)
		if err != nil {
			return consoleLink{}, err
		}
		if address == "" {
			return consoleLink{}, rpc.NewError(rpc.CodeUnavailable, "restore the private Tailscale listener on the selected Mac")
		}
		status := h.jumpStatus(req)
		if status.Recovery != "" {
			return consoleLink{}, rpc.NewError(rpc.CodeUnavailable, status.Recovery)
		}
		return consoleLink{URL: "http://" + address + server.ConsolePath + p.ID, Jump: &status}, nil
	})
	s.SetConsole(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ctx := r.Context()
		ref := requestRef{h.id, strings.TrimPrefix(r.URL.Path, server.ConsolePath)}
		cfg, ok := h.policy()
		if !ok || !cfg.Console.valid() || !slices.Contains(cfg.Console.Nodes, server.PersonalNode(ctx)) {
			http.NotFound(w, r)
			return
		}
		req, failure := h.consoleRequest(ref, cfg)
		if failure != nil {
			http.NotFound(w, r)
			return
		}
		h.jumpControl(s, w, r, ref, req, cfg)
	}))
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
	if !cfg.Console.valid() || cfg.Console.Jump == nil || r.Artifact == nil || r.Clean != cfg.SessionImage {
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
