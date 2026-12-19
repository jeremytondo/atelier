// Package doctor checks how this machine's parts of Atelier fit together:
// which atelier is on PATH, Atelier's own service and its tailnet listener,
// and Rex and T3 Code, which are released on their own schedules.
//
// Rex and T3 Code are reported, never required: the Atelier server runs
// without them, and only reads them when they answer. A workstation is
// expected to run both, so there a missing or stopped one is a problem; on a
// desktop Mac, Rex.app's is only noted, and T3 Code isn't checked. A Rex
// that answers in a way Atelier doesn't understand is a problem everywhere,
// since `rex.*` then fails.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/gh"
	"github.com/jeremytondo/atelier/internal/integrations/github"
	"github.com/jeremytondo/atelier/internal/integrations/rex"
	"github.com/jeremytondo/atelier/internal/integrations/t3"
	"github.com/jeremytondo/atelier/internal/macapp"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/service"
	"github.com/jeremytondo/atelier/internal/setup"
)

// Check is one thing doctor looked at.
type Check struct {
	Name string `json:"name"`
	// OK is false when something needs fixing.
	OK     bool   `json:"ok"`
	Detail string `json:"detail"`
}

// Config describes the machine. Each function stands in for a program
// doctor asks, so tests replace them.
type Config struct {
	// Role is the setup role (see setup.Roles): desktop, workstation, or ""
	// when setup hasn't chosen one.
	Role string
	// User is the machine's owner, who should be Tailscale's operator.
	User string
	Home string
	// Path is $PATH, searched for copies of atelier.
	Path string
	// Service is this machine's Atelier service, with its socket paths, or
	// nil, with ServiceErr saying why.
	Service    *service.Manager
	ServiceErr error
	// Mac asks the native helper, independently of the server, on macOS.
	Mac func(context.Context) (macapp.Report, error)
	// GitHubScopes checks the saved github.com login on every machine.
	GitHubScopes func(context.Context) ([]string, bool, error)
	// Rex asks the Rex server for its version.
	Rex func(context.Context) (rex.Version, error)
	// T3 asks T3 Code's server to describe itself.
	T3 func(context.Context) (t3.Environment, error)
	// T3Service asks t3 service status how T3's own service stands; nil
	// skips it.
	T3Service func(context.Context) (t3.ServiceStatus, error)
	// Tailnet reports whether the machine is on the tailnet.
	Tailnet func(context.Context) (bool, error)
	// Operator returns Tailscale's operator. It's asked only on Linux.
	Operator func(context.Context) (string, error)
	// CoreInstalled reports whether mise has the core, setup.CoreTool,
	// installed. It's asked only on a desktop.
	CoreInstalled func(context.Context) (bool, error)
}

// checkTimeout bounds each question a check asks, so a server that hangs
// is reported rather than waited on.
const checkTimeout = 5 * time.Second

// Run checks the machine. The checks never change anything.
func Run(ctx context.Context, cfg Config) []Check {
	tn := tailnet(ctx, cfg)
	checks := []Check{copies(ctx, cfg)}
	svc, running := atelierService(ctx, cfg, tn)
	checks = append(checks, svc)
	if cfg.Mac != nil {
		report, err := cfg.Mac(ctx)
		checks = append(checks, macChecks(report, err, running)...)
	}
	if cfg.Role == setup.Workstation && cfg.Service != nil {
		checks = append(checks, operator(ctx, cfg, tn), rexWorkstation(ctx, cfg, tn))
	} else {
		checks = append(checks, rexCheck(ctx, cfg))
	}
	if cfg.Role != setup.Desktop {
		checks = append(checks, t3Check(ctx, cfg))
	}
	return append(checks, packageAccess(ctx, cfg))
}

