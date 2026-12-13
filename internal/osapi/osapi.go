// Package osapi serves os.*: an Atelier OS machine's system, which
// bootc runs, over the API. os.status reads it; os.update, os.switch,
// os.rollback and os.reboot change it as jobs, through the same
// linux.Machine that runs atelier os --direct.
//
// The server has no one to answer a prompt, so nothing ever asks: a change
// reboots only when its call says reboot: true, and sudo runs with -n, so a
// machine where it would ask for a password refuses instead. Once a change
// has started running bootc, its job can't be canceled: stopping bootc
// midway could leave the system broken.
package osapi

import (
	"context"
	"os/exec"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/command"
	"github.com/jeremytondo/atelier/internal/integrations/bootc"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/linux"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/system"
)

// capability is os.*'s capability, live on an Atelier OS machine with bootc on
// its PATH.
const capability = "os"

// RebootLogPrefix announces an attempt, before bootc or systemctl runs.
// The command can still fail, and only a later status can confirm the boot.
const RebootLogPrefix = "Requesting reboot into "

// stateTimeout bounds reading the machine's state once a change is made,
// which happens even if the job was asked to stop meanwhile.
const stateTimeout = time.Minute

// Config configures os.*.
type Config struct {
	// BootID reads the Linux boot identity. After RebootGrace the old
	// process reports progress. RebootWindow bounds verification.
	BootID       func() string
	RebootGrace  time.Duration
	RebootWindow time.Duration
	// Available reports whether the machine can serve os.*. It's asked once,
	// and defaults to checking for Atelier OS and bootc.
	Available func() bool
	// Runner returns what runs bootc's commands, logging into o, which is
	// nil when only reading the machine's state. It defaults to running them,
	// with job.Exec; tests replace it, so they never run sudo or bootc.
	Runner func(o *job.Job) command.Runner
}

// available reports whether this machine runs Atelier OS with bootc
// on its PATH.
func available() bool {
	if runtime.GOOS != "linux" {
		return false
	}
	if _, ok := system.AtelierLinux(); !ok {
		return false
	}
	_, err := exec.LookPath("bootc")
	return err == nil
}

// Status is what the machine runs, and what it will run.
type Status struct {
	Channel string `json:"channel" doc:"The channel the machine follows: stable, dev or a release such as v0.2.1 it stays on, or the whole image reference when it follows another image."`
	Booted  string `json:"booted" doc:"The version running now."`
	// Downloaded and Staged are linux.State's Downloaded and Next.
	Downloaded       string `json:"downloaded,omitempty" doc:"An update downloaded but not applied; os.update applies it."`
	Staged           string `json:"staged,omitempty" doc:"The version the next boot starts, when it isn't booted."`
	StagedIsRollback bool   `json:"staged_is_rollback,omitempty" doc:"Whether staged is the rollback version, queued by os.rollback."`
	Rollback         string `json:"rollback,omitempty" doc:"The version os.rollback returns to."`
	RebootRequired   bool   `json:"reboot_required" doc:"Whether the next boot starts a version other than booted: os.reboot, or a change with reboot: true, starts it."`
}

// StatusOf is the Status of a machine in state s.
func StatusOf(s linux.State) Status {
	return Status{
		Channel:          s.Channel,
		Booted:           s.Booted,
		Downloaded:       s.Downloaded,
		Staged:           s.Next,
		StagedIsRollback: s.NextIsRollback,
		Rollback:         s.Rollback,
		RebootRequired:   s.Next != "",
	}
}

// Result is a change's job result: the machine's status once it's made.
type Result struct {
	Status
	Rebooting bool `json:"rebooting" doc:"Whether the machine is rebooting into staged. The rest is then what was known before the change, and the job may not live to report it."`
}

// ChangeParams is os.update's and os.rollback's params.
type ChangeParams struct {
	Reboot bool `json:"reboot,omitempty" doc:"Reboot into the change once it's staged. The default, false, leaves it for the next boot."`
}

