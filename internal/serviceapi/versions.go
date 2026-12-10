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
// Reading them runs t3 and asks Rex, so they're cached: read when the
// server starts, then every versionsInterval and after a restart or repair.
// Checking for newer versions reaches the network through mise, so it's
// done every behindInterval, and when an installed version changes.
// Anything that can't be read is left out, and what depends on it is
// unknown, never guessed.

import (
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
	// behindInterval is how often mise is asked for newer versions.
	behindInterval = time.Hour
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
func (v ServiceVersions) Needs() []string {
	var needs []string
	if b := v.Versions.NeedsRestart; b != nil && *b {
		needs = append(needs, "restart")
	}
	if v.Verdict != nil && v.Verdict.Status == t3.ServiceNeedsRepair {
		needs = append(needs, "repair")
	}
	if b := v.Versions.Behind; b != nil && *b {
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
	// mu guards everything below; readMu is held while the running and
	// installed versions are read, so one read runs at a time.
	mu     sync.Mutex
	readMu sync.Mutex
	// read is set once they've been read.
	read bool
	// local are each service's versions, without behind.
	local map[Name]ServiceVersions
	// behind is mise's answer for each tool, nil when unknown.
	behind    map[Name]*mise.Outdated
	behindOK  map[Name]bool
	checkedAt time.Time
	// checkedFor are the installed versions behind was checked for.
	checkedFor map[Name]string
	// published is what the last service.versions event carried.
	published []ServiceVersions
	// kick asks the watcher to read them again.
	kick chan struct{}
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
			if !filepath.IsAbs(home) || !isExecutable(path) {
				return "", fmt.Errorf("no mise at %s", path)
			}
			return path, nil
		}
	}
	if p.AppPath == "" {
		p.AppPath = service.DefaultAppPath
	}
}

func isExecutable(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.Mode().IsRegular() && info.Mode()&0o111 != 0
}

// watch keeps the versions current until ctx is done: read at once, then
// every versionsInterval or when kicked, with behind checked every
// behindInterval.
func (s *svc) watch(ctx context.Context) {
	s.refresh(ctx, true)
	versions := time.NewTicker(versionsInterval)
	defer versions.Stop()
	behind := time.NewTicker(behindInterval)
	defer behind.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-versions.C:
			s.refresh(ctx, false)
		case <-s.vs.kick:
			s.refresh(ctx, false)
		case <-behind.C:
			s.refresh(ctx, true)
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

// refresh reads the versions, checks behind when asked to or when an
// installed version changed, and publishes service.versions if what it
// found differs from what was last published.
func (s *svc) refresh(ctx context.Context, checkBehind bool) {
	installed := s.readLocal(ctx)
	s.vs.mu.Lock()
	changed := !mapsEqual(installed, s.vs.checkedFor)
	s.vs.mu.Unlock()
	if (checkBehind || changed) && s.platform == service.Linux {
		s.checkBehind(ctx, installed)
	}
	s.publishVersions()
}

func mapsEqual(a, b map[Name]string) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if w, ok := b[k]; !ok || w != v {
			return false
		}
	}
	return true
}

// ensureVersions reads the versions once, if nothing has yet, for a
// service.list that comes before the watcher's first read finished.
func (s *svc) ensureVersions(ctx context.Context) {
	s.vs.mu.Lock()
	read := s.vs.read
	s.vs.mu.Unlock()
	if !read {
		s.readLocal(ctx)
	}
}

// readLocal reads every service's running and installed versions, and
// t3's verdict, returning the installed ones.
func (s *svc) readLocal(ctx context.Context) map[Name]string {
	s.vs.readMu.Lock()
	defer s.vs.readMu.Unlock()
	local := map[Name]ServiceVersions{}
	installed := map[Name]string{}
	for _, m := range s.services {
		sv := s.readOne(ctx, m.name)
		local[m.name] = sv
		installed[m.name] = sv.Versions.Installed
	}
	s.vs.mu.Lock()
	s.vs.local, s.vs.read = local, true
	s.vs.mu.Unlock()
	return installed
}

