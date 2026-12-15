package serviceapi

// Each managed service's versions: the one running now, the one a restart
// would start, whether a newer one is out, and the release channel it
// follows. service.list reports them beside each service's state, and the
// server publishes them as a service.versions event whenever they change, so
// the fleet keeps every peer's without polling.
//
// Where each comes from:
//
//	          running                     installed                         behind
//	atelier   this server's build         Linux: the mise install the       Linux: mise outdated
//	                                      unit's ExecStart links to;
//	                                      macOS: Atelier.app's bundled core
//	rex       Rex's server.version        Linux: the mise install           Linux: mise outdated
//	                                      rex.service's ExecStart links to;
//	                                      macOS: unknown
//	t3        T3's runtime file and        t3 service status's t3@<version>  unknown
//	          environment descriptor
//
// Reading them runs t3 and asks Rex, so they're cached, and only a
// background watcher reads them: when the server starts, then every
// versionsInterval and after a restart; a repair reads them itself before
// it ends. service.list never reads them, though before the first read is
// done it waits for it a little. Checking for newer versions reaches the
// network through mise, so each tool is checked only when its installed
// version changed, or behindInterval after its last check; a check that
// fails is tried again on the next read, keeping what the last one found.
// Anything that can't be read is left out, and what depends on it is
// unknown, never guessed.

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/mise"
	"github.com/jeremytondo/atelier/internal/integrations/rex"
	"github.com/jeremytondo/atelier/internal/integrations/t3"
	"github.com/jeremytondo/atelier/internal/service"
	"github.com/jeremytondo/atelier/internal/version"
)

// TopicVersions is the event published when a service's versions change.
const TopicVersions = "service.versions"

// Timings, which tests may lower.
var (
	// versionsInterval is how often the services' versions are read again.
	versionsInterval = 5 * time.Minute
	// behindInterval is how often mise is asked for a tool's newer
	// versions, unless its installed version changes.
	behindInterval = time.Hour
	// firstReadWait is how long service.list waits, at most, for the first
	// read, when the caller's deadline leaves time for it.
	firstReadWait = 5 * time.Second
)

const (
	// probeVersionTimeout bounds each read of a running version.
	probeVersionTimeout = 10 * time.Second
	// behindTimeout bounds asking mise about one tool.
	behindTimeout = time.Minute
)

// The mise tools the services are installed as on Linux: the core
// (setup.CoreTool) and Rex's server, which rex.service runs.
var miseTools = map[Name]string{
	Atelier: "github:jeremytondo/atelier",
	Rex:     "http:rex",
}

// The channels a version can name. Unknown is any it can't be read from.
const (
	ChannelUnknown = "unknown"
	ChannelStable  = "stable"
	ChannelDev     = "dev"
)

// Versions are a service's versions, beside its state.
type Versions struct {
	Running      string    `json:"running,omitempty" doc:"The version of the process running now; absent when it isn't running, or can't be asked."`
	Installed    string    `json:"installed,omitempty" doc:"The version a restart would start; absent when it can't be read."`
	NeedsRestart *bool     `json:"needs_restart,omitempty" doc:"Whether running and installed differ, so a restart would start another version; absent when either is unknown, or they can't be compared."`
	Behind       *bool     `json:"behind,omitempty" doc:"Whether a newer version is out than the installed one, as mise outdated says on Linux; absent when unknown, as it always is on macOS and for t3."`
	Latest       string    `json:"latest,omitempty" doc:"The newest version out, when behind."`
	Channel      string    `json:"channel" doc:"The release channel the service follows, from its version: stable or dev for atelier, stable, preview or snapshot for rex, nightly or stable for t3; unknown when it can't be read."`
	CheckedAt    time.Time `json:"checked_at,omitzero" doc:"When behind was last checked."`
}

// Verdict is a service's own verdict on how it's installed. Only t3 gives
// one, from t3 service status.
type Verdict struct {
	Status  string `json:"status" doc:"installed, not_installed, needs_repair (its service launches another build than the one T3 runs now: service.repair repairs it) or unknown."`
	Version string `json:"version,omitempty" doc:"The version T3 says its service runs, when installed."`
	Detail  string `json:"detail,omitempty" doc:"T3's Status line, or why it couldn't be read."`
}

