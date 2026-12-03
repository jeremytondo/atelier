// Package serviceapi serves service.*: the user services Atelier manages on
// this machine, over the API. service.list reads their state;
// service.restart restarts one as an op; service.logs streams one's log as
// an op's log lines.
//
// Only the services in the table below can be touched, each by its fixed
// unit or label: a name outside it is not_found, and never reaches
// systemctl, launchctl, journalctl or tail.
//
//	name     Linux (systemd user unit)   macOS (launchd label, gui/<uid> domain)
//	atelier  atelier.service             dev.atelier.server
//	rex      rex.service                 none: rex installs no LaunchAgent
//	t3       t3code.service              com.t3tools.t3code.service
//
// Logs come from the journal, except where a service writes its own file:
// t3 sends its output to $T3CODE_HOME/userdata/logs/boot-service.log
// (~/.t3 unless $T3CODE_HOME is an absolute path) on both platforms, and Atelier on macOS to
// ~/Library/Logs/Atelier/server.log. On Linux, a missing file falls back
// to the journal. The macOS names are t3's and our own
// installers'; rex documents service setup for Linux and Windows only.
//
// The methods need the platform's service manager: the systemd capability
// on Linux, live while systemd's user manager answers, or the launchd
// capability on macOS, live while launchctl can read the user's gui domain.
// Elsewhere neither exists, so the methods are not_supported.
package serviceapi

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/op"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/service"
)

const (
	// probeTTL is how long the server trusts its last check of the service
	// manager.
	probeTTL = 30 * time.Second
	// probeTimeout bounds that check.
	probeTimeout = 5 * time.Second
	// DefaultLines and MaxLines bound service.logs's lines. MaxLines is
	// what an op's log keeps.
	DefaultLines = 200
	MaxLines     = 2000
	// MaxFollow is how long service.logs follows a log before it ends on
	// its own, so a follow nobody cancels doesn't run forever.
	MaxFollow = time.Hour
	// selfRestartDelay is how long restarting atelier waits before acting,
	// so the answer, and the op's first events, reach the caller first.
	selfRestartDelay = time.Second
	// restartTimeout bounds asking the service manager to restart a
	// service.
	restartTimeout = time.Minute
	// selfRestartWait is how long restarting atelier waits, once asked, for
	// the service manager to stop this server.
	selfRestartWait = 30 * time.Second
)

// Config configures service.*.
type Config struct {
	// Platform defaults to the machine's, runtime.GOOS.
	Platform service.Platform
	// Home is the user's home directory; it defaults to os.UserHomeDir.
	Home string
	// T3Home is $T3CODE_HOME; it defaults to the environment's, and to
	// ~/.t3 unless that's an absolute path.
	T3Home string
	// UID names the user's launchd domain; it defaults to os.Getuid.
	UID *int
	// Runner runs systemctl, journalctl, launchctl and tail. It defaults to
	// running them; tests replace it, so they never touch the machine's
	// services.
	Runner service.Runner
	// SelfRestartDelay and SelfRestartWait replace selfRestartDelay and
	// selfRestartWait, for tests.
	SelfRestartDelay time.Duration
	SelfRestartWait  time.Duration
}

// Name is a managed service's name.
type Name string

// The managed services.
const (
	Atelier Name = "atelier"
	Rex     Name = "rex"
	T3      Name = "t3"
)

// managed is a managed service on this platform.
type managed struct {
	name Name
	// unit is its systemd unit or launchd label; empty when it has none on
	// this platform, when unsupported says why.
	unit        string
	unsupported string
	ctl         service.Controller
	// plist is its launchd plist, which restarting it bootstraps when
	// launchd hasn't loaded it.
	plist string
	// logFile, when set, is the file its output goes to, which service.logs
	// tails instead of reading the journal.
	logFile string
}