// packageAccess checks only the OAuth grant. Access to a particular private
// package also depends on its permissions.
func packageAccess(ctx context.Context, cfg Config) Check {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	c := Check{Name: "GitHub packages"}
	scopes, ok, err := cfg.GitHubScopes(ctx)
	var pathErr *os.PathError
	switch {
	case errors.Is(err, exec.ErrNotFound):
		c.Detail = "gh isn't on PATH. Check ~/.local/share/mise/shims in PATH or run `atelier setup` to install gh."
	case errors.As(err, &pathErr):
		c.Detail = "Couldn't run gh. Check the local gh installation and mise shim, then retry `atelier doctor`."
	case errors.Is(err, gh.ErrLogin):
		c.Detail = "No valid saved github.com login. "
		if cfg.Mac != nil || cfg.Role == setup.Desktop {
			c.Detail += "Unlock your login keychain and retry. "
		}
		c.Detail += "Run `atelier setup` if you need to sign in."
	case err != nil:
		c.Detail = "Couldn't verify read:packages. Check connectivity and the saved github.com login, then retry `atelier doctor`."
	case !ok || len(scopes) == 0:
		c.Detail = "GitHub didn't report OAuth scopes. Check the saved login's package read permission manually."
	case slices.Contains(github.Missing(scopes), "read:packages"):
		c.Detail = "Saved github.com login lacks read:packages. Run " + gh.RefreshCommand("read:packages") + "."
	default:
		c.OK = true
		c.Detail = "saved github.com login covers read:packages"
	}
	return c
}

// tailnetState is whether the machine is on the tailnet, or why Tailscale
// couldn't say.
type tailnetState struct {
	joined bool
	err    error
}

func tailnet(ctx context.Context, cfg Config) tailnetState {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	joined, err := cfg.Tailnet(ctx)
	return tailnetState{joined, err}
}

// listening describes the server's tailnet listener as the server reports
// it. Off the tailnet, it doesn't apply.
func (tn tailnetState) listening(s service.TailnetStatus) (string, bool) {
	switch {
	case tn.err != nil:
		return "Tailscale didn't answer (" + tn.err.Error() + "), so the tailnet listener can't be checked", false
	case !tn.joined:
		return "off the tailnet, so its tailnet listener doesn't apply", true
	}
	s.OnTailnet = true // as cfg.Tailnet says, which the checks share
	return "tailnet " + s.Describe(), s.Listening
}

// serveTakes reports a Tailscale Serve rule left on the server's port (see
// service.RemoveOldServe), which intercepts connections before the server's
// listener sees them. Off the tailnet it doesn't apply, and an unreadable
// Serve config is left to the listener's own check.
func (tn tailnetState) serveTakes(status service.ServeStatus) (string, bool) {
	if tn.err != nil || !tn.joined || !status.Served {
		return "", false
	}
	return fmt.Sprintf("Tailscale Serve still takes :%s (%s), so peers reach Serve, not the server; `atelier setup` turns it off", status.HTTPSPort, status.Use), true
}

// serve describes Tailscale Serve's port as status found it, which should
// point at what. Off the tailnet, it doesn't apply.
func (tn tailnetState) serve(status service.ServeStatus, what string) (string, bool) {
	port := status.HTTPSPort
	switch {
	case tn.err != nil:
		return "Tailscale didn't answer (" + tn.err.Error() + "), so :" + port + " can't be checked", false
	case !tn.joined:
		return "off the tailnet, so :" + port + " doesn't apply", true
	case status.Configured:
		return "Tailscale Serve :" + port, true
	case status.Error != "":
		return "can't read Tailscale Serve: " + status.Error, false
	case status.Target != "":
		return fmt.Sprintf("Tailscale Serve's :%s points at %s, not %s", port, status.Target, what), false
	}
	return "Tailscale Serve doesn't serve :" + port + "; `atelier setup` sets it up", false
}

// The kinds of atelier on PATH.
const (
	appCopy  = "Atelier.app's"
	miseCopy = "mise's"
)