// ServiceVersions are one service's versions, and its own verdict.
type ServiceVersions struct {
	Name     Name     `json:"name" doc:"atelier, rex or t3."`
	Versions Versions `json:"versions"`
	Verdict  *Verdict `json:"verdict,omitempty" doc:"t3's own verdict; absent for the others."`
}

// VersionsEvent is a service.versions event's data.
type VersionsEvent struct {
	Services []ServiceVersions `json:"services" doc:"Every managed service's versions, as service.list reports them."`
}

// Needs are what a service needs, from its versions and verdict: restart,
// repair or update (when behind). Unknowns are left out.
func Needs(v Versions, verdict *Verdict) []string {
	var needs []string
	if b := v.NeedsRestart; b != nil && *b {
		needs = append(needs, "restart")
	}
	if verdict != nil && verdict.Status == t3.ServiceNeedsRepair {
		needs = append(needs, "repair")
	}
	if b := v.Behind; b != nil && *b {
		needs = append(needs, "update")
	}
	return needs
}

// VersionsOf are the versions in a service.list result.
func VersionsOf(list List) []ServiceVersions {
	out := make([]ServiceVersions, len(list.Services))
	for i, s := range list.Services {
		out[i] = ServiceVersions{Name: s.Name, Versions: s.Versions, Verdict: s.Verdict}
	}
	return out
}

// VersionProbes read the running services' versions. Nil fields read the
// real machine; tests replace them, so they never touch the user's Rex or
// T3.
type VersionProbes struct {
	// Build is this server's version; it defaults to version.Current's.
	Build func() string
	// Rex asks the running Rex server its version, through rex api call.
	Rex func(ctx context.Context) (string, error)
	// T3 asks the running T3 Code server its version.
	T3 func(ctx context.Context) (string, error)
	// Mise returns mise's path, which checks for newer versions on Linux.
	// It defaults to ~/.local/bin/mise, where its installer puts it, only.
	Mise func() (string, error)
	// AppPath is Atelier.app, whose bundled core runs the server on a Mac;
	// it defaults to service.DefaultAppPath.
	AppPath string
}

// versionState is what's known of the services' versions.
type versionState struct {
	// reading is held while the versions are read and stored, so reads,
	// the watcher's and a repair's, don't overlap, and the last to finish
	// is the newest.
	reading sync.Mutex
	// firstRead is closed once the watcher's first read is done, or it
	// stopped without one.
	firstRead     chan struct{}
	firstReadOnce sync.Once
	// kick asks the watcher to read them again.
	kick chan struct{}

	// mu guards everything below.
	mu sync.Mutex
	// local are each service's versions as last read, without behind; nil
	// before the first read.
	local map[Name]ServiceVersions
	// behind is mise's last answer for each tool it was asked about.
	behind map[Name]behindCheck
	// published is what the last service.versions event carried.
	published []ServiceVersions
}

// behindCheck is mise's last answer about a tool.
type behindCheck struct {
	// installed is the installed version it was asked about.
	installed string
	// outdated is mise's answer, nil when the tool isn't outdated.
	outdated *mise.Outdated
	at       time.Time
}

func (cfg *Config) versionDefaults() {
	p := &cfg.Versions
	if p.Build == nil {
		p.Build = func() string { return version.Current().Version }
	}
	if p.Rex == nil {
		cli := &rex.CLI{Home: cfg.Home}
		p.Rex = func(ctx context.Context) (string, error) {
			var v rex.Version
			if err := cli.Call(ctx, rex.MethodServerVersion, nil, &v); err != nil {
				return "", err
			}
			return v.RexVersion, nil
		}
	}
	if p.T3 == nil {
		client := &t3.Client{Home: cfg.T3Home}
		p.T3 = func(ctx context.Context) (string, error) {
			rt, env, err := client.Environment(ctx)
			if err != nil {
				return "", err
			}
			if env.ServerVersion != "" {
				return env.ServerVersion, nil
			}
			return rt.ServerVersion, nil
		}
	}
	if p.Mise == nil {
		home := cfg.Home
		p.Mise = func() (string, error) {
			path := filepath.Join(home, ".local", "bin", "mise")
			if !filepath.IsAbs(home) || !t3.Executable(path) {
				return "", fmt.Errorf("no mise at %s", path)
			}
			return path, nil
		}
	}
	if p.AppPath == "" {
		p.AppPath = service.DefaultAppPath
	}
}