// SwitchParams is os.switch's params.
type SwitchParams struct {
	Channel string `json:"channel" doc:"stable for releases, dev for builds of main or a branch, or a release such as v0.2.1, which the machine then stays on."`
	Reboot  bool   `json:"reboot,omitempty" doc:"Reboot into the new channel once it's staged. The default, false, leaves it for the next boot."`
}

// service serves os.*.
type service struct {
	bootID        func() string
	grace, window time.Duration
	jobs          *job.Engine
	runner        func(*job.Job) command.Runner
}

// Register adds os.*, all needing its capability, os, to srv, with os live
// when cfg.Available says so.
func Register(srv *server.Server, cfg Config) {
	if cfg.Available == nil {
		cfg.Available = available
	}
	if cfg.Runner == nil {
		cfg.Runner = func(o *job.Job) command.Runner { return job.Runner{Job: o} }
	}
	live := sync.OnceValue(cfg.Available)
	srv.AddCapability(capability, func(context.Context) bool { return live() })
	if cfg.BootID == nil {
		cfg.BootID = linuxBootID
	}
	if cfg.RebootGrace <= 0 {
		cfg.RebootGrace = 30 * time.Second
	}
	if cfg.RebootWindow <= 0 {
		cfg.RebootWindow = 15 * time.Minute
	}
	s := &service{jobs: srv.Jobs(), runner: cfg.Runner, bootID: cfg.BootID, grace: cfg.RebootGrace, window: cfg.RebootWindow}
	for _, kind := range []string{"os.reboot", "os.update", "os.switch", "os.rollback"} {
		srv.Jobs().RegisterVerifier(kind, s.verifyBoot)
	}
	s.register(srv.Registry())
}

// CommandMethods shares the OS registry with offline CLI help and validation.
func CommandMethods() map[string]rpc.MethodDefinition {
	reg := rpc.New(nil)
	new(service).register(reg)
	methods := map[string]rpc.MethodDefinition{}
	for _, m := range reg.StaticCatalog().Methods {
		if strings.HasPrefix(m.Name, "os.") {
			methods[m.Name] = m
		}
	}
	return methods
}

