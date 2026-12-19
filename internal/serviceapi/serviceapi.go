// Package serviceapi serves service.*: the user services Atelier manages on
// this machine, over the API. service.list reads their state and versions;
// service.restart restarts one as a job; service.repair repairs t3's as a
// job; service.logs streams one's log as a job's log lines. When the
// services' versions change, the server publishes them as a service.versions
// event; see versions.go.
//
// Only the services in the table below can be touched, each by its fixed
// unit or label: a name outside it is not_found, and never reaches
// systemctl, launchctl, journalctl or tail.
//
//	name     Linux (systemd user unit)   macOS (launchd label, gui/<uid> domain)
//	atelier  atelier.service             dev.atelier.server
//	rex      rex.service                 none: Rex.app runs its own server
//	t3       t3code.service              com.t3tools.t3code.service
//
// Logs come from the journal, except where a service writes its own file:
// t3 sends its output to $T3CODE_HOME/userdata/logs/boot-service.log
// (~/.t3 unless $T3CODE_HOME is an absolute path) on both platforms, and
// Atelier on macOS to ~/Library/Logs/Atelier/server.log. On Linux, a
// missing file falls back to the journal. The macOS names are t3's and our
// own installers'. A Mac is a desktop, whose Rex.app runs its own server,
// which isn't managed.
//
// The methods need the platform's service manager: the systemd capability
// on Linux, live while systemd's user manager answers, or the launchd
// capability on macOS, live while launchctl can read the user's gui domain.
// Elsewhere neither exists, so the methods are not_supported.
package serviceapi

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/t3"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/macapp"
	"github.com/jeremytondo/atelier/internal/probe"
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
	// what a job's log keeps.
	DefaultLines = 200
	MaxLines     = 2000
	// maxFollow is how long service.logs follows a log before it ends on
	// its own, so a follow nobody cancels doesn't run forever.
	maxFollow = time.Hour
	// maxFollows bounds concurrent log follows per service so followers can't
	// pile up.
	maxFollows = 2
	// readTimeout bounds service.list, unless the caller's deadline is
	// sooner.
	readTimeout = 15 * time.Second
	// selfRestartDelay is how long restarting atelier waits before acting,
	// so the answer, and the job's first events, reach the caller first.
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
	// MacReport reads the installed and running builds through the signed helper.
	MacReport func(context.Context) (macapp.Report, error)
	// Platform defaults to the machine's, runtime.GOOS.
	Platform service.Platform
	// Home is the user's home directory; it defaults to os.UserHomeDir.
	Home string
	// T3Home is T3 Code's data directory; it defaults to t3.Home's.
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
	// Versions read the running services' versions.
	Versions VersionProbes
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
	t3Logs := ""
	if cfg.T3Home != "" {
		t3Logs = filepath.Join(cfg.T3Home, "userdata", "logs", "boot-service.log")
	}
	if cfg.Platform == service.MacOS {
		const t3Label = "com.t3tools.t3code.service"
		t3Plist := filepath.Join(cfg.Home, "Library", "LaunchAgents", t3Label+".plist")
		return []managed{
			{name: Atelier, unit: m.Unit(), ctl: m.Controller(), plist: m.UnitPath(), logFile: m.LogPath()},
			{name: Rex, unsupported: "rex has no service on macOS: Rex.app runs its own server, which Atelier doesn't manage"},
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
	Name    Name      `json:"name" doc:"atelier, rex or t3."`
	Manager string    `json:"manager" doc:"systemd on Linux, launchd on macOS."`
	Unit    string    `json:"unit,omitempty" doc:"The systemd user unit, such as rex.service, or the launchd label, such as dev.atelier.server; absent when the service has none on this platform."`
	State   string    `json:"state" doc:"systemd's ActiveState (active, inactive, failed, ...) or LoadState when it isn't loaded (not-found, masked, ...); launchd's state (running, waiting, ...) or not_loaded; unsupported when the service has no unit on this platform; unknown when it can't be read."`
	Active  bool      `json:"active" doc:"Whether it runs: systemd's active, or launchd's running."`
	Detail  string    `json:"detail,omitempty" doc:"systemd's SubState and whether the unit is enabled, or launchd's pid."`
	PID     int       `json:"pid,omitempty" doc:"Its main process."`
	Since   time.Time `json:"since,omitzero" doc:"When it last became active (systemd only)."`
	Error   string    `json:"error,omitempty" doc:"Why its state couldn't be read, or why it isn't managed on this platform."`
	// Versions and Verdict sit beside the state, which they don't replace:
	// rex on macOS is unsupported, yet has versions.
	Versions Versions `json:"versions" doc:"Its versions: running, installed, whether it needs a restart or is behind, and its channel."`
	Verdict  *Verdict `json:"verdict,omitempty" doc:"t3's own verdict on its service, from t3 service status; absent for the others."`
}

// List is service.list's result.
type List struct {
	Services []Service `json:"services" doc:"Every managed service: atelier, rex and t3."`
}

// RestartParams are service.restart's params.
type RestartParams struct {
	Name  Name `json:"name" doc:"atelier, rex or t3."`
	Force bool `json:"force,omitempty" doc:"Restart atelier even while other jobs run, which the restart cuts short. Only for atelier."`
}

// RepairParams are service.repair's params.
type RepairParams struct {
	Name Name `json:"name" doc:"The service to repair: only t3 has a repair."`
}

// RepairResult is service.repair's job result.
type RepairResult struct {
	Name     Name    `json:"name"`
	Repaired bool    `json:"repaired" doc:"Whether t3 service install ran; false when T3 said its service was already installed."`
	Command  string  `json:"command,omitempty" doc:"What ran, such as /home/me/.t3/runtime/versions/0.1.14/t3 service install."`
	Verdict  Verdict `json:"verdict" doc:"T3's verdict once done."`
}

// LogsParams are service.logs's params.
type LogsParams struct {
	Name   Name `json:"name" doc:"atelier, rex or t3."`
	Lines  *int `json:"lines,omitempty"`
	Follow bool `json:"follow,omitempty"`
}

// JSONSchema keeps the advertised log limits in sync with the service.
func (LogsParams) JSONSchema() *rpc.Schema {
	type fields LogsParams
	s := rpc.SchemaFor[fields]()
	s.Properties["lines"].Description = fmt.Sprintf("Start with the most recent lines. Accepts 0 to %d and defaults to %d.", MaxLines, DefaultLines)
	s.Properties["follow"].Description = fmt.Sprintf("Stream new lines until job.cancel or for up to %gh.", maxFollow.Hours())
	return s
}

// LogsResult is service.logs's job result.
type LogsResult struct {
	Name   Name   `json:"name"`
	Source string `json:"source" doc:"Where the lines came from: journal, or the log file's path."`
}

// svc serves service.*.
type svc struct {
	hostID     string
	macReport  func(context.Context) (macapp.Report, error)
	instanceID string
	jobs       *job.Engine
	// life is the server's lifetime.
	life     context.Context
	runner   service.Runner
	manager  string
	services []managed
	// supported is false on a platform with no service manager to drive.
	supported bool
	selfDelay time.Duration
	selfWait  time.Duration

	// mu is held while a follow starts, and guards follows: each service's
	// running follows' job_ids.
	mu      sync.Mutex
	follows map[Name][]string

	// probe checks that the service manager answers.
	probe *probe.Cached

	// What versions.go reads the services' versions with.
	platform    service.Platform
	home        string
	t3Home      string
	atelierUnit string
	rexUnit     string
	probes      VersionProbes
	publish     func(topic string, data any) error
	vs          versionState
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
		cfg.T3Home = t3.Home(cfg.Home)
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
	cfg.versionDefaults()
	s := &svc{
		hostID: srv.HostID(), macReport: cfg.MacReport, instanceID: srv.InstanceID(), jobs: srv.Jobs(), life: srv.Context(), runner: cfg.Runner,
		selfDelay: cfg.SelfRestartDelay, selfWait: cfg.SelfRestartWait, follows: map[Name][]string{},
		platform: cfg.Platform, home: cfg.Home, t3Home: cfg.T3Home, probes: cfg.Versions, publish: srv.Publish,
	}
	s.vs.kick, s.vs.firstRead = make(chan struct{}, 1), make(chan struct{})
	m, err := service.New(service.Config{Platform: cfg.Platform, Home: cfg.Home, UID: *cfg.UID, Runner: cfg.Runner})
	if err == nil {
		s.supported = true
		s.services = table(cfg, m)
		if cfg.Platform == service.Linux {
			s.atelierUnit, s.rexUnit = m.UnitPath(), m.RexUnitPath()
		}
		srv.Jobs().RegisterVerifier("service.restart", s.verifyRestart)
		srv.Jobs().RegisterVerifier("service.update", s.verifyUpdate) // Saved by revision 9.
		srv.Jobs().RegisterVerifier(UpdateMethod, s.verifyUpdate)
		srv.Go(s.watch)
	} else {
		// Nothing to drive, but the capability is still named after the
		// platform's service manager.
		m = &service.Manager{Config: service.Config{Platform: cfg.Platform}}
	}
	s.manager = m.ServiceManager()
	// The service manager answers when it can read atelier's state,
	// installed or not.
	s.probe = &probe.Cached{TTL: probeTTL, Timeout: probeTimeout, Life: s.life, Check: func(ctx context.Context) bool {
		_, err := s.services[0].ctl.State(ctx)
		return err == nil
	}}
	srv.AddCapability(s.manager, func(context.Context) bool { return s.supported && s.probe.Live() })
	s.register(srv.Registry())
}

// CommandMethods builds offline help without a server, probes or watchers.
// Narrow names and line counts to the requests the service accepts. On the
// wire these checks stay in the handlers so lookup and policy errors retain
// their existing codes (not_found, refused and not_supported).
func CommandMethods() map[string]rpc.MethodDefinition {
	reg := rpc.New(nil)
	new(svc).register(reg)
	methods := map[string]rpc.MethodDefinition{}
	for _, m := range reg.StaticCatalog().Methods {
		if !strings.HasPrefix(m.Name, "service.") && !strings.HasPrefix(m.Name, "atelier.") {
			continue
		}
		switch m.Name {
		case "service.repair":
			m.Params.Properties["name"].Enum = []string{string(T3)}
		case "service.logs", "service.restart":
			m.Params.Properties["name"].Enum = []string{string(Atelier), string(Rex), string(T3)}
		}
		if lines := m.Params.Properties["lines"]; lines != nil {
			lines.Minimum, lines.Maximum = new(int64(0)), new(int64(MaxLines))
		}
		methods[m.Name] = m
	}
	return methods
}

func (s *svc) register(reg *rpc.Registry) {
	s.registerVersion(reg)
	s.registerUpdate(reg)
	since := time.Date(2026, 11, 29, 12, 55, 24, 0, time.UTC)
	rex := Service{Name: Rex, Manager: "systemd", Unit: "rex.service", State: "active", Active: true, Detail: "running, enabled", PID: 13257, Since: since,
		Versions: Versions{Running: "1.0.2-snapshot.2714", Installed: "1.0.2.3099+3f2a1c9", NeedsRestart: new(true), Behind: new(false), Channel: "snapshot", CheckedAt: since}}
	names := "Only atelier, rex and t3 can be named; any other name fails with not_found and touches nothing."

	rpc.Register(reg, rpc.Spec{
		Name:    "service.list",
		Summary: "List the user services Atelier manages (atelier, rex, t3), their state in systemd or launchd, and their versions.",
		Description: "On Linux, they're systemd user units: atelier.service, rex.service and t3code.service. " +
			"On macOS, they're launchd agents in the user's gui domain: dev.atelier.server and com.t3tools.t3code.service; rex has none there, so it's listed as unsupported, though its versions are still read from the server Rex.app runs. " +
			"Each service's versions sit beside its state: the running one, the installed one a restart would start, whether they differ (needs_restart), whether a newer one is out (behind), and the channel it follows. For t3, verdict is T3's own, from t3 service status.",
		Notes: []string{
			"versions.running comes from the running process: this server's build for atelier, Rex's server.version for rex, T3's runtime file and environment descriptor for t3. versions.installed is, on Linux, the mise install the unit's ExecStart links to (atelier and rex) and, on macOS, the core inside Atelier.app (atelier); for t3 it's the t3@<version> t3 service status names. Rex's installed version on macOS isn't read, since Rex.app updates itself.",
			"needs_restart compares them: core versions without their v; Rex's by release, then by build number when both give one, so mise's 1.0.2.3099+<commit> matches the server's 1.0.2-snapshot.3099; t3's as strings. It's absent when either is unknown, or they can't be compared, such as a devel core, or a Rex preview against its install.",
			"behind comes from mise outdated (with MISE_USE_VERSIONS_HOST=0) for github:jeremytondo/atelier and http:rex on Linux, each checked when first read, when its installed version changes and hourly, never on a call; a failed check is tried again on the next read, keeping the last answer meanwhile. checked_at says when it was last answered. It's absent when unknown: always on macOS, where Homebrew and Rex.app's own updater would each need their own check, and for t3, which updates itself.",
			"channel comes from the version: a core vX.Y.Z is stable and a devel build dev; Rex's -preview.N and -snapshot.N suffixes, or none for stable; T3's -nightly suffix. unknown when there's no version to read it from.",
			"Versions are read in the background when the server starts, every 5 minutes, and after a restart or repair, never by service.list itself: it answers with the last read, waiting up to 5 seconds (less when the caller's deadline is near) for the first one just after the server starts, which is done before mise is asked about behind (channel is unknown if that read isn't done). When they change, the server publishes them as a service.versions event, {services: [{name, versions, verdict?}]}.",
		},
		Examples: []rpc.Example{
			{Title: "On Linux", Params: struct{}{}, Result: List{Services: []Service{
				{Name: Atelier, Manager: "systemd", Unit: "atelier.service", State: "active", Active: true, Detail: "running, enabled", PID: 2210, Since: since,
					Versions: Versions{Running: "v0.5.0", Installed: "0.5.0", NeedsRestart: new(false), Behind: new(false), Channel: ChannelStable, CheckedAt: since}},
				rex,
				{Name: T3, Manager: "systemd", Unit: "t3code.service", State: "failed", Detail: "enabled",
					Versions: Versions{Running: "0.1.14-nightly.20261203.5664", Channel: "nightly"},
					Verdict:  &Verdict{Status: "needs_repair", Detail: "Status: needs an update or repair"}},
			}}},
		},
		Safety:     rpc.ReadOnly,
		Capability: s.manager,
	}, func(ctx context.Context, _ struct{}) (List, error) {
		ctx, cancel := context.WithTimeout(ctx, readTimeout)
		defer cancel()
		s.awaitFirstRead(ctx)
		versions := s.current()
		list := List{Services: make([]Service, len(s.services))}
		for i, m := range s.services {
			list.Services[i] = s.state(ctx, m, versions[m.name])
		}
		return list, nil
	})

	job.RegisterStart[RepairResult](reg, rpc.Spec{
		Name:    "service.repair",
		Summary: "Repair t3's service, as T3's own status says to, as a job.",
		Description: "Runs t3 service status, and when it says the service needs an update or repair, runs `<t3> service install` with the t3 its Next line names, " +
			"as the dotfiles' workstation hook does. That points T3's systemd unit or launchd agent at the build T3 runs now, and restarts T3's server, which interrupts every thread running in it.",
		Notes: []string{
			"Only t3 has a repair: any other managed service is refused, and a name outside the table is not_found.",
			"The t3 that's run is the one the Next line names only when it's an executable t3 directly in $T3CODE_HOME/runtime/versions/<version>/ (~/.t3 by default); anything else it names is never run, and ~/.local/bin/t3, T3's launcher, runs instead, as the hook falls back to it. The job's log says when that happens.",
			"Returns the job at once, running. Use job.wait or atelier job wait <job_id> --timeout 3m on the same server. " +
				`It ends with {"name":"t3","repaired":true,"command":"…/t3 service install","verdict":{"status":"installed",…}}; when T3 says the service is installed already, nothing runs and repaired is false. ` +
				"A service that isn't installed fails with not_found, and isn't installed; one T3 still says needs repair afterwards fails.",
			"It doesn't run alongside a restart of t3: either fails with unavailable while the other runs. Once t3 service install runs, job.cancel can't stop it.",
			"From another machine, run it with host.call, or atelier --host NAME service repair t3.",
		},
		Examples: []rpc.Example{
			{Title: "Repair t3", Params: RepairParams{Name: T3}, Result: job.ExampleStart("service.repair")},
		},
		Safety:     rpc.Mutating,
		Capability: s.manager,
	}, s.repair)

	job.RegisterStart[Service](reg, rpc.Spec{
		Name:    "service.restart",
		Summary: "Restart one of the user services Atelier manages (atelier, rex or t3), as a job.",
		Description: "Runs `systemctl --user restart <unit>` on Linux, or `launchctl kickstart -k gui/<uid>/<label>` on macOS. " +
			"A service that isn't installed fails with not_found, and isn't started.",
		Notes: []string{
			names,
			"Returns the job at once, running. Use job.wait or atelier job wait <job_id> --timeout 2m on the same server. " +
				`It ends with the service's state once restarted as its result, such as {"name":"rex","manager":"systemd","unit":"rex.service","state":"active","active":true,"pid":13301}.`,
			"One restart of a service runs at a time: another fails with unavailable, naming the running job.",
			"Restarting atelier is refused when atelier's service doesn't run this server (its pid isn't this server's), and fails with unavailable, naming them, while other jobs run, since the restart would cut them short; force restarts it anyway. service.logs jobs don't count.",
			"Restarting atelier restarts this server: the job is returned, then a second later the server asks its service manager to restart it (with systemctl --no-block on Linux) and goes away as a new one starts, so you rarely see the job end. " +
				"Reconnect to the same job. Verification checks a new instance_id and the service manager’s PID. job.cancel stops it within that second. " +
				"If this server is still running 30 seconds after asking, it doesn't run as the atelier service, and the job fails.",
		},
		Examples: []rpc.Example{
			{Title: "Restart rex", Params: RestartParams{Name: Rex}, Result: job.ExampleStart("service.restart")},
			{Title: "Restart this server", Params: RestartParams{Name: Atelier}, Result: job.ExampleStart("service.restart")},
			{Title: "Restart this server, cutting running jobs short", Params: RestartParams{Name: Atelier, Force: true}, Result: job.ExampleStart("service.restart")},
		},
		Safety:     rpc.Mutating,
		Capability: s.manager,
	}, s.restart)

	job.RegisterStart[LogsResult](reg, rpc.Spec{
		Name:    "service.logs",
		Summary: "Stream one managed service's log (atelier, rex or t3) as a job's log lines.",
		Description: "Reads the latest lines of the service's log, from the user journal (journalctl --user --unit) or, for a service that writes its own log file, with tail. " +
			"With follow, keeps streaming new lines as they're written.",
		Notes: []string{
			names,
			"Returns the job at once, running. Its lines stream as job.log events, and job.get with include_logs, or atelier job logs <job_id> [-f], reads them. " +
				`Without follow, it ends once the lines are read, with {"name":"rex","source":"journal"} as its result.`,
			fmt.Sprintf("A follow ends as canceled on job.cancel or finishes on its own at the time limit. At most %d follows of a service's log run at once. Another fails with unavailable, naming the running ones to job.cancel.", maxFollows),
			"See job.get for log retention limits. Earlier lines only reached job.log subscribers.",
		},
		Examples: []rpc.Example{
			{Title: "The last 50 lines", Params: LogsParams{Name: Rex, Lines: new(50)}, Result: job.ExampleStart("service.logs")},
			{Title: "Follow t3's log", Params: LogsParams{Name: T3, Follow: true}, Result: job.ExampleStart("service.logs")},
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

// state reads m's state, saying why when it can't, beside its versions.
func (s *svc) state(ctx context.Context, m managed, v ServiceVersions) Service {
	out := Service{Name: m.name, Manager: s.manager, Unit: m.unit, Versions: v.Versions, Verdict: v.Verdict}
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
	out.Active = st.Running()
	out.Since = st.Since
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

// Validate checks the combination independently of live service state.
func (p RestartParams) Validate() error {
	if p.Force && p.Name != Atelier {
		return rpc.NewError(rpc.CodeBadRequest, "force is only for restarting atelier").WithField("force")
	}
	return nil
}

func (s *svc) restart(ctx context.Context, p RestartParams) (job.Snapshot, error) {
	m, err := s.lookup(p.Name)
	if err != nil {
		return job.Snapshot{}, err
	}
	if err := p.Validate(); err != nil {
		return job.Snapshot{}, err
	}
	// One restart of a service runs at a time, and it checks first, while
	// that's held.
	return s.jobs.StartExclusive("service.restart", exclusiveKey(m.name), func() error {
		return s.canRestart(ctx, m, p.Force)
	}, func(ctx context.Context, o *job.Job) (any, error) {
		if m.name == Atelier {
			return s.restartSelf(ctx, o, m, job.Verification{})
		}
		// Once asked, the service manager restarts it whatever happens to
		// the job, so neither job.cancel nor shutdown cuts the restart short.
		o.SetUncancelable()
		o.Logf("Restarting %s.", m.unit)
		ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restartTimeout)
		defer cancel()
		if err := m.ctl.Restart(ctx); err != nil {
			return nil, err
		}
		// The versions are read again in the background, once the service
		// has had a moment to come up; the result's are from before.
		s.refreshVersions()
		return s.state(ctx, m, s.current()[m.name]), nil
	})
}

// exclusiveKey is the job engine's key that one restart or repair of name
// holds, so they never overlap.
func exclusiveKey(name Name) string {
	return "service:" + string(name)
}

// repairTimeout bounds t3 service install.
const repairTimeout = 2 * time.Minute

// repair is service.repair: only t3 has a repair, which T3's own status
// says how to do.
func (s *svc) repair(_ context.Context, p RepairParams) (job.Snapshot, error) {
	// A name outside the table is not_found; any other but t3 is refused,
	// whether or not this platform manages it.
	m, err := s.lookup(p.Name)
	if err != nil && (p.Name == T3 || rpc.AsError(err).Data.Code == rpc.CodeNotFound) {
		return job.Snapshot{}, err
	}
	if p.Name != T3 {
		return job.Snapshot{}, rpc.Errorf(rpc.CodeRefused, "%s has no repair: only t3's service can be repaired; use service.restart", p.Name).WithField("name")
	}
	return s.jobs.StartExclusive("service.repair", exclusiveKey(m.name), nil, s.repairT3)
}

// repairT3 asks t3 service status how the service stands and, when it needs
// repair, runs t3 service install with the build RepairBinary chooses.
func (s *svc) repairT3(ctx context.Context, o *job.Job) (any, error) {
	launcher := t3.Launcher(s.home)
	st, err := t3.ReadServiceStatus(ctx, launcher)
	if err != nil {
		return nil, rpc.Errorf(rpc.CodeUnavailable, "can't tell how T3's service stands: %v", err)
	}
	o.Logf("%s", st.Line)
	res := RepairResult{Name: T3, Verdict: Verdict{Status: st.Verdict, Version: st.Version, Detail: st.Line}}
	switch st.Verdict {
	case t3.ServiceInstalled:
		o.Logf("Nothing to repair.")
		return res, nil
	case t3.ServiceNotInstalled:
		return nil, rpc.NewError(rpc.CodeNotFound, "T3's service isn't installed, so there's nothing to repair; t3 service install installs it")
	case t3.ServiceNeedsRepair:
	default:
		return nil, rpc.Errorf(rpc.CodeUnavailable, "t3 service status said %q, which Atelier doesn't read", st.Line)
	}
	bin, ignored, err := t3.RepairBinary(s.t3Home, s.home, st.Next)
	if err != nil {
		if ignored != "" {
			o.Logf("%s.", ignored)
		}
		return nil, rpc.NewError(rpc.CodeNotFound, err.Error())
	}
	if ignored != "" {
		o.Logf("%s; running %s instead.", ignored, bin)
	}
	res.Command = bin + " service install"
	// t3 service install restarts T3's server; once it runs, it's let
	// finish, whatever happens to the job.
	if !o.TrySetUncancelable() {
		return nil, ctx.Err()
	}
	o.Logf("Running %s, which restarts T3's server and interrupts its running threads.", res.Command)
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), repairTimeout)
	defer cancel()
	stdout, stderr := o.Writer(job.Stdout), o.Writer(job.Stderr)
	err = service.ExecRunner{}.Run(rctx, stdout, stderr, bin, "service", "install")
	stdout.Close()
	stderr.Close()
	if err != nil {
		return nil, fmt.Errorf("%s: %w", res.Command, err)
	}
	res.Repaired = true
	res.Verdict = Verdict{Status: t3.ServiceUnknown}
	after, err := t3.ReadServiceStatus(rctx, launcher)
	if err != nil {
		s.refreshVersions()
		return res, rpc.Errorf(rpc.CodeUnavailable, "%s ran, but how T3's service stands after can't be read: %v", res.Command, err)
	}
	res.Verdict = Verdict{Status: after.Verdict, Version: after.Version, Detail: after.Line}
	o.Logf("%s", after.Line)
	// Read the versions again before ending, so service.list, and the
	// service.versions event, show the repair as soon as the job does; if
	// there's no time left for that, the watcher reads them soon.
	if !s.readVersions(rctx) {
		s.refreshVersions()
	}
	if after.Verdict != t3.ServiceInstalled {
		return res, rpc.Errorf(rpc.CodeUnavailable, "%s ran, but T3 still says %q", res.Command, after.Line)
	}
	return res, nil
}

// canRestart checks that m may be restarted. Restarting starts a service
// that's stopped, but never one that isn't installed. Restarting atelier
// must restart this server, not another, and not cut other jobs short
// unless forced.
func (s *svc) canRestart(ctx context.Context, m managed, force bool) error {
	st, err := m.ctl.State(ctx)
	if err != nil {
		return err
	}
	if !m.installed(st.State) {
		return rpc.Errorf(rpc.CodeNotFound, "%s isn't installed: %s has no %s", m.name, s.manager, m.unit)
	}
	if m.name != Atelier {
		return nil
	}
	if pid := os.Getpid(); st.PID != pid {
		return rpc.Errorf(rpc.CodeRefused, "%s's main pid is %d, not this server's %d: this server doesn't run as %s, so restarting it wouldn't restart this server", m.unit, st.PID, pid, m.unit)
	}
	jobs := s.jobs.List(job.Running)
	if jobs == nil {
		return job.UnavailableHistory()
	}
	if force {
		return nil
	}
	var running []string
	for _, snap := range jobs {
		if s.jobs.Private(snap.Kind) {
			return rpc.NewError(rpc.CodeUnavailable, "another job is running. Wait for it to finish before restarting atelier")
		}
		if snap.Kind != "service.logs" {
			running = append(running, snap.JobID+" ("+snap.Kind+")")
		}
	}
	if len(running) > 0 {
		return rpc.Errorf(rpc.CodeUnavailable, "restarting atelier would cut short the jobs running: %s; job.wait for them, or pass force", strings.Join(running, ", "))
	}
	return nil
}

// restartSelf restarts atelier, which is this server when it runs as its
// service. It waits a moment first, so the caller gets its answer before
// the server goes away; the job can be canceled until then. Once asked, the
// replacement must prove its identity before the job can succeed.
func (s *svc) restartSelf(ctx context.Context, o *job.Job, m managed, v job.Verification) (any, error) {
	o.Logf("Restarting %s in %s: if it runs this server, the server goes away, so reconnect and check that server.status's instance_id changed.", m.unit, s.selfDelay)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(s.selfDelay):
	}
	// From here, the restart goes ahead: neither job.cancel nor the server's
	// shutdown, which it begins, stops it, and shutdown doesn't wait for it.
	// Asked to stop first, it doesn't restart at all.
	if !o.TrySetUncancelable() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	rctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), restartTimeout)
	defer cancel()
	v.PreviousInstance = s.instanceID
	v.VerifyBy = time.Now().UTC().Add(2 * time.Minute)
	if err := o.Expect(v); err != nil {
		return nil, err
	}
	err := m.ctl.Restart(rctx)
	// The service manager stopping this server may kill the command that
	// asked it to: that's the restart going ahead, not failing.
	if err != nil && s.life.Err() == nil && !strings.Contains(err.Error(), "signal: ") {
		return nil, err
	}
	o.Logf("Asked %s to restart %s; waiting for it to stop this server.", s.manager, m.unit)
	select {
	case <-s.life.Done():
		return nil, job.ErrUnverified
	case <-time.After(s.selfWait):
	}
	if err != nil {
		return nil, err
	}
	return nil, rpc.Errorf(rpc.CodeUnavailable, "asked %s to restart %s, but this server was still running %s later: it doesn't run as that service, or the restart is stuck; check service.list", s.manager, m.unit, s.selfWait)
}