// watch keeps the versions current until ctx is done: read at once, then
// every versionsInterval or when kicked. The first read is done, for
// service.list, before mise is first asked about behind, which reaches
// the network.
func (s *svc) watch(ctx context.Context) {
	firstDone := func() { s.vs.firstReadOnce.Do(func() { close(s.vs.firstRead) }) }
	defer firstDone()
	ticker := time.NewTicker(versionsInterval)
	defer ticker.Stop()
	for {
		read := s.readVersions(ctx)
		firstDone()
		if read && s.platform == service.Linux && s.checkBehind(ctx) {
			s.publishVersions()
		}
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		case <-s.vs.kick:
		}
	}
}

// refreshVersions asks the watcher to read the versions again, soon.
func (s *svc) refreshVersions() {
	select {
	case s.vs.kick <- struct{}{}:
	default:
	}
}

// readVersions reads every service's running and installed versions, and
// t3's verdict, stores them and publishes them if they changed, reporting
// whether it stored them. A read cut short by ctx is dropped.
func (s *svc) readVersions(ctx context.Context) bool {
	s.vs.reading.Lock()
	defer s.vs.reading.Unlock()
	local := map[Name]ServiceVersions{}
	for _, m := range s.services {
		local[m.name] = s.readOne(ctx, m.name)
	}
	if ctx.Err() != nil {
		return false
	}
	s.vs.mu.Lock()
	s.vs.local = local
	s.vs.mu.Unlock()
	s.publishVersions()
	return true
}

// awaitFirstRead waits for the watcher's first read, for at most
// firstReadWait and half the time ctx leaves, so what's left still reads
// the services' states.
func (s *svc) awaitFirstRead(ctx context.Context) {
	select {
	case <-s.vs.firstRead:
		return
	default:
	}
	wait := firstReadWait
	if deadline, ok := ctx.Deadline(); ok {
		wait = min(wait, time.Until(deadline)/2)
	}
	timer := time.NewTimer(wait)
	defer timer.Stop()
	select {
	case <-s.vs.firstRead:
	case <-timer.C:
	case <-ctx.Done():
	}
}

// readOne reads one service's versions.
func (s *svc) readOne(ctx context.Context, name Name) ServiceVersions {
	sv := ServiceVersions{Name: name}
	v := &sv.Versions
	switch name {
	case Atelier:
		v.Running = s.probes.Build()
		v.Installed = s.atelierInstalled()
		v.Channel = coreChannel(v.Running)
		v.NeedsRestart = coreDiffers(v.Running, v.Installed)
	case Rex:
		v.Running = s.readRunning(ctx, s.probes.Rex)
		if s.platform == service.Linux {
			v.Installed = linkedVersion(s.unitBinary(s.rexUnit))
		}
		v.Channel = channelOf(v.Running)
		v.NeedsRestart = rexDiffers(v.Running, v.Installed)
	case T3:
		v.Running = s.readRunning(ctx, s.probes.T3)
		verdict := s.t3Verdict(ctx)
		sv.Verdict = &verdict
		if verdict.Status == t3.ServiceInstalled {
			v.Installed = verdict.Version
		}
		v.Channel = channelOf(cmp.Or(v.Running, v.Installed))
		v.NeedsRestart = plainDiffers(v.Running, v.Installed)
	}
	return sv
}

// readRunning runs a running-version probe, "" when it fails.
func (s *svc) readRunning(ctx context.Context, read func(context.Context) (string, error)) string {
	ctx, cancel := context.WithTimeout(ctx, probeVersionTimeout)
	defer cancel()
	v, err := read(ctx)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(v)
}

// t3Verdict asks t3 service status.
func (s *svc) t3Verdict(ctx context.Context) Verdict {
	st, err := t3.ReadServiceStatus(ctx, t3.Launcher(s.home))
	if err != nil {
		return Verdict{Status: t3.ServiceUnknown, Detail: err.Error()}
	}
	return Verdict{Status: st.Verdict, Version: st.Version, Detail: st.Line}
}

