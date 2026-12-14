// Package miseapi serves mise.*: the tools mise manages on this machine,
// over the API. mise.status lists the outdated ones; mise.upgrade upgrades
// them as a job, streaming mise's output as its log lines.
//
// The server has no one to answer a prompt, so mise runs with no input, and
// upgrades with --yes. It runs in the server's user's home directory, when
// there's one, so it reads the same config however the server was started.
package miseapi

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/command"
	"github.com/jeremytondo/atelier/internal/integrations/mise"
	"github.com/jeremytondo/atelier/internal/job"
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
	// done, which happens even if the job was asked to stop meanwhile, though
	// not once the server shuts down.
	rereadTimeout = 2 * time.Minute
)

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
	// reading. It defaults to running it, with job.Exec; tests replace it, so
	// they never run mise.
	Runner func(o *job.Job) command.Runner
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
	Tools    []mise.Version `json:"tools" doc:"The selected global requests and their installed versions."`
	Outdated []Tool         `json:"outdated" doc:"The selected tools mise reports as outdated."`
}

// Params are mise.status's and mise.upgrade's params.
type Params struct {
	Tools []string `json:"tools,omitempty" doc:"One or more global tool names, such as node or npm:prettier. Omit to select all. A selector like node@20 matches only a configured request of 20. Any unmatched selector fails the whole selection with not_found before any upgrade."`
	Bump  bool     `json:"bump,omitempty" doc:"Look past the configured range to the newest release overall. mise.upgrade then updates the config to match."`
}

// service serves mise.*.
type service struct {
	hostID, instanceID string
	jobs               *job.Engine
	// life is the server's lifetime, which bounds every read.
	life context.Context
	// dir is where mise runs, whose config it reads: the user's home
	// directory, or "" when there's none, so mise runs where the server does.
	dir    string
	runner func(*job.Job) command.Runner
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
	done   chan struct{} // closed once status and err are set
	status Status
	err    error
}

// CommandMethods derives offline CLI help and preflight checks from the registry.
func CommandMethods() map[string]rpc.MethodDefinition {
	reg := rpc.New(nil)
	new(service).register(reg)
	methods := map[string]rpc.MethodDefinition{}
	for _, m := range reg.StaticCatalog().Methods {
		if strings.HasPrefix(m.Name, "mise.") {
			methods[m.Name] = m
		}
	}
	return methods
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
		cfg.Runner = func(o *job.Job) command.Runner { return job.Runner{Job: o} }
	}
	s := &service{hostID: srv.HostID(), instanceID: srv.InstanceID(), jobs: srv.Jobs(), life: srv.Context(), dir: home, runner: cfg.Runner, find: cfg.Find, reads: map[string]*read{}}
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
		Summary:     "Show global mise tools and available upgrades.",
		Description: "Reads the selected server user's global mise requests, installed versions and available updates. With bump, preview request changes without writing them.",
		Examples: []rpc.Example{
			{Title: "Every tool", Params: Params{}, Result: Status{Tools: []mise.Version{{Name: node.Name, Requested: node.Requested, Current: node.Current}}, Outdated: []Tool{node}}},
			{Title: "One tool, past its configured range", Params: Params{Tools: []string{"go"}, Bump: true}, Result: Status{Tools: []mise.Version{{Name: goTool.Name, Requested: goTool.Requested, Current: goTool.Current}}, Outdated: []Tool{goTool}}},
			{Title: "Up to date", Params: Params{}, Result: Status{Tools: []mise.Version{{Name: "node", Requested: "lts", Current: "26.14.0"}}, Outdated: []Tool{}}},
		},
		Safety:     rpc.ReadOnly,
		Capability: capability,
	}, func(ctx context.Context, p Params) (Status, error) {
		if err := p.Validate(); err != nil {
			return Status{}, err
		}
		return s.status(ctx, p)
	})

	job.RegisterStart[Result](reg, rpc.Spec{
		Name:    "mise.upgrade",
		Summary: "Upgrade global mise tools and verify the installed versions.",
		Description: "Runs `mise upgrade --global --yes` for selected outdated tools as the server user. " +
			"Without bump, a tool stays within its configured range; with bump, it moves to the newest release and the config is updated to match.",
		Notes: []string{
			"Returns a running job. Use job.wait or atelier job wait job_id=<job_id> timeout=15m. Follow job.log for output and job.event for completion.",
			"Read result even on failure. Check upgraded and unchanged for installed versions and requests, and unverified for tools whose new state is unknown. Missing outdated means verification failed. An empty array means mise reported none.",
			"An unsuccessful mise exit, failed verification or remaining updates fail the job. Inspect job.get with include_logs=true before another change.",
			"One upgrade runs at a time: another while one runs fails with unavailable, naming the running job.",
			"Only outdated tools are upgraded: when none of the tools asked about is, the job succeeds at once with nothing upgraded, and mise isn't asked to install anything.",
			"job.cancel stops mise, which may leave a tool half-installed until the next upgrade.",
		},
		Examples: []rpc.Example{
			{Title: "Every tool", Params: Params{}, Result: started()},
			{Title: "Two tools, past their configured ranges", Params: Params{Tools: []string{"node", "go"}, Bump: true}, Result: started()},
		},
		Safety:     rpc.Mutating,
		Capability: capability,
	}, s.upgrade)
}