// table is the managed services on cfg's platform, in the order
// service.list lists them. It's the only
// place their units, labels and logs are named.
func table(cfg Config, m *service.Manager) []managed {
	r := cfg.Runner
	t3Logs := filepath.Join(cfg.T3Home, "userdata", "logs", "boot-service.log")
	if cfg.Platform == service.MacOS {
		const t3Label = "com.t3tools.t3code.service"
		t3Plist := filepath.Join(cfg.Home, "Library", "LaunchAgents", t3Label+".plist")
		return []managed{
			{name: Atelier, unit: m.Unit(), ctl: m.Controller(), plist: m.UnitPath(), logFile: m.LogPath()},
			{name: Rex, unsupported: "rex installs no launchd service on macOS: `rex server install` sets one up on Linux and Windows only"},
			{name: T3, unit: t3Label, plist: t3Plist, logFile: t3Logs, ctl: service.Launchd{Label: t3Label, Path: t3Plist, UID: *cfg.UID, Runner: r}},
		}
	}
	return []managed{
		// Atelier restarts itself, so systemctl mustn't wait for the restart,
		// which stops this server, and systemctl with it.
		{name: Atelier, unit: m.Unit(), ctl: service.Systemd{Unit: m.Unit(), NoBlock: true, Runner: r}},
		{name: Rex, unit: "rex.service", ctl: service.Systemd{Unit: "rex.service", Runner: r}},
		{name: T3, unit: "t3code.service", logFile: t3Logs, ctl: service.Systemd{Unit: "t3code.service", Runner: r}},
	}
}

// Service is a managed service's state.
type Service struct {
	Name    Name       `json:"name" doc:"atelier, rex or t3."`
	Manager string     `json:"manager" doc:"systemd on Linux, launchd on macOS."`
	Unit    string     `json:"unit,omitempty" doc:"The systemd user unit, such as rex.service, or the launchd label, such as dev.atelier.server; absent when the service has none on this platform."`
	State   string     `json:"state" doc:"systemd's ActiveState (active, inactive, failed, ...) or LoadState when it isn't loaded (not-found, masked, ...); launchd's state (running, waiting, ...) or not_loaded; unsupported when the service has no unit on this platform; unknown when it can't be read."`
	Active  bool       `json:"active" doc:"Whether it runs: systemd's active, or launchd's running."`
	Detail  string     `json:"detail,omitempty" doc:"systemd's SubState and whether the unit is enabled, or launchd's pid."`
	PID     int        `json:"pid,omitempty" doc:"Its main process."`
	Since   *time.Time `json:"since,omitempty" doc:"When it last became active (systemd only)."`
	Error   string     `json:"error,omitempty" doc:"Why its state couldn't be read, or why it isn't managed on this platform."`
}

// List is service.list's result.
type List struct {
	Services []Service `json:"services" doc:"Every managed service: atelier, rex and t3."`
}

// RestartParams are service.restart's params.
type RestartParams struct {
	Name Name `json:"name" doc:"atelier, rex or t3."`
}

// LogsParams are service.logs's params.
type LogsParams struct {
	Name   Name `json:"name" doc:"atelier, rex or t3."`
	Lines  *int `json:"lines,omitempty" doc:"How many of the latest lines to start with, from 0 to 2000; 200 when absent."`
	Follow bool `json:"follow,omitempty" doc:"Keep streaming new lines until op.cancel, or for an hour at most."`
}

// LogsResult is service.logs's op result.
type LogsResult struct {
	Name   Name   `json:"name"`
	Source string `json:"source" doc:"Where the lines came from: journal, or the log file's path."`
}

// svc serves service.*.
type svc struct {
	ops *op.Engine
	// life is the server's lifetime.
	life     context.Context
	runner   service.Runner
	manager  string
	services []managed
	// supported is false on a platform with no service manager to drive.
	supported bool
	selfDelay time.Duration
	selfWait  time.Duration

	mu         sync.Mutex
	restarting map[Name]string // each restarting service's op_id

	probeMu sync.Mutex
	probed  time.Time
	live    bool
	probing *probeRun // the check in flight, if any
}

// probeRun is a check of the service manager.
type probeRun struct {
	done chan struct{} // closed once live is set
	live bool
}