func (s *svc) logs(_ context.Context, p LogsParams) (job.Snapshot, error) {
	m, err := s.lookup(p.Name)
	if err != nil {
		return job.Snapshot{}, err
	}
	lines := DefaultLines
	if p.Lines != nil {
		lines = *p.Lines
	}
	if lines < 0 || lines > MaxLines {
		return job.Snapshot{}, rpc.Errorf(rpc.CodeBadRequest, "lines is %d; it must be from 0 to %d", lines, MaxLines).WithField("lines")
	}
	// A service's own log file is all there is on macOS; on Linux, the
	// journal has what the unit logs until the file exists.
	source := "journal"
	if m.logFile != "" {
		if _, err := os.Stat(m.logFile); err == nil || s.manager == "launchd" {
			source = m.logFile
		}
	}
	if !p.Follow {
		return s.jobs.Start("service.logs", s.readLogs(m, source, lines, false))
	}
	// Holding mu until the follow is recorded keeps others from starting
	// past the bounds meanwhile.
	s.mu.Lock()
	defer s.mu.Unlock()
	if ids := s.follows[m.name]; len(ids) >= maxFollows {
		return job.Snapshot{}, rpc.Errorf(rpc.CodeUnavailable, "%d follows of %s's log already run: %s; job.cancel one first", len(ids), m.name, strings.Join(ids, ", "))
	}
	read := s.readLogs(m, source, lines, true)
	snap, err := s.jobs.Start("service.logs", func(ctx context.Context, o *job.Job) (any, error) {
		defer func() {
			s.mu.Lock()
			s.follows[m.name] = slices.DeleteFunc(s.follows[m.name], func(id string) bool { return id == o.ID() })
			s.mu.Unlock()
		}()
		return read(ctx, o)
	})
	if err != nil {
		return job.Snapshot{}, err
	}
	s.follows[m.name] = append(s.follows[m.name], snap.JobID)
	return snap, nil
}

