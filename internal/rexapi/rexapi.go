// Package rexapi serves rex.*: what runs in Rex, the terminal multiplexer,
// on this machine, over the API. rex.sessions lists Rex's sessions, their
// windows and blocks, with each terminal's title, working directory and the
// agent status its programs report with OSC 7501; rex.status sums that up;
// rex.focus focuses a window or block. Rex stays the terminal UI: Atelier
// only looks, and focuses.
//
// Everything goes through Rex's control API (`rex api call`), never starting
// a Rex server. The rex capability is live while one answers.
package rexapi

import (
	"context"
	"errors"
	"net/url"
	"regexp"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/rex"
	"github.com/jeremytondo/atelier/internal/probe"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

const (
	// capability is rex.*'s capability, live while a Rex server answers.
	capability = "rex"
	// probeTTL is how long the server trusts its last check of Rex.
	probeTTL = 15 * time.Second
	// probeTimeout bounds that check.
	probeTimeout = 3 * time.Second
	// fanOut bounds the rex calls in flight while reading sessions.
	fanOut = 8
	// readTimeout bounds rex.sessions and rex.status, unless the caller's
	// deadline is sooner.
	readTimeout = 15 * time.Second
)

// Client calls Rex's control API. rex.CLI is the real one.
type Client interface {
	// Call calls method with args and decodes its JSON result into result,
	// failing with rex.ErrNotInstalled, rex.ErrNotRunning, a *rex.Error, or
	// ctx's error.
	Call(ctx context.Context, method string, args, result any) error
}

// Config configures rex.*.
type Config struct {
	// Client calls Rex. It defaults to running rex; tests replace it, so
	// they never touch the user's Rex.
	Client Client
}

// Agent is what the programs in a terminal last reported with OSC 7501,
// summed up as its most pressing record.
type Agent struct {
	Record
	Records []Record `json:"records,omitempty" doc:"Every record, root first and each parent before its children, when there's more than one."`
}

// Record is one OSC 7501 status record.
type Record struct {
	ID        string    `json:"id,omitempty" doc:"The record's ID, with a slash between parent and child, as in build/test; absent for the root record."`
	State     string    `json:"state" doc:"idle, working, done, blocked (waiting for the user) or error."`
	Kind      string    `json:"kind,omitempty" doc:"What a blocked program waits for: permission, question or auth."`
	App       string    `json:"app,omitempty" doc:"The program that reported it, such as claude or cargo."`
	Title     string    `json:"title,omitempty" doc:"A short label from the program, such as a task's name. Plain text."`
	Message   string    `json:"message,omitempty" doc:"One line from the program on what it's doing. Plain text."`
	Progress  *int      `json:"progress,omitempty" doc:"Percent done, when a working or blocked program reports it."`
	UpdatedAt time.Time `json:"updated_at" doc:"When Rex received the report."`
}

// Block is a block in a window: a terminal, or another kind of Rex block.
type Block struct {
	ID       string `json:"id" doc:"The block's ID, block:<uuid>, which rex.focus takes."`
	Label    string `json:"label,omitempty"`
	Creator  string `json:"creator,omitempty" doc:"What made it: com.superlogical.terminal for a terminal."`
	Focused  bool   `json:"focused" doc:"Whether it's its window's focused block."`
	Floating bool   `json:"floating,omitempty" doc:"Whether it's in a floating layer rather than the window's layout."`
	Remote   bool   `json:"remote,omitempty" doc:"Whether it runs on another machine or account than the Rex server, so its cwd isn't this machine's."`
	Title    string `json:"title,omitempty" doc:"A terminal's title, as a program last set it."`
	Cwd      string `json:"cwd,omitempty" doc:"The working directory a terminal's program last reported (OSC 7)."`
	Agent    *Agent `json:"agent,omitempty" doc:"What the terminal's programs report with OSC 7501; absent when none has."`
}

// Window is a session's window, a tab in Rex.app.
type Window struct {
	ID     string  `json:"id" doc:"The window's ID, window:<uuid>, which rex.focus takes."`
	Label  string  `json:"label,omitempty"`
	Active bool    `json:"active" doc:"Whether it's the window its session shows."`
	Blocks []Block `json:"blocks" doc:"Its blocks, the layout's first, then each floating layer's, back to front."`
}

// Session is a Rex session.
type Session struct {
	ID      string   `json:"id" doc:"The session's ID, session:<uuid>, which rex.focus takes."`
	Label   string   `json:"label,omitempty"`
	Windows []Window `json:"windows" doc:"Its windows, in tab order."`
}

// Sessions is rex.sessions's result.
type Sessions struct {
	Sessions []Session `json:"sessions" doc:"Every session, in Rex's order."`
}

// Agents counts terminals by their agent's state.
type Agents struct {
	Working int `json:"working"`
	Blocked int `json:"blocked" doc:"Waiting for the user: a permission, a question or credentials."`
	Error   int `json:"error"`
	Done    int `json:"done"`
	Idle    int `json:"idle"`
}

// Status is rex.status's result.
type Status struct {
	Version     string    `json:"version" doc:"The Rex server's version."`
	APIRevision int       `json:"api_revision" doc:"The revision of Rex's control API it speaks."`
	Platform    string    `json:"platform,omitempty" doc:"Such as linux_amd64 or darwin_arm64."`
	PID         int       `json:"pid,omitempty"`
	StartedAt   time.Time `json:"started_at,omitzero"`
	Sessions    int       `json:"sessions"`
	Windows     int       `json:"windows"`
	Blocks      int       `json:"blocks"`
	Agents      Agents    `json:"agents" doc:"Terminals whose programs report an OSC 7501 status, by its most pressing state."`
}

// FocusParams are rex.focus's params.
type FocusParams struct {
	Session string `json:"session" doc:"The session's ID, session:<uuid>, from rex.sessions."`
	Window  string `json:"window,omitempty" doc:"The window to make active, window:<uuid>. Give window or block."`
	Block   string `json:"block,omitempty" doc:"The block to focus, block:<uuid>; its window becomes active. Give window or block."`
}

// Focused is rex.focus's result.
type Focused struct {
	Focused bool        `json:"focused"`
	Target  FocusParams `json:"target" doc:"What was focused."`
}

// svc serves rex.*.
type svc struct {
	client Client
	// probe checks that a Rex server answers.
	probe *probe.Cached
	// readTimeout is readTimeout, or less in tests.
	readTimeout time.Duration
}

// Register adds rex.*, all needing its capability, rex, to srv, with rex
// live while a Rex server answers.
func Register(srv *server.Server, cfg Config) {
	if cfg.Client == nil {
		cfg.Client = &rex.CLI{}
	}
	s := newSvc(srv.Context(), cfg.Client)
	srv.AddCapability(capability, func(context.Context) bool { return s.probe.Live() })
	s.register(srv.Registry())
}

func newSvc(life context.Context, client Client) *svc {
	s := &svc{client: client, readTimeout: readTimeout}
	// Rex missing or stopped is an answer, not an error, so nothing is
	// logged.
	s.probe = &probe.Cached{TTL: probeTTL, Timeout: probeTimeout, Life: life, Check: func(ctx context.Context) bool {
		var v rex.Version
		return client.Call(ctx, rex.MethodServerVersion, nil, &v) == nil
	}}
	return s
}

// gone forgets the last check once a call finds Rex gone, so the
// capability drops at once rather than when the check expires.
func (s *svc) gone(err error) {
	if errors.Is(err, rex.ErrNotRunning) || errors.Is(err, rex.ErrNotInstalled) {
		s.probe.Reset()
	}
}

func (s *svc) register(reg *rpc.Registry) {
	updated := time.Date(2026, 12, 3, 9, 41, 7, 0, time.UTC)
	sessions := Sessions{Sessions: []Session{{
		ID: "session:01a22771-ea37-795a-b0fd-5c4e6465bccd", Label: "atelier",
		Windows: []Window{{
			ID: "window:01a22771-ea4d-763f-94c2-95f983605986", Label: "editor", Active: true,
			Blocks: []Block{
				{
					ID: "block:01a22771-ea37-7ca4-b579-f8f151929c77", Label: "shell", Creator: rex.TerminalCreator, Focused: true,
					Title: "claude", Cwd: "/home/me/Projects/atelier",
					Agent: &Agent{Record: Record{State: "blocked", Kind: "permission", App: "claude", Message: "Allow Bash: go test ./...?", UpdatedAt: updated}},
				},
				{ID: "block:01a23194-cbb1-79dc-8e98-bd9b697f5cea", Label: "logs", Creator: rex.TerminalCreator, Cwd: "/home/me/Projects/atelier"},
			},
		}},
	}}}

	rpc.Register(reg, rpc.Spec{
		Name:    "rex.sessions",
		Summary: "List Rex's sessions, their windows and blocks, with each terminal's title, cwd and OSC 7501 agent status.",
		Description: "Reads Rex's control API: session.list, then session.view for each session, then each terminal block's program_status, pwd and title, within 15 seconds. " +
			"A terminal's agent is the most pressing of the records its programs reported with OSC 7501: blocked first, then error, working, done and idle, the newest among equals.",
		Notes: []string{
			"Only blocks in a window are listed, not detached ones.",
			"A block whose details can't be read, such as one closed meanwhile, is listed without them.",
			"Rex stays the terminal UI: use rex.focus to bring a terminal forward, and Rex itself to type in it.",
		},
		Examples: []rpc.Example{
			{Title: "One session, with an agent waiting for permission", Params: struct{}{}, Result: sessions},
		},
		Safety:     rpc.ReadOnly,
		Capability: capability,
	}, func(ctx context.Context, _ struct{}) (Sessions, error) {
		list, _, err := s.sessions(ctx, true)
		if err != nil {
			return Sessions{}, err
		}
		return Sessions{Sessions: list}, nil
	})

	rpc.Register(reg, rpc.Spec{
		Name:        "rex.status",
		Summary:     "Report the Rex server's version, how many sessions, windows and blocks it has, and its terminals' agents by state.",
		Description: "Reads Rex's control API, as rex.sessions does but without titles and cwds, and sums it up. The rex capability is live while a Rex server answers, so without one this fails with not_supported.",
		Examples: []rpc.Example{{Title: "Rex running", Params: struct{}{}, Result: Status{
			Version: "0.1.0-snapshot.2714", APIRevision: 27, Platform: "linux_amd64", PID: 13257,
			StartedAt: time.Date(2026, 11, 29, 12, 55, 24, 0, time.UTC),
			Sessions:  1, Windows: 1, Blocks: 2, Agents: Agents{Blocked: 1},
		}}},
		Safety:     rpc.ReadOnly,
		Capability: capability,
	}, s.status)

	rpc.Register(reg, rpc.Spec{
		Name:        "rex.focus",
		Summary:     "Focus a Rex window or block, bringing it forward for whoever is attached to its session.",
		Description: "Calls Rex's session.focus_window or session.focus_block. Focusing a block also makes its window the active one. It takes IDs from rex.sessions, not labels.",
		Notes: []string{
			"Give session and exactly one of window or block. An ID that isn't one, such as a label, fails with bad_request naming the field; one Rex doesn't know fails with not_found.",
		},
		Examples: []rpc.Example{
			{
				Title:  "Focus a terminal",
				Params: FocusParams{Session: "session:01a22771-ea37-795a-b0fd-5c4e6465bccd", Block: "block:01a22771-ea37-7ca4-b579-f8f151929c77"},
				Result: Focused{Focused: true, Target: FocusParams{Session: "session:01a22771-ea37-795a-b0fd-5c4e6465bccd", Block: "block:01a22771-ea37-7ca4-b579-f8f151929c77"}},
			},
			{
				Title:  "Switch to a window",
				Params: FocusParams{Session: "session:01a22771-ea37-795a-b0fd-5c4e6465bccd", Window: "window:01a22771-ea4d-763f-94c2-95f983605986"},
				Result: Focused{Focused: true, Target: FocusParams{Session: "session:01a22771-ea37-795a-b0fd-5c4e6465bccd", Window: "window:01a22771-ea4d-763f-94c2-95f983605986"}},
			},
		},
		Safety:     rpc.Mutating,
		Capability: capability,
	}, s.focus)
}

// status is rex.status.
func (s *svc) status(ctx context.Context, _ struct{}) (Status, error) {
	ctx, cancel := context.WithTimeout(ctx, s.readTimeout)
	defer cancel()
	var v rex.Version
	if err := s.call(ctx, rex.MethodServerVersion, nil, &v); err != nil {
		return Status{}, err
	}
	list, st, err := s.sessions(ctx, false)
	if err != nil {
		return Status{}, err
	}
	res := Status{
		Version: v.RexVersion, APIRevision: v.APIRevision, Platform: v.Platform,
		PID: st.PID, StartedAt: st.StartedAt, Sessions: len(list),
	}
	for _, sess := range list {
		res.Windows += len(sess.Windows)
		for _, w := range sess.Windows {
			res.Blocks += len(w.Blocks)
			for _, b := range w.Blocks {
				if b.Agent == nil {
					continue
				}
				switch b.Agent.State {
				case "working":
					res.Agents.Working++
				case "blocked":
					res.Agents.Blocked++
				case "error":
					res.Agents.Error++
				case "done":
					res.Agents.Done++
				default:
					res.Agents.Idle++
				}
			}
		}
	}
	return res, nil
}

// sessions reads every session's view, and each terminal's agent, from
// Rex, along with the server's status; with details, also each terminal's
// cwd and title. A session or block closed meanwhile is left out or
// listed without its details; any other failure fails it all.
func (s *svc) sessions(ctx context.Context, details bool) ([]Session, rex.ServerStatus, error) {
	ctx, cancel := context.WithTimeout(ctx, s.readTimeout)
	defer cancel()
	var st rex.ServerStatus
	if err := s.call(ctx, rex.MethodServerStatus, nil, &st); err != nil {
		return nil, st, err
	}
	var list rex.SessionList
	if err := s.call(ctx, rex.MethodSessionList, nil, &list); err != nil {
		return nil, st, err
	}
	views := make([]*rex.View, len(list.Sessions))
	err := each(ctx, len(list.Sessions), func(ctx context.Context, i int) error {
		var v rex.View
		err := s.client.Call(ctx, rex.MethodSessionView, rex.SessionArgs{SessionID: list.Sessions[i].SessionID}, &v)
		if err == nil {
			views[i] = &v
		}
		return ignoreGone(err)
	})
	if err != nil {
		return nil, st, s.rpcError(err)
	}

	out := []Session{}
	for _, v := range views {
		if v == nil {
			continue // closed since it was listed
		}
		sess := Session{ID: v.SessionID, Label: v.Label, Windows: []Window{}}
		for _, w := range v.Windows {
			win := Window{ID: w.WindowID, Label: w.Label, Active: w.WindowID == v.ActiveWindowID, Blocks: []Block{}}
			for _, l := range w.Layers {
				for _, b := range l.Blocks {
					win.Blocks = append(win.Blocks, Block{
						ID: b.BlockID, Label: b.Label, Creator: b.CreatorName,
						Focused:  b.BlockID == w.FocusedBlockID,
						Floating: l.Kind == "floating",
						Remote:   b.HostID != "" && st.HostID != "" && b.HostID != st.HostID,
					})
				}
			}
			sess.Windows = append(sess.Windows, win)
		}
		out = append(out, sess)
	}
	// Point at each terminal now the slices are final, and read its
	// details.
	var reads []func(context.Context) error
	for i := range out {
		for j := range out[i].Windows {
			for k := range out[i].Windows[j].Blocks {
				b := &out[i].Windows[j].Blocks[k]
				if b.Creator != rex.TerminalCreator {
					continue
				}
				id := out[i].ID
				reads = append(reads, blockMethod(s, id, b.ID, rex.BlockProgramStatus, func(ps rex.ProgramStatus) { b.Agent = agentOf(ps.Records) }))
				if details {
					reads = append(reads,
						blockMethod(s, id, b.ID, rex.BlockPwd, func(p rex.Pwd) { b.Cwd = cwdOf(p.Pwd) }),
						blockMethod(s, id, b.ID, rex.BlockTitle, func(t rex.Title) { b.Title = t.Title }),
					)
				}
			}
		}
	}
	if err := each(ctx, len(reads), func(ctx context.Context, i int) error { return reads[i](ctx) }); err != nil {
		return nil, st, s.rpcError(err)
	}
	return out, st, nil
}

// blockMethod is a read of a terminal block's method, passing its result
// to set. A block closed meanwhile is no failure: it's left without.
func blockMethod[T any](s *svc, session, block, method string, set func(T)) func(context.Context) error {
	return func(ctx context.Context) error {
		var res T
		err := s.client.Call(ctx, rex.MethodBlockMethod, rex.BlockMethodArgs{SessionID: session, BlockID: block, Method: method}, &res)
		if err == nil {
			set(res)
		}
		return ignoreGone(err)
	}
}

// urgency ranks the OSC 7501 states, most pressing first. Rex says to read
// a state it doesn't know as idle.
var urgency = map[string]int{"blocked": 0, "error": 1, "working": 2, "done": 3, "idle": 4}

// agentOf sums up a terminal's OSC 7501 records as the most pressing one,
// the newest among equals, or nil when there are none.
func agentOf(records []rex.StatusRecord) *Agent {
	if len(records) == 0 {
		return nil
	}
	all := make([]Record, len(records))
	top := 0
	for i, r := range records {
		all[i] = recordOf(r)
		a, b := urgency[all[i].State], urgency[all[top].State]
		if a < b || a == b && all[i].UpdatedAt.After(all[top].UpdatedAt) {
			top = i
		}
	}
	agent := &Agent{Record: all[top]}
	if len(all) > 1 {
		agent.Records = all
	}
	return agent
}

func recordOf(r rex.StatusRecord) Record {
	state := r.State
	if _, ok := urgency[state]; !ok {
		state = "idle"
	}
	kind := r.Kind
	if kind != "permission" && kind != "question" && kind != "auth" {
		kind = ""
	}
	app := r.EffectiveApp
	if app == "" {
		app = r.App
	}
	return Record{ID: r.ID, State: state, Kind: kind, App: app, Title: r.Title, Message: r.Msg, Progress: r.Progress, UpdatedAt: r.UpdatedAt}
}

// cwdOf is the path in a reported directory, a file:// URL (OSC 7) or a
// plain path.
func cwdOf(pwd string) string {
	if u, err := url.Parse(pwd); err == nil && u.Scheme == "file" {
		return u.Path
	}
	return pwd
}

// Rex's IDs, as session.view gives them: a kind, a colon and a UUID-like
// tail. Nothing else reaches Rex from rex.focus.
var (
	sessionID = regexp.MustCompile(`^session:[0-9A-Za-z-]{1,64}$`)
	windowID  = regexp.MustCompile(`^window:[0-9A-Za-z-]{1,64}$`)
	blockID   = regexp.MustCompile(`^block:[0-9A-Za-z-]{1,64}$`)
)

func validateFocus(p FocusParams) error {
	if !sessionID.MatchString(p.Session) {
		return rpc.Errorf(rpc.CodeBadRequest, "session must be a session's ID, session:<uuid>, from rex.sessions; not %q", p.Session).WithField("session")
	}
	switch {
	case p.Window == "" && p.Block == "":
		return rpc.NewError(rpc.CodeBadRequest, "give window or block to focus").WithField("block")
	case p.Window != "" && p.Block != "":
		return rpc.NewError(rpc.CodeBadRequest, "give window or block to focus, not both").WithField("window")
	case p.Window != "" && !windowID.MatchString(p.Window):
		return rpc.Errorf(rpc.CodeBadRequest, "window must be a window's ID, window:<uuid>, from rex.sessions; not %q", p.Window).WithField("window")
	case p.Block != "" && !blockID.MatchString(p.Block):
		return rpc.Errorf(rpc.CodeBadRequest, "block must be a block's ID, block:<uuid>, from rex.sessions; not %q", p.Block).WithField("block")
	}
	return nil
}

// focus is rex.focus.
func (s *svc) focus(ctx context.Context, p FocusParams) (Focused, error) {
	if err := validateFocus(p); err != nil {
		return Focused{}, err
	}
	method, args, field := rex.MethodFocusBlock, any(rex.FocusBlockArgs{SessionID: p.Session, BlockID: p.Block}), "block"
	if p.Window != "" {
		method, args, field = rex.MethodFocusWindow, rex.FocusWindowArgs{SessionID: p.Session, WindowID: p.Window}, "window"
	}
	if err := s.client.Call(ctx, method, args, nil); err != nil {
		var rerr *rex.Error
		if errors.As(err, &rerr) {
			switch rerr.Code {
			case "session_not_found":
				return Focused{}, rpc.Errorf(rpc.CodeNotFound, "Rex has no session %s", p.Session).WithField("session")
			case "not_found":
				return Focused{}, rpc.Errorf(rpc.CodeNotFound, "Rex has no %s %s in session %s", field, p.Block+p.Window, p.Session).WithField(field)
			}
		}
		return Focused{}, s.rpcError(err)
	}
	return Focused{Focused: true, Target: p}, nil
}

// call calls Rex, as an API error when it fails.
func (s *svc) call(ctx context.Context, method string, args, result any) error {
	if err := s.client.Call(ctx, method, args, result); err != nil {
		return s.rpcError(err)
	}
	return nil
}

// rpcError is a failed call to Rex as an API error. Rex gone is
// unavailable; ctx's end is left as is, so a deadline is a timeout.
func (s *svc) rpcError(err error) error {
	s.gone(err)
	var rerr *rex.Error
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return err
	case errors.Is(err, rex.ErrNotRunning):
		return rpc.NewError(rpc.CodeUnavailable, "Rex isn't running")
	case errors.Is(err, rex.ErrNotInstalled):
		return rpc.NewError(rpc.CodeUnavailable, "Rex isn't installed")
	case errors.As(err, &rerr) && (rerr.Code == "not_found" || rerr.Code == "session_not_found"):
		return rpc.Errorf(rpc.CodeNotFound, "%s", rerr.Message)
	case errors.As(err, &rerr) && rerr.Code == "bad_request":
		return rpc.Errorf(rpc.CodeBadRequest, "%s", rerr.Message)
	}
	return rpc.Errorf(rpc.CodeUnavailable, "%v", err)
}

// ignoreGone is err, or nil when it's Rex reporting a session or block
// gone, or a block without the method.
func ignoreGone(err error) error {
	var rerr *rex.Error
	if errors.As(err, &rerr) && (rerr.Code == "session_not_found" || rerr.Code == "not_found" || rerr.Code == "method_not_found") {
		return nil
	}
	return err
}

// each runs f(ctx, 0) to f(ctx, n-1), fanOut at a time, and returns once
// all it started have. It starts no more once ctx is done or one fails,
// which cancels the rest, and returns the first failure, or ctx's error.
func each(ctx context.Context, n int, f func(ctx context.Context, i int) error) error {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	sem := make(chan struct{}, fanOut)
	var (
		wg    sync.WaitGroup
		once  sync.Once
		first error
	)
	for i := range n {
		select {
		case sem <- struct{}{}:
		case <-ctx.Done():
		}
		if ctx.Err() != nil {
			break
		}
		wg.Go(func() {
			defer func() { <-sem }()
			if err := f(ctx, i); err != nil {
				once.Do(func() { first = err; cancel() })
			}
		})
	}
	wg.Wait()
	if first != nil {
		return first
	}
	return ctx.Err()
}