// Register adds service.*, all needing the platform's service manager's
// capability, systemd or launchd, to srv.
func Register(srv *server.Server, cfg Config) {
	if cfg.Platform == "" {
		cfg.Platform = service.Platform(runtime.GOOS)
	}
	if cfg.Home == "" {
		cfg.Home, _ = os.UserHomeDir()
	}
	if cfg.T3Home == "" {
		cfg.T3Home = os.Getenv("T3CODE_HOME")
	}
	if !filepath.IsAbs(cfg.T3Home) {
		cfg.T3Home = filepath.Join(cfg.Home, ".t3")
	}
	if cfg.UID == nil {
		uid := os.Getuid()
		cfg.UID = &uid
	}
	if cfg.Runner == nil {
		cfg.Runner = service.ExecRunner{}
	}
	if cfg.SelfRestartDelay == 0 {
		cfg.SelfRestartDelay = selfRestartDelay
	}
	if cfg.SelfRestartWait == 0 {
		cfg.SelfRestartWait = selfRestartWait
	}
	s := &svc{
		ops: srv.Ops(), life: srv.Context(), runner: cfg.Runner, manager: "systemd",
		selfDelay: cfg.SelfRestartDelay, selfWait: cfg.SelfRestartWait, restarting: map[Name]string{},
	}
	if cfg.Platform == service.MacOS {
		s.manager = "launchd"
	}
	m, err := service.New(service.Config{Platform: cfg.Platform, Home: cfg.Home, UID: *cfg.UID, Runner: cfg.Runner})
	if err == nil {
		s.supported = true
		s.services = table(cfg, m)
	}
	srv.AddCapability(s.manager, s.probe)
	s.register(srv.Registry())
}

// probe reports whether the service manager answers, which it does when
// it can read atelier's state, installed or not. It checks again once
// probeTTL has passed; calls meanwhile share that check.
func (s *svc) probe(context.Context) bool {
	if !s.supported {
		return false
	}
	s.probeMu.Lock()
	if !s.probed.IsZero() && time.Since(s.probed) < probeTTL {
		defer s.probeMu.Unlock()
		return s.live
	}
	run := s.probing
	if run != nil {
		s.probeMu.Unlock()
		<-run.done
		return run.live
	}
	run = &probeRun{done: make(chan struct{})}
	s.probing = run
	s.probeMu.Unlock()

	ctx, cancel := context.WithTimeout(s.life, probeTimeout)
	_, err := s.services[0].ctl.State(ctx)
	cancel()
	run.live = err == nil
	s.probeMu.Lock()
	s.probing = nil
	// A check the server's shutdown cut short says nothing.
	if s.life.Err() == nil {
		s.probed, s.live = time.Now(), run.live
	}
	s.probeMu.Unlock()
	close(run.done)
	return run.live
}

func (s *svc) register(reg *rpc.Registry) {
	started := func(kind string) op.Snapshot {
		return op.Snapshot{OpID: "op_01JE2Y5Q3M8V7K4N6R9T0W1X2Z", Kind: kind, State: op.Running, StartedAt: time.Date(2026, 12, 2, 15, 4, 5, 0, time.UTC)}
	}
	since := time.Date(2026, 11, 29, 12, 55, 24, 0, time.UTC)
	rex := Service{Name: Rex, Manager: "systemd", Unit: "rex.service", State: "active", Active: true, Detail: "running, enabled", PID: 13257, Since: &since}
	names := "Only atelier, rex and t3 can be named; any other name fails with not_found and touches nothing."

	rpc.Register(reg, rpc.Spec{
		Name:    "service.list",
		Summary: "List the user services Atelier manages (atelier, rex, t3) and their state in systemd or launchd.",
		Description: "On Linux, they're systemd user units: atelier.service, rex.service and t3code.service. " +
			"On macOS, they're launchd agents in the user's gui domain: dev.atelier.server and com.t3tools.t3code.service; rex has none there, so it's listed as unsupported.",
		Examples: []rpc.Example{
			{Title: "On Linux", Params: struct{}{}, Result: List{Services: []Service{
				{Name: Atelier, Manager: "systemd", Unit: "atelier.service", State: "active", Active: true, Detail: "running, enabled", PID: 2210, Since: &since},
				rex,
				{Name: T3, Manager: "systemd", Unit: "t3code.service", State: "failed", Detail: "enabled"},
			}}},
		},
		Safety:     rpc.ReadOnly,
		Capability: s.manager,
	}, func(ctx context.Context, _ struct{}) (List, error) {
		list := List{Services: make([]Service, len(s.services))}
		for i, m := range s.services {
			list.Services[i] = s.state(ctx, m)
		}
		return list, nil
	})

	rpc.Register(reg, rpc.Spec{
		Name:    "service.restart",
		Summary: "Restart one of the user services Atelier manages (atelier, rex or t3), as an op.",
		Description: "Runs `systemctl --user restart <unit>` on Linux, or `launchctl kickstart -k gui/<uid>/<label>` on macOS. " +
			"A service that isn't installed fails with not_found, and isn't started.",
		Notes: []string{
			names,
			"Returns the op at once, running. op.wait for it (or atelier op wait <op_id>). " +
				`It ends with the service's state once restarted as its result, such as {"name":"rex","manager":"systemd","unit":"rex.service","state":"active","active":true,"pid":13301}.`,
			"One restart of a service runs at a time: another fails with unavailable, naming the running op.",
			"Restarting atelier restarts this server: the op is returned, then a second later the server asks its service manager to restart it (with systemctl --no-block on Linux) and goes away as a new one starts, so you rarely see the op end. " +
				"Reconnect, and check that server.status's instance_id changed. op.cancel stops it within that second. " +
				"If this server is still running 30 seconds after asking, it doesn't run as the atelier service, and the op fails.",
		},
		Examples: []rpc.Example{
			{Title: "Restart rex", Params: RestartParams{Name: Rex}, Result: started("service.restart")},
			{Title: "Restart this server", Params: RestartParams{Name: Atelier}, Result: started("service.restart")},
		},
		Safety:     rpc.Mutating,
		Capability: s.manager,
	}, s.restart)

	rpc.Register(reg, rpc.Spec{
		Name:    "service.logs",
		Summary: "Stream one managed service's log (atelier, rex or t3) as an op's log lines.",
		Description: "Reads the latest lines of the service's log, from the user journal (journalctl --user --unit) or, for a service that writes its own log file, with tail. " +
			"With follow, keeps streaming new lines as they're written.",
		Notes: []string{
			names,
			"Returns the op at once, running. Its lines stream as op.log events, and op.get with include_logs, or atelier op logs <op_id> [-f], reads them. " +
				`Without follow, it ends once the lines are read, with {"name":"rex","source":"journal"} as its result.`,
			"With follow, it runs until op.cancel, which ends it as canceled, or for an hour, when it ends on its own.",
			"An op keeps its latest 2000 lines; earlier ones only reached op.log subscribers.",
		},
		Examples: []rpc.Example{
			{Title: "The last 50 lines", Params: LogsParams{Name: Rex, Lines: new(50)}, Result: started("service.logs")},
			{Title: "Follow t3's log", Params: LogsParams{Name: T3, Follow: true}, Result: started("service.logs")},
		},
		Safety:     rpc.ReadOnly,
		Capability: s.manager,
	}, s.logs)
}