// readLogs is a service.logs job, reading m's log from source.
func (s *svc) readLogs(m managed, source string, lines int, follow bool) job.Func {
	return func(ctx context.Context, o *job.Job) (any, error) {
		fctx := ctx
		if follow {
			var stop context.CancelFunc
			fctx, stop = context.WithTimeout(ctx, maxFollow)
			defer stop()
		}
		stdout, stderr := o.Writer(job.Stdout), o.Writer(job.Stderr)
		var err error
		if source == "journal" {
			err = m.ctl.Logs(fctx, stdout, stderr, lines, follow)
		} else {
			err = service.TailLog(fctx, s.runner, source, stdout, stderr, lines, follow)
		}
		stdout.Close()
		stderr.Close()
		// Following for maxFollow ends the job as if it had read every line.
		if err != nil && !(follow && ctx.Err() == nil && errors.Is(err, context.DeadlineExceeded)) {
			return nil, err
		}
		return LogsResult{Name: m.name, Source: source}, nil
	}
}

// HistoryResult excludes diagnostics and T3's raw status line.
func (s Service) HistoryResult() any {
	s.Error, s.Detail = "", ""
	if s.Verdict != nil {
		v := *s.Verdict
		v.Detail = ""
		s.Verdict = &v
	}
	return s
}

func (r RepairResult) HistoryResult() any {
	r.Verdict.Detail = ""
	return r
}

func (s *svc) verifyRestart(ctx context.Context, v *job.Verification) (job.State, job.HistoricalResult, string) {
	v.Instance = s.instanceID
	m, err := s.lookup(Atelier)
	if err != nil || v.PreviousInstance == "" || v.Instance == v.PreviousInstance {
		return job.Unknown, nil, "replacement server identity unavailable"
	}
	observed := s.state(ctx, m, ServiceVersions{})
	v.ManagedPID = observed.PID
	if observed.PID == 0 {
		return job.Unknown, observed, "could not verify the managed server PID"
	}
	if observed.PID != os.Getpid() {
		return job.Failed, observed, "replacement server is not the managed service"
	}
	return job.Succeeded, observed, ""
}