func (s *service) register(reg *rpc.Registry) {
	const exampleID = "job_01JE2Y5Q3M8V7K4N6R9T0W1X2Z"
	started := func(kind string) job.Snapshot {
		return job.Snapshot{JobID: exampleID, Kind: kind, State: job.Running, StartedAt: time.Date(2026, 12, 2, 15, 4, 5, 0, time.UTC)}
	}
	status := Status{Channel: "stable", Booted: "v0.9.2", Downloaded: "v0.9.3", Rollback: "v0.9.1"}
	jobNotes := []string{
		"Returns the job at once, running. job.wait for it (or atelier job wait job_id=<job_id> timeout=15m), or follow its bootc output live on job.log. " +
			`It ends with the machine's status as its result, such as {"channel":"stable","booted":"v0.9.2","staged":"v0.9.3","rollback":"v0.9.1","reboot_required":true,"rebooting":false}.`,
		"Never reboots unless reboot is true, and then only once the change is staged. Reopen the job to verify the new boot, image digest and requested channel. Without a reboot, the change starts at the next boot; os.reboot starts it now.",
		"One os change runs at a time: another while one runs fails with unavailable.",
		"Once it has started running bootc, the job can't be canceled: job.cancel fails with refused, since stopping bootc midway could leave the system broken.",
		sudoNote,
	}

	rpc.Register(reg, rpc.Spec{
		Name:    "os.status",
		Summary: "Show the version this machine runs, any update waiting, the rollback version and the channel it follows.",
		Notes:   []string{sudoNote},
		Examples: []rpc.Example{
			{Title: "An update downloaded", Params: struct{}{}, Result: status},
		},
		Safety:     rpc.ReadOnly,
		Capability: capability,
	}, func(ctx context.Context, _ struct{}) (Status, error) {
		state, err := s.machine(nil, nil).State(ctx)
		if err != nil {
			return Status{}, mapErr(err)
		}
		return StatusOf(state), nil
	})

	job.RegisterStart[Result](reg, rpc.Spec{
		Name:        "os.update",
		Summary:     "Apply the downloaded update, downloading one first if none is waiting, as a job.",
		Description: "A machine that stays on a release isn't updated; os.switch to stable to follow updates again.",
		Notes:       jobNotes,
		Examples: []rpc.Example{
			{Title: "Stage the update for the next boot", Params: ChangeParams{}, Result: started("os.update")},
			{Title: "Update and reboot into it", Params: ChangeParams{Reboot: true}, Result: started("os.update")},
		},
		Safety:     rpc.Mutating,
		Capability: capability,
	}, func(ctx context.Context, p ChangeParams) (job.Snapshot, error) {
		return s.start(ctx, "os.update", p.Reboot, "", func(ctx context.Context, m linux.Machine) error {
			return m.Update(ctx)
		})
	})

	job.RegisterStart[Result](reg, rpc.Spec{
		Name:    "os.switch",
		Summary: "Switch the channel this machine follows, as a job.",
		Description: "Stages the newest version on the channel: stable for releases, dev for builds of main or a branch, or a release such as v0.2.1, which the machine then stays on. " +
			"Switching to the channel it already follows changes nothing.",
		Notes: jobNotes,
		Examples: []rpc.Example{
			{Title: "Follow dev from the next boot", Params: SwitchParams{Channel: "dev"}, Result: started("os.switch")},
			{Title: "Stay on a release, rebooting into it", Params: SwitchParams{Channel: "v0.9.1", Reboot: true}, Result: started("os.switch")},
		},
		Safety:     rpc.Mutating,
		Capability: capability,
	}, func(ctx context.Context, p SwitchParams) (job.Snapshot, error) {
		channel, err := linux.ParseChannel(p.Channel)
		if err != nil {
			return job.Snapshot{}, rpc.NewError(rpc.CodeBadRequest, err.Error()).WithField("channel")
		}
		return s.start(ctx, "os.switch", p.Reboot, channel, func(ctx context.Context, m linux.Machine) error {
			return m.Switch(ctx, channel)
		})
	})

	job.RegisterStart[Result](reg, rpc.Spec{
		Name:    "os.rollback",
		Summary: "Queue the previous version for the next boot, as a job.",
		Description: "Discards any update waiting for the next boot. If a rollback is already queued, it's left queued, since rolling back again would undo it. " +
			"The job fails when there's no previous version.",
		Notes: jobNotes,
		Examples: []rpc.Example{
			{Title: "Roll back at the next boot", Params: ChangeParams{}, Result: started("os.rollback")},
			{Title: "Roll back now", Params: ChangeParams{Reboot: true}, Result: started("os.rollback")},
		},
		Safety:     rpc.Mutating,
		Capability: capability,
	}, func(ctx context.Context, p ChangeParams) (job.Snapshot, error) {
		return s.start(ctx, "os.rollback", p.Reboot, "", func(ctx context.Context, m linux.Machine) error {
			return m.Rollback(ctx)
		})
	})

	job.RegisterStart[Result](reg, rpc.Spec{
		Name:    "os.reboot",
		Summary: "Reboot the machine now, as a job, into whatever is staged for the next boot.",
		Description: "The machine, its server and every session on it go down, whether or not anything is staged. " +
			"Check the original job after reconnecting. Success requires a new boot_id on this host and the expected staged deployment, if any.",
		Notes: []string{sudoNote},
		Examples: []rpc.Example{
			{Title: "Reboot", Params: struct{}{}, Result: started("os.reboot")},
		},
		Safety:     rpc.Mutating,
		Capability: capability,
	}, func(ctx context.Context, _ struct{}) (job.Snapshot, error) {
		return s.startJob(ctx, "os.reboot", func(ctx context.Context, o *job.Job, before linux.State) (any, error) {
			if !o.TrySetUncancelable() {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			entry := before.StagedEntry
			if before.NextIsRollback {
				entry = before.RollbackEntry
			} else if entry != nil && entry.DownloadOnly {
				entry = nil
			}
			expected := s.expectBoot(entry, "", entry != nil || before.NextIsRollback)
			if err := o.Expect(expected); err != nil {
				return nil, err
			}
			o.Logf(RebootLogPrefix+"%s.", next(before))
			if err := s.machine(o, nil).Bootc.Reboot(ctx); err != nil {
				return nil, mapErr(err)
			}
			return Result{Status: StatusOf(before), Rebooting: true}, s.awaitShutdown(ctx, o, expected.VerifyBy)
		})
	})
}

// sudoRules are the sudoers command specs for exactly the commands os.*
// runs with sudo -n, as `bootc`'s and `systemctl`'s paths on Atelier OS.
// The last is a regular expression (sudo 1.9.10 or later) for the
// channels os.switch takes.
var sudoRules = []string{
	"/usr/bin/bootc status --json",
	"/usr/bin/bootc upgrade --download-only",
	"/usr/bin/bootc upgrade --from-downloaded",
	"/usr/bin/bootc upgrade --from-downloaded --apply",
	"/usr/bin/bootc rollback",
	"/usr/bin/bootc rollback --apply",
	"/usr/bin/systemctl reboot",
	"/usr/bin/bootc ^switch --download-only " + regexp.QuoteMeta(linux.Image+":") + `(stable|dev|v[0-9]+\.[0-9]+\.[0-9]+)$`,
}

// sudoersHint says how to let the server's user run sudoRules.
var sudoersHint = "Add this line, with the server's user, to /etc/sudoers.d/atelier-os with sudo visudo -f /etc/sudoers.d/atelier-os: <user> ALL=(root) NOPASSWD: " + strings.Join(sudoRules, ", ")

// sudoNote is the privilege os.* needs.
var sudoNote = "bootc needs root: the server runs it with sudo -n, never asking for a password. Where sudo would ask, calls fail with refused until the server's user may run exactly the commands os.* runs without one, or the server runs as root. " + sudoersHint

// next is the version the next boot starts.
func next(s linux.State) string {
	if s.Next != "" {
		return s.Next
	}
	return s.Booted
}

// start starts change as a job of kind, rebooting into what it stages if
// reboot, and ending with the machine's status.
func (s *service) start(ctx context.Context, kind string, reboot bool, channel string, change func(context.Context, linux.Machine) error) (job.Snapshot, error) {
	return s.startJob(ctx, kind, func(ctx context.Context, o *job.Job, before linux.State) (any, error) {
		ui := &jobUI{ctx: ctx, o: o, reboot: reboot, service: s, channel: channel}
		m := s.machine(o, ui)
		err := change(ctx, m)
		if ui.stopped {
			return nil, ctx.Err()
		}
		if err != nil {
			// A download can succeed before applying or recording the
			// intended reboot fails. Report what can still be observed.
			if ctx.Err() == nil {
				read, stop := context.WithTimeout(ctx, stateTimeout)
				defer stop()
				if after, readErr := m.State(read); readErr == nil && StatusOf(after) != StatusOf(before) {
					return Result{Status: StatusOf(after)}, mapErr(err)
				}
			}
			return nil, mapErr(err)
		}
		if ui.rebooting != "" {
			return RebootResult(before, kind, ui.rebooting), s.awaitShutdown(ctx, o, ui.verifyBy)
		}
		// The change is made, so the job succeeds even if it was asked to
		// stop meanwhile; read what it left whatever happens to ctx.
		sctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), stateTimeout)
		defer cancel()
		state, err := m.State(sctx)
		if err != nil {
			o.Logf("The change is made, but reading the machine's state afterwards failed: %v", mapErr(err))
			return nil, nil
		}
		return Result{Status: StatusOf(state)}, nil
	})
}