func started() job.Snapshot {
	return job.Snapshot{JobID: "job_01JE2Y5Q3M8V7K4N6R9T0W1X2Z", Kind: "mise.upgrade", State: job.Running, StartedAt: time.Date(2026, 12, 2, 15, 4, 5, 0, time.UTC)}
}

// Validate refuses a tool that isn't a tool's name, so nothing a caller
// sends can reach mise as an option.
func (p Params) Validate() error {
	if p.Tools != nil && len(p.Tools) == 0 {
		return rpc.NewError(rpc.CodeBadRequest, "tools cannot be empty. To select all global tools, omit tools").WithField("tools")
	}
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
func (s *service) status(ctx context.Context, p Params) (Status, error) {
	path, err := s.mise()
	if err != nil {
		return Status{}, err
	}
	args := mise.GlobalOutdatedArgs(s.dir, p.Bump, p.Tools)
	key := strings.Join(append([]string{path}, args...), "\x00")
	s.mu.Lock()
	r := s.reads[key]
	if r == nil {
		r = &read{done: make(chan struct{})}
		s.reads[key] = r
		go func() {
			// The RPC handler's recovery doesn't cover this goroutine.
			// Release every waiter and allow the next call to read afresh.
			defer func() {
				if recover() != nil {
					r.err = rpc.NewError(rpc.CodeInternal, "mise.status panicked while reading global tools")
				}
				s.mu.Lock()
				delete(s.reads, key)
				s.mu.Unlock()
				close(r.done)
			}()
			rctx, cancel := context.WithTimeout(s.life, statusTimeout)
			defer cancel()
			r.status, r.err = s.inspect(rctx, s.runner(nil), path, p)
		}()
	}
	s.mu.Unlock()
	select {
	case <-r.done:
		return r.status, r.err
	case <-ctx.Done():
		return Status{}, ctx.Err()
	}
}

// upgrade starts an upgrade, unless another is running: one runs at a
// time, since they'd change the same tools.
type UpgradeParams struct {
	Params
	Guard *string `json:"guard,omitempty" doc:"Nonempty precondition supplied by the fleet coordinator binding the host, instance, selected requests, installed and allowed versions. Cannot be combined with bump."`
}

func (s *service) upgrade(_ context.Context, p UpgradeParams) (job.Snapshot, error) {
	if p.Guard != nil && *p.Guard == "" {
		return job.Snapshot{}, rpc.NewError(rpc.CodeBadRequest, "guard cannot be empty. Omit guard for an ordinary upgrade").WithField("guard")
	}
	if p.Guard != nil && (p.Bump || !strings.HasPrefix(*p.Guard, s.hostID+"/"+s.instanceID+"/")) {
		return job.Snapshot{}, rpc.NewError(rpc.CodeRefused, "upgrade guard does not match this target or mode")
	}
	if err := p.Validate(); err != nil {
		return job.Snapshot{}, err
	}
	path, err := s.mise()
	if err != nil {
		return job.Snapshot{}, err
	}
	snap, err := s.jobs.StartExclusive("mise.upgrade", "mise", nil, func(ctx context.Context, o *job.Job) (any, error) {
		return s.run(ctx, o, path, p)
	})
	return snap, err
}