// lookup finds the managed service name, or fails: not_found for a name
// outside the table, not_supported for one this platform doesn't manage.
func (s *svc) lookup(name Name) (managed, error) {
	i := slices.IndexFunc(s.services, func(m managed) bool { return m.name == name })
	if i < 0 {
		return managed{}, rpc.Errorf(rpc.CodeNotFound, "%q isn't a service Atelier manages: use atelier, rex or t3", name).WithField("name")
	}
	m := s.services[i]
	if m.unsupported != "" {
		return managed{}, rpc.NewError(rpc.CodeNotSupported, m.unsupported)
	}
	return m, nil
}

// state reads m's state, saying why when it can't.
func (s *svc) state(ctx context.Context, m managed) Service {
	out := Service{Name: m.name, Manager: s.manager, Unit: m.unit}
	if m.unsupported != "" {
		out.State, out.Error = "unsupported", m.unsupported
		return out
	}
	st, err := m.ctl.State(ctx)
	if err != nil {
		out.State, out.Error = "unknown", rpc.AsError(err).Message
		return out
	}
	out.State, out.Detail, out.PID = st.State, st.Detail, st.PID
	out.Active = st.State == "active" || st.State == "running"
	if !st.Since.IsZero() {
		out.Since = &st.Since
	}
	return out
}

// installed reports whether the manager has the service, in state: on
// macOS, launchd may not have loaded it while its plist, which restarting
// it bootstraps, is there.
func (m managed) installed(state string) bool {
	switch state {
	case "not-found":
		return false
	case "not_loaded":
		_, err := os.Stat(m.plist)
		return m.plist != "" && err == nil
	}
	return true
}