// copies checks the atelier on PATH. The first one wins, so on a desktop it
// must be Atelier.app's, and on a workstation mise's, through a shim or its
// installs. Any other copy, mise's shims included, is reported, and a
// desktop's mise copy, which setup removes once the app's is first, is a
// leftover even when it isn't on PATH.
func copies(ctx context.Context, cfg Config) Check {
	c := Check{Name: "atelier on PATH"}
	type found struct{ path, kind string }
	var all []found
	app := ""
	if cfg.Service != nil && cfg.Service.AppPath != "" {
		app, _ = filepath.EvalSymlinks(cfg.Service.AppPath)
	}
	miseDir := filepath.Join(cfg.Home, ".local", "share", "mise")
	mise := miseDir + string(filepath.Separator)
	// A resolved path is compared with mise's resolved folder too, so a
	// home reached through a link, such as macOS's /var for /private/var,
	// still counts a link to mise's copy as mise's.
	miseResolved := mise
	if dir, err := filepath.EvalSymlinks(miseDir); err == nil {
		miseResolved = dir + string(filepath.Separator)
	}
	for _, dir := range filepath.SplitList(cfg.Path) {
		if dir == "" {
			continue
		}
		path := filepath.Join(dir, "atelier")
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
			continue
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			resolved = path
		}
		kind := resolved
		switch {
		case app != "" && strings.HasPrefix(resolved, app+string(filepath.Separator)):
			kind = appCopy
		case strings.HasPrefix(path, mise), strings.HasPrefix(resolved, miseResolved):
			kind = miseCopy
		}
		if !slices.ContainsFunc(all, func(f found) bool { return f.kind == kind }) {
			all = append(all, found{path, kind})
		}
	}
	if len(all) == 0 {
		c.Detail = "no atelier on PATH"
		return c
	}
	first := all[0]
	want := map[string]string{setup.Desktop: appCopy, setup.Workstation: miseCopy}[cfg.Role]
	var others []string
	for _, f := range all[1:] {
		others = append(others, f.path)
	}
	switch {
	case want != "" && first.kind != want:
		c.Detail = fmt.Sprintf("%s comes first, not %s atelier", first.path, want)
		if len(others) > 0 {
			c.Detail += "; also " + strings.Join(others, ", ")
		}
		return c
	case cfg.Role == setup.Desktop:
		ctx, cancel := context.WithTimeout(ctx, checkTimeout)
		defer cancel()
		installed, err := cfg.CoreInstalled(ctx)
		switch {
		case err != nil:
			c.Detail = fmt.Sprintf("%s; can't ask mise about its copy: %v", first.path, err)
			return c
		case installed:
			c.Detail = fmt.Sprintf("%s, and a leftover mise copy; remove it with `mise uninstall --all %s`", first.path, setup.CoreTool)
			return c
		}
	}
	if len(others) > 0 {
		c.Detail = fmt.Sprintf("%s, which wins, and %s; keep one", first.path, strings.Join(others, ", "))
		return c
	}
	c.OK, c.Detail = true, first.path
	return c
}

// atelierService checks that the server's service runs, that server.sock
// answers, and that the server listens on the tailnet when the machine is
// on it, with no Tailscale Serve rule in its way.
func atelierService(ctx context.Context, cfg Config, tn tailnetState) (Check, *server.Status) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	c := Check{Name: "atelier service"}
	if cfg.Service == nil {
		c.Detail = cfg.ServiceErr.Error()
		return c, nil
	}
	s, running, err := cfg.Service.Inspect(ctx, tn.joined)
	if err != nil {
		c.Detail = err.Error()
		return c, nil
	}
	var parts []string
	switch {
	case !s.Installed:
		parts = append(parts, "not installed; `atelier setup` installs it")
	case s.AppRunsServer:
		parts = append(parts, "run by Atelier.app, "+s.State)
	default:
		parts = append(parts, s.Unit+" "+s.State)
	}
	if !s.ServerSocket.Answering {
		parts = append(parts, filepath.Base(s.ServerSocket.Path)+" doesn't answer")
	}
	listening, listeningOK := tn.listening(s.Tailnet)
	parts = append(parts, listening)
	served, taken := tn.serveTakes(cfg.Service.ServeStatus(ctx, service.ServePort, ""))
	if taken {
		parts = append(parts, served)
	}
	c.OK = s.Installed && service.UnitState{State: s.State}.Running() && s.ServerSocket.Answering && listeningOK && !taken
	c.Detail = strings.Join(parts, "; ")
	return c, running
}

// operator checks that the owner is Tailscale's operator, so they change
// Serve, as `t3 pair --tailscale` does, without sudo.
func operator(ctx context.Context, cfg Config, tn tailnetState) Check {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	c := Check{Name: "tailscale operator"}
	switch {
	case tn.err != nil:
		c.Detail = "Tailscale didn't answer: " + tn.err.Error()
		return c
	case !tn.joined:
		c.OK, c.Detail = true, "off the tailnet, so it doesn't apply"
		return c
	}
	op, err := cfg.Operator(ctx)
	switch {
	case err != nil:
		c.Detail = "can't read Tailscale's settings: " + err.Error()
	case op == cfg.User:
		c.OK, c.Detail = true, op
	case op == "":
		c.Detail = "none; `atelier setup` makes " + cfg.User + " the operator"
	default:
		c.Detail = op + ", not " + cfg.User + "; `atelier setup` makes " + cfg.User + " the operator"
	}
	return c
}