// atelierInstalled is the core a restart of atelier's service would start:
// on Linux, the mise install its unit's ExecStart links to; on macOS, the
// core bundled in Atelier.app, which runs the server.
func (s *svc) atelierInstalled() string {
	if s.platform == service.Linux {
		return linkedVersion(s.unitBinary(s.atelierUnit))
	}
	// package.sh seals the same core version as Build.core in the app's
	// resources. Older bundles have no stamp. Never run "atelier version"
	// here: it calls this server and the Mac helper for diagnostics.
	contents := filepath.Join(s.probes.AppPath, "Contents")
	core, err := os.Lstat(filepath.Join(contents, "Helpers", "atelier"))
	if err != nil || !core.Mode().IsRegular() || core.Mode()&0o111 == 0 {
		return ""
	}
	stamp := filepath.Join(contents, "Resources", "atelier-core-version")
	info, err := os.Lstat(stamp)
	if err != nil || !info.Mode().IsRegular() || info.Size() > 128 {
		return ""
	}
	data, err := os.ReadFile(stamp)
	if err != nil {
		return ""
	}
	v := strings.TrimSuffix(string(data), "\n")
	if !packagedCore.MatchString(v) {
		return ""
	}
	return v
}

// Stable and development stamps accepted by mac/scripts/package.sh.
var packagedCore = regexp.MustCompile(`^v(?:0|[1-9]\d*)(?:\.(?:0|[1-9]\d*)){2}(?:-dev\.[1-9]\d*\+[0-9a-f]{7,40})?$`)

