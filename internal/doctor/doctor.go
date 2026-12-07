// Package doctor checks how this machine's parts of Atelier fit together:
// which atelier is on PATH, Atelier's own service and its Tailscale Serve
// mapping, and Rex and T3 Code, which are released on their own schedules.
//
// Rex and T3 Code are reported, never required: the Atelier server runs
// without them, and only reads them when they answer. A workstation is
// expected to run both, so there a missing or stopped one is a problem; on a
// desktop Mac it's only noted. A Rex or T3 Code that answers in a way
// Atelier doesn't understand is a problem everywhere, since `rex.*` or
// `t3.*` then fail.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/rex"
	"github.com/jeremytondo/atelier/internal/integrations/t3"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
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
	// Role is the machine's role: desktop, workstation, or "" when setup
	// hasn't chosen one.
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
	// Rex asks the Rex server for its version.
	Rex func(context.Context) (rex.Version, error)
	// T3 asks T3 Code's server to describe itself.
	T3 func(context.Context) (t3.Environment, error)
	// Operator returns Tailscale's operator. It's asked only on Linux.
	Operator func(context.Context) (string, error)
}

// checkTimeout bounds each question a check asks, so a server that hangs
// is reported rather than waited on.
const checkTimeout = 5 * time.Second

// Run checks the machine. The checks never change anything.
func Run(ctx context.Context, cfg Config) []Check {
	checks := []Check{copies(cfg), atelierService(ctx, cfg)}
	linuxWorkstation := cfg.Service != nil && cfg.Service.Platform == service.Linux && cfg.Role == setup.Workstation
	if linuxWorkstation {
		checks = append(checks, operator(ctx, cfg))
	}
	checks = append(checks, rexCheck(ctx, cfg))
	if linuxWorkstation {
		checks = append(checks, rexService(ctx, cfg))
	}
	return append(checks, t3Check(ctx, cfg))
}

// coreInstalls is where mise installs the core from github:jeremytondo/atelier.
func coreInstalls(home string) string {
	return filepath.Join(home, ".local", "share", "mise", "installs", "github-jeremytondo-atelier")
}

// copies finds every atelier on PATH. mise's shims dispatch to the tool's
// own installation, so they aren't copies of their own, though a shim is
// how a shell without mise activated, such as setup's, finds it. On a
// desktop Mac,
// Atelier.app's atelier is the only one, so a mise installation beside it,
// such as setup's bootstrap copy, is a leftover even when it isn't on PATH.
func copies(cfg Config) Check {
	c := Check{Name: "atelier on PATH"}
	var found []string
	var shim string
	seen := map[string]bool{}
	for _, dir := range filepath.SplitList(cfg.Path) {
		if dir == "" {
			continue
		}
		path := filepath.Join(dir, "atelier")
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Mode()&0o111 == 0 {
			continue
		}
		if strings.HasSuffix(filepath.Clean(dir), filepath.Join("mise", "shims")) {
			if shim == "" {
				shim = path
			}
			continue
		}
		resolved, err := filepath.EvalSymlinks(path)
		if err != nil {
			resolved = path
		}
		if !seen[resolved] {
			seen[resolved] = true
			found = append(found, path)
		}
	}
	var leftover string
	if cfg.Role == setup.Desktop && cfg.Service != nil && cfg.Service.AppRunsServer() {
		if _, err := os.Stat(coreInstalls(cfg.Home)); err == nil {
			leftover = coreInstalls(cfg.Home)
		}
	}
	switch {
	case len(found) == 0 && shim != "" && leftover == "":
		c.OK, c.Detail = true, shim+", mise's shim"
	case len(found) == 0:
		c.Detail = "no atelier on PATH"
	case len(found) > 1:
		c.Detail = fmt.Sprintf("%d different copies, and the first one wins: %s; keep one", len(found), strings.Join(found, ", "))
		if cfg.Role == setup.Desktop {
			c.Detail += ", Atelier.app's (remove mise's with `mise uninstall --all github:jeremytondo/atelier`)"
		}
	case leftover != "":
		c.Detail = fmt.Sprintf("%s, and a leftover mise copy in %s; remove it with `mise uninstall --all github:jeremytondo/atelier`", found[0], leftover)
	default:
		c.OK, c.Detail = true, found[0]
	}
	return c
}