func (s *svc) restart(ctx context.Context, p RestartParams) (op.Snapshot, error) {
	m, err := s.lookup(p.Name)
	if err != nil {
		return op.Snapshot{}, err
	}
	// Restarting starts a service that's stopped, but never one that isn't
	// installed.
	st, err := m.ctl.State(ctx)
	if err != nil {
		return op.Snapshot{}, err
	}
	if !m.installed(st.State) {
		return op.Snapshot{}, rpc.Errorf(rpc.CodeNotFound, "%s isn't installed: %s has no %s", m.name, s.manager, m.unit)
	}
	// Holding mu until the op is recorded keeps a second restart of the
	// same service from starting meanwhile.
	s.mu.Lock()
	defer s.mu.Unlock()
	if id := s.restarting[m.name]; id != "" {
		return op.Snapshot{}, rpc.Errorf(rpc.CodeUnavailable, "%s is already restarting in op %s; op.wait for it first", m.name, id)
	}
	snap, err := s.ops.Start("service.restart", func(ctx context.Context, o *op.Op) (any, error) {
		defer func() {
			s.mu.Lock()
			delete(s.restarting, m.name)
			s.mu.Unlock()
		}()
		if m.name == Atelier {
			return s.restartSelf(ctx, o, m)
		}
		// Once asked, the service manager restarts it whatever happens to
		// the op.
		o.SetUncancelable()
		o.Logf("Restarting %s.", m.unit)
		ctx, cancel := context.WithTimeout(ctx, restartTimeout)
		defer cancel()
		if err := m.ctl.Restart(ctx); err != nil {
			return nil, err
		}
		return s.state(ctx, m), nil
	})
	if err != nil {
		return op.Snapshot{}, err
	}
	s.restarting[m.name] = snap.OpID
	return snap, nil
}

// restartSelf restarts atelier, which is this server when it runs as its
// service. It waits a moment first, so the caller gets its answer before
// the server goes away; the op can be canceled until then. Once asked, the
// service manager stops this server, which ends the op as succeeded.
func (s *svc) restartSelf(ctx context.Context, o *op.Op, m managed) (any, error) {
	o.Logf("Restarting %s in %s: if it runs this server, the server goes away, so reconnect and check that server.status's instance_id changed.", m.unit, s.selfDelay)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(s.selfDelay):
	}
	// From here, the restart goes ahead: neither op.cancel nor the server's
	// shutdown, which it begins, stops it, and shutdown doesn't wait for it.
	// Asked to stop first, it doesn't restart at all.
	if !o.TrySetUncancelable() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restartTimeout)
	defer cancel()
	err := m.ctl.Restart(rctx)
	// The service manager stopping this server may kill the command that
	// asked it to: that's the restart going ahead, not failing.
	if err != nil && s.life.Err() == nil && !strings.Contains(err.Error(), "signal: ") {
		return nil, err
	}
	o.Logf("Asked %s to restart %s; waiting for it to stop this server.", s.manager, m.unit)
	select {
	case <-s.life.Done():
		return nil, nil
	case <-time.After(s.selfWait):
	}
	if err != nil {
		return nil, err
	}
	return nil, rpc.Errorf(rpc.CodeUnavailable, "asked %s to restart %s, but this server was still running %s later: it doesn't run as that service, or the restart is stuck; check service.list", s.manager, m.unit, s.selfWait)
}

func (s *svc) logs(_ context.Context, p LogsParams) (op.Snapshot, error) {
	m, err := s.lookup(p.Name)
	if err != nil {
		return op.Snapshot{}, err
	}
	lines := DefaultLines
	if p.Lines != nil {
		lines = *p.Lines
	}
	if lines < 0 || lines > MaxLines {
		return op.Snapshot{}, rpc.Errorf(rpc.CodeBadRequest, "lines is %d; it must be from 0 to %d", lines, MaxLines).WithField("lines")
	}
	// A service's own log file is all there is on macOS; on Linux, the
	// journal has what the unit logs until the file exists.
	source := "journal"
	if m.logFile != "" {
		if _, err := os.Stat(m.logFile); err == nil || s.manager == "launchd" {
			source = m.logFile
		}
	}
	return s.ops.Start("service.logs", func(ctx context.Context, o *op.Op) (any, error) {
		fctx := ctx
		if p.Follow {
			var stop context.CancelFunc
			fctx, stop = context.WithTimeout(ctx, MaxFollow)
			defer stop()
		}
		stdout, stderr := o.Writer(op.Stdout), o.Writer(op.Stderr)
		var err error
		if source == "journal" {
			err = m.ctl.Logs(fctx, stdout, stderr, lines, p.Follow)
		} else {
			err = service.TailLog(fctx, s.runner, source, stdout, stderr, lines, p.Follow)
		}
		stdout.Close()
		stderr.Close()
		// Following for MaxFollow ends the op as if it had read every line.
		if err != nil && !(p.Follow && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded)) {
			return nil, err
		}
		return LogsResult{Name: m.name, Source: source}, nil
	})
}