// rexVersion asks the Rex server for its version, and describes what it
// found: ok is false only when Rex answers in a way Atelier doesn't read,
// and running when a Rex server answered.
func rexVersion(ctx context.Context, cfg Config) (detail string, ok, running bool) {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	v, err := cfg.Rex(ctx)
	switch {
	case err == nil:
		return fmt.Sprintf("Rex %s, API revision %d", v.RexVersion, v.APIRevision), true, true
	case errors.Is(err, rex.ErrNotInstalled):
		return "not installed", true, false
	case errors.Is(err, rex.ErrNotRunning):
		return "installed, but no Rex server is running", true, false
	}
	return "doesn't answer as Atelier expects, so rex.* fails: " + err.Error(), false, false
}

// rexCheck notes the Rex server on a desktop, where Rex.app runs it.
func rexCheck(ctx context.Context, cfg Config) Check {
	detail, ok, _ := rexVersion(ctx, cfg)
	return Check{Name: "rex", OK: ok, Detail: detail}
}

// rexWorkstation checks a workstation's Rex: that it answers, that its
// service runs, and Serve's :7297, which setup keeps in step with it.
func rexWorkstation(ctx context.Context, cfg Config, tn tailnetState) Check {
	c := Check{Name: "rex"}
	version, ok, running := rexVersion(ctx, cfg)
	parts := []string{version}
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	m := cfg.Service
	state, err := m.RexController().State(ctx)
	if err != nil {
		parts = append(parts, err.Error())
	} else {
		parts = append(parts, service.RexUnitName+" "+state.State)
	}
	serve, serveOK := tn.serve(m.ServeStatus(ctx, service.RexServePort, m.RexServeSocket()), m.RexServeSocket())
	parts = append(parts, serve)
	c.OK = ok && running && err == nil && state.Running() && serveOK
	c.Detail = strings.Join(parts, "; ")
	return c
}

// t3Check asks T3 Code's server to describe itself, and T3 how its service
// stands. T3 updates itself, so this only reports what runs, and notes a
// service that launches another build than T3 runs now, which needs
// repair. That note never fails the check: it's expected after each of
// T3's own updates, until the service is repaired.
func t3Check(ctx context.Context, cfg Config) Check {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	c := Check{Name: "t3"}
	expected := cfg.Role == setup.Workstation
	env, err := cfg.T3(ctx)
	switch {
	case err == nil:
		c.OK, c.Detail = true, "T3 Code "+env.ServerVersion
	case errors.Is(err, t3.ErrNotInstalled):
		c.OK, c.Detail = !expected, "not installed"
	case errors.Is(err, t3.ErrNotRunning):
		c.OK, c.Detail = !expected, "installed, but no T3 Code server is running"
	default:
		c.Detail = "doesn't answer as Atelier expects, so t3.* fails: " + err.Error()
	}
	if cfg.T3Service == nil || errors.Is(err, t3.ErrNotInstalled) {
		return c
	}
	if st, err := cfg.T3Service(ctx); err == nil && st.Verdict == t3.ServiceNeedsRepair {
		c.Detail += "; its service needs an update or repair, as t3 service status says: `atelier --host @self service repair t3` repairs it, restarting T3's server"
	}
	return c
}

// Problems reports whether any check needs fixing.
func Problems(checks []Check) bool {
	return slices.ContainsFunc(checks, func(c Check) bool { return !c.OK })
}

// Lines formats checks one to a line, ok or !! first.
func Lines(checks []Check) []string {
	width := 0
	for _, c := range checks {
		width = max(width, len(c.Name))
	}
	lines := make([]string, len(checks))
	for i, c := range checks {
		mark := "ok"
		if !c.OK {
			mark = "!!"
		}
		lines[i] = fmt.Sprintf("%s  %-*s  %s", mark, width, c.Name, c.Detail)
	}
	return lines
}