// RebootResult reports the requested boot from the last known state.
// Switching to the rollback release stages a new deployment, which is
// different from rolling back. A staged version is no longer downloaded.
func RebootResult(before linux.State, kind, version string) Result {
	before.Next, before.NextIsRollback, before.Downloaded = version, kind == "os.rollback", ""
	return Result{Status: StatusOf(before), Rebooting: true}
}

// startJob reads the machine's state, so a call that can't run bootc fails
// at once, then starts job as a job of kind, unless another change is
// running: one runs at a time, since bootc changes one system. A call while
// another starts waits to learn its job_id, and never runs bootc.
func (s *service) startJob(ctx context.Context, kind string, fn func(context.Context, *job.Job, linux.State) (any, error)) (job.Snapshot, error) {
	var before linux.State
	return s.jobs.StartExclusive(kind, "os", func() error {
		var err error
		if before, err = s.machine(nil, nil).State(ctx); err != nil {
			return mapErr(err)
		}
		return nil
	}, func(ctx context.Context, o *job.Job) (any, error) {
		return fn(ctx, o, before)
	})
}

// machine is the machine, whose commands log into o, and which asks ui
// whether to reboot. o and ui may be nil when only reading its state.
func (s *service) machine(o *job.Job, ui linux.UI) linux.Machine {
	r := s.runner(o)
	if o != nil {
		r = changing{r, o}
	}
	return linux.Machine{
		Bootc: bootc.Bootc{Runner: r, NoPrompt: true},
		UI:    ui,
	}
}

