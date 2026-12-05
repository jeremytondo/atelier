// Package miseapi serves mise.*: the tools mise manages on this machine,
// over the API. mise.status lists the outdated ones; mise.upgrade upgrades
// them as an op, streaming mise's output as its log lines.
//
// The server has no one to answer a prompt, so mise runs with no input, and
// upgrades with --yes. It runs in the server's user's home directory, when
// there's one, so it reads the same config however the server was started.
package miseapi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/command"
	"github.com/jeremytondo/atelier/internal/integrations/mise"
	"github.com/jeremytondo/atelier/internal/op"
	"github.com/jeremytondo/atelier/internal/probe"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

const (
	// capability is mise.*'s capability, live while mise can be found.
	capability = "mise"
	// probeTTL is how long the server trusts where it last found mise, or
	// that it found none, so mise installed while it runs is soon found.
	probeTTL = 30 * time.Second
	// probeTimeout bounds that check.
	probeTimeout = 5 * time.Second
	// statusTimeout bounds mise.status's read, unless the caller's deadline
	// is sooner.
	statusTimeout = 15 * time.Second
	// rereadTimeout bounds reading the outdated tools once an upgrade is
	// done, which happens even if the op was asked to stop meanwhile, though
	// not once the server shuts down.
	rereadTimeout = 2 * time.Minute
)

// Runner runs mise.
type Runner interface {
	// Run runs mise to change the tools, showing its output.
	Run(ctx context.Context, name string, args ...string) error
	// Output runs mise and returns what it prints, trimmed.
	Output(ctx context.Context, name string, args ...string) (string, error)
}

// Config configures mise.*.
type Config struct {
	// Home is the user's home directory, where mise runs; it defaults to
	// os.UserHomeDir. Without an absolute one, mise runs where the server
	// does, found on PATH.
	Home string
	// Find returns mise's path, or an error when there's none. It defaults
	// to mise in ~/.local/bin, where its installer puts it, or else on PATH.
	Find func() (string, error)
	// Runner returns what runs mise, logging into o, which is nil when only
	// reading. It defaults to running it, with op.Exec; tests replace it, so
	// they never run mise.
	Runner func(o *op.Op) Runner
}

// Tool is an outdated tool.
type Tool struct {
	Name      string `json:"name" doc:"The tool, as mise names it, such as node or npm:prettier."`
	Requested string `json:"requested" doc:"The version the config requests, such as lts, 20 or latest."`
	Current   string `json:"current,omitempty" doc:"The installed version; absent when none is installed."`
	Latest    string `json:"latest" doc:"The newest version the request allows, or the newest release overall with bump."`
	Bump      string `json:"bump,omitempty" doc:"With bump, the request mise.upgrade with bump writes to the config, when it would change it."`
	Config    string `json:"config,omitempty" doc:"The config file that requests the tool."`
}

func toolOf(t mise.Outdated) Tool {
	return Tool(t)
}

// Status is mise.status's result.
type Status struct {
	Outdated []Tool `json:"outdated" doc:"The outdated tools, by name; empty when every tool is up to date."`
}

// Params are mise.status's and mise.upgrade's params.
type Params struct {
	Tools []string `json:"tools,omitempty" doc:"The tools, such as node or node@20; every tool in the config when absent."`
	Bump  bool     `json:"bump,omitempty" doc:"Look past the configured range to the newest release overall. mise.upgrade then updates the config to match."`
}

// Upgraded is a tool an upgrade changed.
type Upgraded struct {
	Name string `json:"name"`
	From string `json:"from" doc:"The version installed before."`
	To   string `json:"to"`
}

// Result is mise.upgrade's op result.
type Result struct {
	Upgraded []Upgraded `json:"upgraded" doc:"The tools the upgrade changed."`
	Outdated []Tool     `json:"outdated" doc:"The tools still outdated afterwards, as mise.status lists them."`
}

// service serves mise.*.
type service struct {
	ops *op.Engine
	// life is the server's lifetime, which bounds every read.
	life context.Context
	// dir is where mise runs, whose config it reads: the user's home
	// directory, or "" when there's none, so mise runs where the server does.
	dir    string
	runner func(*op.Op) Runner
	find   func() (string, error)
	// probe checks that mise can be found.
	probe *probe.Cached

	// reads are mise.status's reads in flight, by their arguments, which
	// identical calls share.
	mu    sync.Mutex
	reads map[string]*read
}

// read is a mise.status read in flight.
type read struct {
	done  chan struct{} // closed once tools and err are set
	tools []Tool
	err   error
}