// readOne reads one service's versions.
func (s *svc) readOne(ctx context.Context, name Name) ServiceVersions {
	sv := ServiceVersions{Name: name}
	v := &sv.Versions
	switch name {
	case Atelier:
		v.Running = s.probes.Build()
		v.Installed = s.atelierInstalled(ctx)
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
		v.Channel = channelOf(cmpOr(v.Running, v.Installed))
		v.NeedsRestart = plainDiffers(v.Running, v.Installed)
	}
	return sv
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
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
func (s *svc) atelierInstalled(ctx context.Context) string {
	if s.platform == service.Linux {
		return linkedVersion(s.unitBinary(s.atelierUnit))
	}
	core := filepath.Join(s.probes.AppPath, "Contents", "Helpers", "atelier")
	if !isExecutable(core) {
		return ""
	}
	ctx, cancel := context.WithTimeout(ctx, probeVersionTimeout)
	defer cancel()
	out, err := exec.CommandContext(ctx, core, "version", "--json").Output()
	if err != nil {
		return ""
	}
	var v struct {
		AtelierVersion string `json:"atelier_version"`
	}
	if json.Unmarshal(out, &v) != nil {
		return ""
	}
	return v.AtelierVersion
}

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

// linkedVersion is the version of the mise install bin runs through mise's
// latest link, .../installs/<tool>/latest/..., read from where the link
// points, or "" when bin doesn't run through one.
func linkedVersion(bin string) string {
	if !filepath.IsAbs(bin) {
		return ""
	}
	parts := strings.Split(filepath.Clean(bin), string(filepath.Separator))
	for i := 2; i < len(parts); i++ {
		if parts[i] != "latest" || parts[i-2] != "installs" {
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

// checkBehind asks mise, for each service it installs, whether a newer
// version is out, as mise outdated does. A tool that isn't installed, or
// that mise can't answer for, is unknown.
func (s *svc) checkBehind(ctx context.Context, installed map[Name]string) {
	behind := map[Name]*mise.Outdated{}
	ok := map[Name]bool{}
	path, err := s.probes.Mise()
	if err == nil {
		for _, name := range []Name{Atelier, Rex} {
			if installed[name] == "" {
				continue
			}
			t, found, err := s.outdated(ctx, path, miseTools[name])
			if err != nil {
				continue
			}
			ok[name] = true
			if found {
				behind[name] = &t
			}
		}
	}
	s.vs.mu.Lock()
	s.vs.behind, s.vs.behindOK, s.vs.checkedAt, s.vs.checkedFor = behind, ok, time.Now().UTC(), installed
	s.vs.mu.Unlock()
}

// outdated runs mise outdated for tool, reporting whether it's outdated.
// mise's versions host can lag a release, so mise asks each tool's own
// source (MISE_USE_VERSIONS_HOST=0).
func (s *svc) outdated(ctx context.Context, path, tool string) (mise.Outdated, bool, error) {
	ctx, cancel := context.WithTimeout(ctx, behindTimeout)
	defer cancel()
	cmd := exec.CommandContext(ctx, path, mise.OutdatedArgs(s.home, false, []string{tool})...)
	cmd.Dir = s.home
	cmd.Env = append(os.Environ(), "MISE_USE_VERSIONS_HOST=0")
	cmd.WaitDelay = time.Second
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

// current are the services' versions as last read, in table order, or nil
// before they've been read.
func (s *svc) current() []ServiceVersions {
	s.vs.mu.Lock()
	defer s.vs.mu.Unlock()
	if !s.vs.read {
		return nil
	}
	out := make([]ServiceVersions, 0, len(s.services))
	for _, m := range s.services {
		sv, ok := s.vs.local[m.name]
		if !ok {
			sv = ServiceVersions{Name: m.name, Versions: Versions{Channel: ChannelUnknown}}
		}
		if sv.Verdict != nil {
			verdict := *sv.Verdict
			sv.Verdict = &verdict
		}
		if s.vs.behindOK[m.name] {
			t := s.vs.behind[m.name]
			sv.Versions.Behind = new(t != nil)
			if t != nil {
				sv.Versions.Latest = t.Latest
			}
			sv.Versions.CheckedAt = s.vs.checkedAt
		}
		out = append(out, sv)
	}
	return out
}

// versionsOf is name's versions as last read.
func (s *svc) versionsOf(name Name) (Versions, *Verdict) {
	for _, sv := range s.current() {
		if sv.Name == name {
			return sv.Versions, sv.Verdict
		}
	}
	return Versions{Channel: ChannelUnknown}, nil
}

// publishVersions publishes service.versions when the versions differ from
// those last published, when behind was checked aside.
func (s *svc) publishVersions() {
	now := s.current()
	s.vs.mu.Lock()
	same := sameVersions(now, s.vs.published)
	if !same {
		s.vs.published = now
	}
	s.vs.mu.Unlock()
	if !same && s.publish != nil {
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

// coreVersion is a core release's version without its tag's prefix, so
// core/v0.5.0, v0.5.0 and 0.5.0 are the same.
func coreVersion(v string) string {
	if i := strings.LastIndexByte(v, '/'); i >= 0 {
		v = v[i+1:]
	}
	return strings.TrimPrefix(v, "v")
}

// coreChannel is the core's channel from its version: a stamped release,
// v0.5.0, is stable; a build the release workflow didn't stamp, devel-…,
// as Atelier.app's dev build bundles, is dev.
func coreChannel(v string) string {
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
	if !release.MatchString(running) || !release.MatchString(coreVersion(installed)) {
		return nil
	}
	return new(coreVersion(running) != coreVersion(installed))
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