// changing marks o uncancelable before it runs a command that changes the
// machine: stopping bootc midway could leave the system broken, and sudo
// runs it as root, out of the server's reach anyway.
type changing struct {
	command.Runner
	o *job.Job
}

func (c changing) Run(ctx context.Context, name string, args ...string) error {
	c.o.SetUncancelable()
	return c.Runner.Run(ctx, name, args...)
}

// jobUI is a change's UI: what it says is logged, and it reboots only when
// its call said to.
type jobUI struct {
	service  *service
	verifyBy time.Time
	channel  string
	ctx      context.Context
	o        *job.Job
	reboot   bool
	// rebooting is the version the change is rebooting into.
	rebooting string
	// stopped is set when the job was asked to stop before it could reboot.
	stopped bool
}

func (u *jobUI) Say(message string) { u.o.Log(job.Info, message) }

// Reboot marks the job uncancelable before attempting a reboot. A job already asked
// to stop doesn't reboot: Reboot waits for its ctx to end, so nothing more
// runs, and the job ends canceled.
func (u *jobUI) Reboot(entry *bootc.Entry) (bool, error) {
	if !u.reboot {
		return false, nil
	}
	if !u.o.TrySetUncancelable() {
		u.stopped = true
		<-u.ctx.Done()
		return false, u.ctx.Err()
	}
	expected := u.service.expectBoot(entry, u.channel, true)
	u.verifyBy = expected.VerifyBy
	if err := u.o.Expect(expected); err != nil {
		return false, err
	}
	u.rebooting = entry.Version()
	u.o.Logf(RebootLogPrefix+"%s.", u.rebooting)
	return true, nil
}

// sudoRefusals are what sudo -n prints when it would have asked for a
// password, or won't let the user run the command at all.
var sudoRefusals = []string{
	"a password is required", "a terminal is required", "no password was provided", "incorrect password attempt",
	"is not allowed to execute", "not in the sudoers file", "may not run sudo",
}

// SudoRefused recognizes privilege failures in both the server and direct CLI.
func SudoRefused(err error) bool {
	for _, s := range sudoRefusals {
		if strings.Contains(err.Error(), s) {
			return true
		}
	}
	return false
}

// mapErr refuses a command sudo wouldn't run without a password.
func mapErr(err error) error {
	if SudoRefused(err) {
		return rpc.Errorf(rpc.CodeRefused, "%v: bootc needs root, and sudo won't run it for the server without a password. "+
			"Let this user run exactly the commands os.* runs with sudo without a password, or run atelier server as root. %s", err, sudoersHint)
	}
	return err
}

func (r Result) HistoryResult() any { return r }