// Register adds mise.*, all needing its capability, mise, to srv, with mise
// live while it can be found.
func Register(srv *server.Server, cfg Config) {
	if cfg.Home == "" {
		cfg.Home, _ = os.UserHomeDir()
	}
	home := cfg.Home
	if !filepath.IsAbs(home) {
		home = ""
	}
	if cfg.Find == nil {
		cfg.Find = func() (string, error) {
			if home == "" {
				return exec.LookPath("mise")
			}
			return mise.Find(home)
		}
	}
	if cfg.Runner == nil {
		cfg.Runner = func(o *op.Op) Runner { return runner{o} }
	}
	s := &service{ops: srv.Ops(), life: srv.Context(), dir: home, runner: cfg.Runner, find: cfg.Find, reads: map[string]*read{}}
	s.probe = &probe.Cached{TTL: probeTTL, Timeout: probeTimeout, Life: s.life, Check: func(context.Context) bool {
		_, err := s.find()
		return err == nil
	}}
	srv.AddCapability(capability, func(context.Context) bool { return s.probe.Live() })
	s.register(srv.Registry())
}

// mise returns mise's path.
func (s *service) mise() (string, error) {
	path, err := s.find()
	if err != nil {
		s.probe.Reset()
		return "", rpc.Errorf(rpc.CodeUnavailable, "mise isn't installed: %v", err)
	}
	return path, nil
}

// runErr is a failed run of mise as an API error: ctx's end as is, so a
// deadline is a timeout; anything else is unavailable, with mise's message.
// mise gone since it was found forgets the last check, so the capability
// drops at once.
func (s *service) runErr(err error) error {
	switch {
	case errors.Is(err, context.DeadlineExceeded), errors.Is(err, context.Canceled):
		return err
	case errors.Is(err, exec.ErrNotFound), errors.Is(err, os.ErrNotExist):
		s.probe.Reset()
	}
	return rpc.NewError(rpc.CodeUnavailable, err.Error())
}

func (s *service) register(reg *rpc.Registry) {
	node := Tool{Name: "node", Requested: "lts", Current: "26.13.1", Latest: "26.14.0", Config: "/home/me/.config/mise/config.toml"}
	goTool := Tool{Name: "go", Requested: "1.26", Current: "1.26.7", Latest: "1.27.4", Bump: "1.27", Config: "/home/me/.config/mise/config.toml"}

	rpc.Register(reg, rpc.Spec{
		Name:        "mise.status",
		Summary:     "List the mise tools whose installed version is older than the newest their config allows.",
		Description: "Reads `mise outdated --json` in the server's user's home directory, so it sees the global config. Finding the newest versions may take mise a few seconds.",
		Examples: []rpc.Example{
			{Title: "Every tool", Params: Params{}, Result: Status{Outdated: []Tool{node}}},
			{Title: "One tool, past its configured range", Params: Params{Tools: []string{"go"}, Bump: true}, Result: Status{Outdated: []Tool{goTool}}},
			{Title: "Up to date", Params: Params{}, Result: Status{Outdated: []Tool{}}},
		},
		Safety:     rpc.ReadOnly,
		Capability: capability,
	}, func(ctx context.Context, p Params) (Status, error) {
		if err := validate(p); err != nil {
			return Status{}, err
		}
		tools, err := s.status(ctx, p)
		if err != nil {
			return Status{}, err
		}
		return Status{Outdated: tools}, nil
	})

	rpc.Register(reg, rpc.Spec{
		Name:    "mise.upgrade",
		Summary: "Upgrade outdated mise tools, as an op.",
		Description: "Runs `mise upgrade --yes` in the server's user's home directory, for the tools named or every tool in the config. " +
			"Without bump, a tool stays within its configured range; with bump, it moves to the newest release and the config is updated to match.",
		Notes: []string{
			"Returns the op at once, running. op.wait for it (or atelier op wait <op_id> --for 15m), or follow mise's output live as op.log events and the op's end as op.event. " +
				`It ends with what changed and what's still outdated as its result, such as {"upgraded":[{"name":"node","from":"26.13.1","to":"26.14.0"}],"outdated":[]}.`,
			"One upgrade runs at a time: another while one runs fails with unavailable, naming the running op.",
			"Only outdated tools are upgraded: when none of the tools asked about is, the op succeeds at once with nothing upgraded, and mise isn't asked to install anything.",
			"op.cancel stops mise, which may leave a tool half-installed until the next upgrade.",
		},
		Examples: []rpc.Example{
			{Title: "Every tool", Params: Params{}, Result: started()},
			{Title: "Two tools, past their configured ranges", Params: Params{Tools: []string{"node", "go"}, Bump: true}, Result: started()},
		},
		Safety:     rpc.Mutating,
		Capability: capability,
	}, s.upgrade)
}

func started() op.Snapshot {
	return op.Snapshot{OpID: "op_01JE2Y5Q3M8V7K4N6R9T0W1X2Z", Kind: "mise.upgrade", State: op.Running, StartedAt: time.Date(2026, 12, 2, 15, 4, 5, 0, time.UTC)}
}

// validate refuses a tool that isn't a tool's name, so nothing a caller
// sends can reach mise as an option.
func validate(p Params) error {
	for _, tool := range p.Tools {
		if !mise.ValidTool(tool) {
			return rpc.Errorf(rpc.CodeBadRequest, "%q isn't a tool, such as node, node@20 or npm:prettier", tool).WithField("tools")
		}
	}
	return nil
}