// atelierService checks the server's service and its Serve mapping on
// :8443.
func atelierService(ctx context.Context, cfg Config) Check {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	c := Check{Name: "atelier service"}
	if cfg.Service == nil {
		c.Detail = cfg.ServiceErr.Error()
		return c
	}
	s, err := cfg.Service.Status(ctx)
	if err != nil {
		c.Detail = err.Error()
		return c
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
		parts = append(parts, "server.sock doesn't answer")
	}
	serveOK := true
	switch ts := s.TailscaleServe; {
	case ts.Configured:
		parts = append(parts, "Tailscale Serve :"+ts.HTTPSPort)
	case ts.Error != "":
		// Off the tailnet, as a VM may be, there's nothing to serve.
		parts = append(parts, "Tailscale isn't reachable, so :"+ts.HTTPSPort+" isn't served")
	case ts.Target != "":
		serveOK = false
		parts = append(parts, fmt.Sprintf("Tailscale Serve's :%s points at %s, not serve.sock", ts.HTTPSPort, ts.Target))
	default:
		serveOK = false
		parts = append(parts, "Tailscale Serve doesn't serve :"+ts.HTTPSPort)
	}
	c.OK = s.Installed && s.ServerSocket.Answering && serveOK
	c.Detail = strings.Join(parts, "; ")
	return c
}

// operator checks that the owner is Tailscale's operator, so they change
// Serve, as `t3 pair --tailscale` does, without sudo.
func operator(ctx context.Context, cfg Config) Check {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	c := Check{Name: "tailscale operator"}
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

// rexCheck asks the Rex server for its version.
func rexCheck(ctx context.Context, cfg Config) Check {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	c := Check{Name: "rex"}
	expected := cfg.Role == setup.Workstation && cfg.Service != nil && cfg.Service.Platform == service.Linux
	v, err := cfg.Rex(ctx)
	switch {
	case err == nil:
		c.OK, c.Detail = true, fmt.Sprintf("Rex %s, API revision %d", v.RexVersion, v.APIRevision)
	case errors.Is(err, rex.ErrNotInstalled):
		c.OK, c.Detail = !expected, "not installed"
	case errors.Is(err, rex.ErrNotRunning):
		c.OK, c.Detail = !expected, "installed, but no Rex server is running"
	default:
		c.Detail = "doesn't answer as Atelier expects, so rex.* fails: " + err.Error()
	}
	return c
}

// rexService checks rex.service and Serve's :7297, which setup keeps in
// step on a Linux workstation.
func rexService(ctx context.Context, cfg Config) Check {
	ctx, cancel := context.WithTimeout(ctx, checkTimeout)
	defer cancel()
	c := Check{Name: "rex service"}
	m := cfg.Service
	state, err := service.Systemd{Unit: service.RexUnitName, Runner: m.Runner}.State(ctx)
	if err != nil {
		c.Detail = err.Error()
		return c
	}
	parts := []string{service.RexUnitName + " " + state.State}
	active := state.State == "active"
	target := tailscale.UnixTarget(m.RexServeSocket())
	serveOK := true
	switch proxy, ok, err := m.ServeProxy(ctx, service.RexServePort); {
	case err != nil:
		parts = append(parts, "Tailscale isn't reachable, so :"+service.RexServePort+" isn't served")
	case ok && proxy == target:
		parts = append(parts, "Tailscale Serve :"+service.RexServePort)
	case ok:
		serveOK = false
		parts = append(parts, fmt.Sprintf("Tailscale Serve's :%s points at %s, not %s", service.RexServePort, proxy, target))
	default:
		serveOK = false
		parts = append(parts, "Tailscale Serve doesn't serve :"+service.RexServePort+"; `atelier setup` sets it up")
	}
	c.OK = active && serveOK
	c.Detail = strings.Join(parts, "; ")
	return c
}

// t3Check asks T3 Code's server to describe itself. T3 updates itself, so
// this only reports what runs.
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