// unitBinary is the program a systemd unit's ExecStart runs, with %h as
// the user's home, or "" when it can't be read.
func (s *svc) unitBinary(unitPath string) string {
	if unitPath == "" {
		return ""
	}
	data, err := os.ReadFile(unitPath)
	if err != nil {
		return ""
	}
	for line := range strings.SplitSeq(string(data), "\n") {
		value, ok := strings.CutPrefix(strings.TrimSpace(line), "ExecStart=")
		if !ok {
			continue
		}
		value = strings.TrimLeft(value, "-@:+!")
		var bin string
		if rest, ok := strings.CutPrefix(value, `"`); ok {
			end := strings.IndexByte(rest, '"')
			if end < 0 {
				return ""
			}
			bin = strings.NewReplacer(`\\`, `\`, `\"`, `"`).Replace(rest[:end])
		} else {
			bin, _, _ = strings.Cut(value, " ")
		}
		bin = strings.ReplaceAll(bin, "%h", s.home)
		return strings.NewReplacer("%%", "%", "$$", "$").Replace(bin)
	}
	return ""
}

// Read the link the unit actually uses. Core follows mise's global
// selection. Older Core units and Rex use latest.
func linkedVersion(bin string) string {
	if !filepath.IsAbs(bin) {
		return ""
	}
	parts := strings.Split(filepath.Clean(bin), string(filepath.Separator))
	for i := 2; i < len(parts); i++ {
		if parts[i-2] != "installs" || (parts[i] != "latest" && parts[i] != "global") {
			continue
		}
		link := string(filepath.Separator) + filepath.Join(parts[:i+1]...)
		target, err := os.Readlink(link)
		if err != nil {
			return ""
		}
		if _, err := os.Stat(link); err != nil {
			return ""
		}
		return filepath.Base(filepath.Clean(target))
	}
	return ""
}

// checkBehind asks mise, for each tool that's due, whether a newer version
// is out, as mise outdated does, reporting whether it learned anything. A
// tool is due when it's installed and wasn't checked for that version, or
// was checked behindInterval ago. Only a check that succeeds is recorded,
// so one that fails is tried again on the next read, and what the last one
// found stands meanwhile.
func (s *svc) checkBehind(ctx context.Context) bool {
	now := time.Now().UTC()
	s.vs.mu.Lock()
	due := map[Name]string{}
	for name := range miseTools {
		installed := s.vs.local[name].Versions.Installed
		last, ok := s.vs.behind[name]
		if installed != "" && (!ok || last.installed != installed || now.Sub(last.at) >= behindInterval) {
			due[name] = installed
		}
	}
	s.vs.mu.Unlock()
	if len(due) == 0 {
		return false
	}
	path, err := s.probes.Mise()
	if err != nil {
		return false
	}
	learned := false
	for _, name := range []Name{Atelier, Rex} {
		installed, ok := due[name]
		if !ok {
			continue
		}
		t, found, err := s.outdated(ctx, path, miseTools[name])
		if err != nil {
			continue
		}
		check := behindCheck{installed: installed, at: time.Now().UTC()}
		if found {
			check.outdated = &t
		}
		s.vs.mu.Lock()
		if s.vs.behind == nil {
			s.vs.behind = map[Name]behindCheck{}
		}
		s.vs.behind[name] = check
		s.vs.mu.Unlock()
		learned = true
	}
	return learned
}

// Use the same config for version checks and updates. The versions host can
// lag a release, so ask each tool's own source.
func (s *svc) miseCommand(ctx context.Context, path string, args ...string) *exec.Cmd {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = s.home
	cmd.Env = append(cmd.Environ(), mise.GlobalEnv(s.home)...)
	cmd.Env = append(cmd.Env, "MISE_USE_VERSIONS_HOST=0")
	cmd.WaitDelay = time.Second
	return cmd
}

// outdated runs mise outdated for tool, reporting whether it's outdated.
func (s *svc) outdated(ctx context.Context, path, tool string) (mise.Outdated, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, behindTimeout)
	defer cancel()
	cmd := s.miseCommand(ctx, path, mise.OutdatedArgs(s.home, false, []string{tool})...)
	out, err := cmd.Output()
	if err != nil {
		return mise.Outdated{}, false, err
	}
	tools, err := mise.ParseOutdated(out)
	if err != nil {
		return mise.Outdated{}, false, err
	}
	i := slices.IndexFunc(tools, func(t mise.Outdated) bool { return t.Name == tool })
	if i < 0 {
		return mise.Outdated{}, false, nil
	}
	return tools[i], true, nil
}

// current are the services' versions as last read, by name. Before the
// first read, each is unknown. Behind is only reported when mise was asked
// about the version installed now.
func (s *svc) current() map[Name]ServiceVersions {
	s.vs.mu.Lock()
	defer s.vs.mu.Unlock()
	return s.currentLocked()
}

// currentLocked is current, with s.vs.mu held.
func (s *svc) currentLocked() map[Name]ServiceVersions {
	out := make(map[Name]ServiceVersions, len(s.services))
	for _, m := range s.services {
		sv, ok := s.vs.local[m.name]
		if !ok {
			sv = ServiceVersions{Name: m.name, Versions: Versions{Channel: ChannelUnknown}}
		}
		if check, ok := s.vs.behind[m.name]; ok && check.installed == sv.Versions.Installed {
			sv.Versions.Behind = new(check.outdated != nil)
			if check.outdated != nil {
				sv.Versions.Latest = check.outdated.Latest
			}
			sv.Versions.CheckedAt = check.at
		}
		out[m.name] = sv
	}
	return out
}

// ordered are versions in the services' table order.
func (s *svc) ordered(versions map[Name]ServiceVersions) []ServiceVersions {
	out := make([]ServiceVersions, 0, len(s.services))
	for _, m := range s.services {
		out = append(out, versions[m.name])
	}
	return out
}

// publishVersions publishes service.versions when the versions differ from
// those last published, when behind was checked aside. It holds s.vs.mu
// throughout, so versions read later are never published before ones read
// earlier; publishing never blocks.
func (s *svc) publishVersions() {
	s.vs.mu.Lock()
	defer s.vs.mu.Unlock()
	now := s.ordered(s.currentLocked())
	if sameVersions(now, s.vs.published) {
		return
	}
	s.vs.published = now
	if s.publish != nil {
		_ = s.publish(TopicVersions, VersionsEvent{Services: now})
	}
}

func sameVersions(a, b []ServiceVersions) bool {
	strip := func(list []ServiceVersions) string {
		list = slices.Clone(list)
		for i := range list {
			list[i].Versions.CheckedAt = time.Time{}
		}
		data, _ := json.Marshal(list)
		return string(data)
	}
	return a != nil && b != nil && strip(a) == strip(b)
}

// release matches a release's version, such as v0.5.0 or 0.5.0-rc.1.
var release = regexp.MustCompile(`^v?\d+\.\d+\.\d+(?:[-+].*)?$`)

// CoreVersion is a core release's version without its tag's prefix, so
// core/v0.5.0, v0.5.0 and 0.5.0 are the same.
func CoreVersion(v string) string {
	if i := strings.LastIndexByte(v, '/'); i >= 0 {
		v = v[i+1:]
	}
	return strings.TrimPrefix(v, "v")
}

// coreChannel recognizes stamped releases (including dev prereleases)
// and unstamped builds from a local checkout.
func coreChannel(v string) string {
	v = CoreVersion(v)
	switch {
	case strings.HasPrefix(v, "devel"):
		return ChannelDev
	case release.MatchString(v):
		return channelOf(v)
	}
	return ChannelUnknown
}

// coreDiffers compares two core releases; a devel build, or an unknown
// version, can't be compared.
func coreDiffers(running, installed string) *bool {
	running, installed = CoreVersion(running), CoreVersion(installed)
	if !release.MatchString(running) || !release.MatchString(installed) {
		return nil
	}
	return new(running != installed)
}

// channelOf is the channel a version's prerelease names: none is stable,
// 1.0.2-preview.1 is preview, 0.1.14-nightly.20261203.5664 nightly.
func channelOf(v string) string {
	v = strings.TrimPrefix(strings.TrimSpace(v), "v")
	if v == "" || !release.MatchString(v) {
		return ChannelUnknown
	}
	v, _, _ = strings.Cut(v, "+")
	_, pre, ok := strings.Cut(v, "-")
	if !ok {
		return ChannelStable
	}
	word := strings.ToLower(strings.TrimRightFunc(strings.SplitN(pre, ".", 2)[0], func(r rune) bool { return r >= '0' && r <= '9' }))
	if word == "" {
		return ChannelUnknown
	}
	return word
}

// plainDiffers compares two versions as strings, ignoring a leading v.
func plainDiffers(running, installed string) *bool {
	if running == "" || installed == "" {
		return nil
	}
	return new(strings.TrimPrefix(running, "v") != strings.TrimPrefix(installed, "v"))
}

// rexVersion is a Rex version's release and build number. mise installs
// Rex as 1.0.2.3099+<commit>, while its server says 1.0.2-snapshot.3099, or
// 1.0.2-preview.1 or 1.0.2, which give no build number.
type rexVersion struct {
	base       string
	build      int
	hasBuild   bool
	prerelease bool
}

var (
	rexMise   = regexp.MustCompile(`^v?(\d+\.\d+\.\d+)\.(\d+)(?:\+.*)?$`)
	rexServer = regexp.MustCompile(`^v?(\d+\.\d+\.\d+)(?:-([a-z]+)\.(\d+))?(?:\+.*)?$`)
)

func parseRex(v string) (rexVersion, bool) {
	if m := rexMise.FindStringSubmatch(v); m != nil {
		n, _ := strconv.Atoi(m[2])
		return rexVersion{base: m[1], build: n, hasBuild: true}, true
	}
	if m := rexServer.FindStringSubmatch(v); m != nil {
		r := rexVersion{base: m[1], prerelease: m[2] != ""}
		if m[2] == "snapshot" {
			r.build, _ = strconv.Atoi(m[3])
			r.hasBuild = true
		}
		return r, true
	}
	return rexVersion{}, false
}

// rexDiffers compares Rex versions by release, then build number when both
// give one. A stable server, which gives none, is the same as an install of
// its release; a preview, whose number isn't a build's, can't be compared
// with an install of its release.
func rexDiffers(running, installed string) *bool {
	r, ok1 := parseRex(running)
	i, ok2 := parseRex(installed)
	switch {
	case !ok1 || !ok2:
		return nil
	case r.base != i.base:
		return new(true)
	case r.hasBuild && i.hasBuild:
		return new(r.build != i.build)
	case !r.prerelease && !i.prerelease:
		return new(false)
	}
	return nil
}