// status lists the outdated tools p asks about, within statusTimeout or
// ctx's deadline. Identical calls meanwhile share one read, which the first
// call's going away doesn't cut short.
func (s *service) status(ctx context.Context, p Params) ([]Tool, error) {
	path, err := s.mise()
	if err != nil {
		return nil, err
	}
	args := mise.OutdatedArgs(s.dir, p.Bump, p.Tools)
	key := strings.Join(append([]string{path}, args...), "\x00")
	s.mu.Lock()
	r := s.reads[key]
	if r == nil {
		r = &read{done: make(chan struct{})}
		s.reads[key] = r
		go func() {
			rctx, cancel := context.WithTimeout(s.life, statusTimeout)
			defer cancel()
			r.tools, r.err = s.outdated(rctx, s.runner(nil), path, p)
			s.mu.Lock()
			delete(s.reads, key)
			s.mu.Unlock()
			close(r.done)
		}()
	}
	s.mu.Unlock()
	select {
	case <-r.done:
		return slices.Clone(r.tools), r.err
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// outdated lists the outdated tools p asks about.
func (s *service) outdated(ctx context.Context, r Runner, path string, p Params) ([]Tool, error) {
	out, err := r.Output(ctx, path, mise.OutdatedArgs(s.dir, p.Bump, p.Tools)...)
	if err != nil {
		return nil, s.runErr(err)
	}
	parsed, err := mise.ParseOutdated([]byte(out))
	if err != nil {
		return nil, err
	}
	tools := make([]Tool, len(parsed))
	for i, t := range parsed {
		tools[i] = toolOf(t)
	}
	return tools, nil
}

// upgrade starts an upgrade, unless another is running: one runs at a
// time, since they'd change the same tools.
func (s *service) upgrade(_ context.Context, p Params) (op.Snapshot, error) {
	if err := validate(p); err != nil {
		return op.Snapshot{}, err
	}
	path, err := s.mise()
	if err != nil {
		return op.Snapshot{}, err
	}
	return s.ops.StartExclusive("mise.upgrade", "mise", nil, func(ctx context.Context, o *op.Op) (any, error) {
		return s.run(ctx, o, path, p)
	})
}

// run is an upgrade's job. It upgrades only what's outdated, so mise is
// never asked to install a tool no config requests.
func (s *service) run(ctx context.Context, o *op.Op, path string, p Params) (any, error) {
	r := s.runner(o)
	before, err := s.outdated(ctx, r, path, p)
	if err != nil {
		return nil, fmt.Errorf("listing the outdated tools: %w", err)
	}
	asked := len(p.Tools) > 0
	p.Tools = slices.DeleteFunc(slices.Clone(p.Tools), func(tool string) bool {
		return !slices.ContainsFunc(before, func(t Tool) bool { return tool == t.Name || strings.HasPrefix(tool, t.Name+"@") })
	})
	if len(before) == 0 || (asked && len(p.Tools) == 0) {
		o.Logf("Nothing to upgrade: no tool asked about is outdated.")
		return resultOf(nil, before), nil
	}
	if err := r.Run(ctx, path, mise.UpgradeArgs(s.dir, p.Bump, p.Tools)...); err != nil {
		return nil, s.runErr(err)
	}
	// The upgrade is done, so the op succeeds even if it was asked to stop
	// meanwhile; read what it left unless the server shuts down.
	rctx, cancel := context.WithTimeout(s.life, rereadTimeout)
	defer cancel()
	after, err := s.outdated(rctx, r, path, p)
	if err != nil {
		o.Logf("The upgrade is done, but listing the outdated tools afterwards failed: %v", err)
		return nil, nil
	}
	return resultOf(before, after), nil
}

// resultOf is what an upgrade changed, from the outdated tools before and
// after it: those no longer outdated reached the latest version, and those
// still outdated may have moved within it. Only a tool installed both
// before and after, at different versions, counts as upgraded.
func resultOf(before, after []Tool) Result {
	left := map[string]Tool{}
	for _, t := range after {
		left[t.Name] = t
	}
	res := Result{Upgraded: []Upgraded{}, Outdated: after}
	for _, b := range before {
		to := b.Latest
		if a, ok := left[b.Name]; ok {
			to = a.Current
		}
		if b.Current != "" && to != "" && to != b.Current {
			res.Upgraded = append(res.Upgraded, Upgraded{Name: b.Name, From: b.Current, To: to})
		}
	}
	return res
}

// runner runs mise: an upgrade in o, so its output streams as o's log
// lines.
type runner struct{ o *op.Op }

func (r runner) Run(ctx context.Context, name string, args ...string) error {
	return r.o.Exec(ctx, name, args...)
}

func (runner) Output(ctx context.Context, name string, args ...string) (string, error) {
	return command.Output(ctx, name, args...)
}
