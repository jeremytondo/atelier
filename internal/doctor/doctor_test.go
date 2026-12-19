package doctor

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/go-cmp/cmp"

	"github.com/jeremytondo/atelier/internal/integrations/gh"
	"github.com/jeremytondo/atelier/internal/integrations/rex"
	"github.com/jeremytondo/atelier/internal/integrations/t3"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/service"
	"github.com/jeremytondo/atelier/internal/setup"
)

// fakeRunner answers systemctl, launchctl and tailscale from replies, keyed
// by the command line joined with spaces; anything else prints nothing.
type fakeRunner struct {
	replies map[string]string
	fails   map[string]error
}

func (f fakeRunner) Output(_ context.Context, name string, args ...string) (string, error) {
	key := strings.Join(append([]string{name}, args...), " ")
	return f.replies[key], f.fails[key]
}

func (f fakeRunner) Run(context.Context, io.Writer, io.Writer, string, ...string) error {
	return nil
}

type fixture struct {
	home   string
	runner fakeRunner
	cfg    Config
}

const (
	showAtelier = "systemctl --user show --timestamp=utc atelier.service --property=LoadState,ActiveState,SubState,UnitFileState,MainPID,ActiveEnterTimestamp"
	showRex     = "systemctl --user show --timestamp=utc rex.service --property=LoadState,ActiveState,SubState,UnitFileState,MainPID,ActiveEnterTimestamp"
)

// listening is a server whose tailnet listener is bound at addrs, or
// isn't, saying why in problem.
func listening(problem string, addrs ...string) func(context.Context, string) (server.Status, error) {
	return func(_ context.Context, path string) (server.Status, error) {
		return server.Status{Listeners: []server.ListenerInfo{
			{Endpoint: "unix://" + path, Admission: server.PeerCredentials, Primary: true},
			{Endpoint: "tailnet://:8443", Admission: server.TailscaleOwner, Addresses: addrs, Problem: problem},
		}}, nil
	}
}

func packageScopes(context.Context) ([]string, bool, error) {
	return []string{"read:packages"}, true, nil
}

// newFixture is a Linux workstation where everything is as setup leaves it.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	home := t.TempDir()
	f := &fixture{home: home, runner: fakeRunner{replies: map[string]string{}, fails: map[string]error{}}}
	m, err := service.New(service.Config{
		Platform:     service.Linux,
		Home:         home,
		UID:          1000,
		Socket:       filepath.Join(home, "run", "server.sock"),
		Runner:       f.runner,
		ServerStatus: listening("", "100.64.0.1:8443"),
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, m.UnitPath(), "# Installed by `atelier server install`; `atelier server uninstall` removes it.\n")
	f.runner.replies[showAtelier] = "LoadState=loaded\nActiveState=active"
	f.runner.replies[showRex] = "LoadState=loaded\nActiveState=active"
	f.serving(map[string]string{"7297": "/run/user/1000/rex-serve.sock"})

	bin := filepath.Join(home, ".local", "share", "mise", "installs", "github-jeremytondo-atelier", "0.3.0")
	executable(t, filepath.Join(bin, "atelier"))
	f.cfg = Config{
		Role:         setup.Workstation,
		User:         "tester",
		Home:         home,
		Path:         bin + ":" + filepath.Join(home, ".local", "share", "mise", "shims"),
		Service:      m,
		GitHubScopes: packageScopes,
		Rex: func(context.Context) (rex.Version, error) {
			return rex.Version{RexVersion: "0.1.0", APIRevision: 27}, nil
		},
		T3:       func(context.Context) (t3.Environment, error) { return t3.Environment{ServerVersion: "0.9.0"}, nil },
		Tailnet:  func(context.Context) (bool, error) { return true, nil },
		Operator: func(context.Context) (string, error) { return "tester", nil },
		CoreInstalled: func(context.Context) (bool, error) {
			t.Error("doctor asked mise about the core off a desktop")
			return false, nil
		},
	}
	return f
}

func (f *fixture) serving(targets map[string]string) {
	var tcp, web []string
	for port, socket := range targets {
		tcp = append(tcp, `"`+port+`":{"HTTPS":true}`)
		web = append(web, `"host.tailnet.ts.net:`+port+`":{"Handlers":{"/":{"Proxy":"unix:`+socket+`"}}}`)
	}
	f.runner.replies["tailscale serve status --json"] = `{"TCP":{` + strings.Join(tcp, ",") + `},"Web":{` + strings.Join(web, ",") + `}}`
}

func write(t *testing.T, path, content string) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(content), 0o644); err != nil {
		t.Fatal(err)
	}
}

// executable writes a program at path.
func executable(t *testing.T, path string) {
	t.Helper()
	write(t, path, "")
	if err := os.Chmod(path, 0o755); err != nil {
		t.Fatal(err)
	}
}

func byName(checks []Check) map[string]Check {
	m := map[string]Check{}
	for _, c := range checks {
		m[c.Name] = c
	}
	return m
}

func TestRunOnAHealthyWorkstation(t *testing.T) {
	f := newFixture(t)
	checks := Run(context.Background(), f.cfg)
	want := []string{
		"ok  atelier on PATH     " + filepath.Join(f.home, ".local", "share", "mise", "installs", "github-jeremytondo-atelier", "0.3.0", "atelier"),
		"ok  atelier service     atelier.service active; tailnet listening at 100.64.0.1:8443",
		"ok  tailscale operator  tester",
		"ok  rex                 Rex 0.1.0, API revision 27; rex.service active; Tailscale Serve :7297",
		"ok  t3                  T3 Code 0.9.0",
		"ok  GitHub packages     saved github.com login covers read:packages",
	}
	if diff := cmp.Diff(want, Lines(checks)); diff != "" {
		t.Errorf("lines (-want +got):\n%s", diff)
	}
	if Problems(checks) {
		t.Error("Problems() on a healthy workstation")
	}
}

func TestPackageAccessKeychainHint(t *testing.T) {
	mac, _ := desktop(t)
	for _, cfg := range []Config{mac, newFixture(t).cfg} {
		cfg.GitHubScopes = func(context.Context) ([]string, bool, error) { return nil, false, gh.ErrLogin }
		c := packageAccess(t.Context(), cfg)
		if c.OK || !strings.Contains(c.Detail, "atelier setup") || strings.Contains(c.Detail, "keychain") != (cfg.Role == setup.Desktop) {
			t.Errorf("%s: %+v", cfg.Role, c)
		}
	}
}

func TestPackageAccessTimeout(t *testing.T) {
	f := newFixture(t)
	f.cfg.GitHubScopes = func(ctx context.Context) ([]string, bool, error) {
		if deadline, ok := ctx.Deadline(); !ok || time.Until(deadline) > checkTimeout {
			t.Fatal("missing or excessive deadline")
		}
		return nil, false, context.DeadlineExceeded
	}
	c := byName(Run(t.Context(), f.cfg))["GitHub packages"]
	if c.OK || !strings.Contains(c.Detail, "Couldn't verify") || strings.Contains(c.Detail, "refresh") {
		t.Fatalf("timeout reported as %+v", c)
	}
}

// TestRunReportsRexAndT3 reports a Rex or T3 Code that's missing, stopped,
// or answering in a way Atelier doesn't read. A workstation needs both; a
// desktop only notes Rex.app's, and doesn't check T3 Code.
func TestRunReportsRexAndT3(t *testing.T) {
	for _, tt := range []struct {
		name   string
		role   string
		rexErr error
		t3Err  error
		wantOK bool
		rex    string
		t3     string
	}{
		{name: "missing on a workstation", role: setup.Workstation, rexErr: rex.ErrNotInstalled, t3Err: t3.ErrNotInstalled, rex: "not installed; rex.service active; Tailscale Serve :7297", t3: "not installed"},
		{name: "stopped on a workstation", role: setup.Workstation, rexErr: rex.ErrNotRunning, t3Err: t3.ErrNotRunning, rex: "installed, but no Rex server is running; rex.service active; Tailscale Serve :7297", t3: "installed, but no T3 Code server is running"},
		{name: "missing on a desktop", role: setup.Desktop, rexErr: rex.ErrNotInstalled, wantOK: true, rex: "not installed"},
		{
			name: "incompatible on a desktop", role: setup.Desktop,
			rexErr: errors.New("rex api call server.version: unknown method"),
			rex:    "doesn't answer as Atelier expects, so rex.* fails: rex api call server.version: unknown method",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.cfg.Role = tt.role
			f.cfg.CoreInstalled = func(context.Context) (bool, error) { return false, nil }
			f.cfg.Rex = func(context.Context) (rex.Version, error) { return rex.Version{}, tt.rexErr }
			f.cfg.T3 = func(context.Context) (t3.Environment, error) { return t3.Environment{}, tt.t3Err }
			checks := byName(Run(context.Background(), f.cfg))
			if got := checks["rex"]; got.OK != tt.wantOK || got.Detail != tt.rex {
				t.Errorf("rex = %+v, want ok %v, %q", got, tt.wantOK, tt.rex)
			}
			got, ok := checks["t3"]
			switch {
			case tt.t3 == "" && ok:
				t.Errorf("t3 = %+v on a desktop", got)
			case tt.t3 != "" && (got.OK != tt.wantOK || got.Detail != tt.t3):
				t.Errorf("t3 = %+v, want ok %v, %q", got, tt.wantOK, tt.t3)
			}
		})
	}
}

// TestRunFindsT3NeedingRepair notes a T3 service that, as T3 says,
// launches another build than the one running, and says how to repair it,
// without failing the check.
func TestRunFindsT3NeedingRepair(t *testing.T) {
	t.Setenv("ATELIER_SERVER", "peer")
	for verdict, noted := range map[string]bool{t3.ServiceNeedsRepair: true, t3.ServiceInstalled: false, t3.ServiceUnknown: false} {
		f := newFixture(t)
		f.cfg.T3Service = func(context.Context) (t3.ServiceStatus, error) {
			return t3.ServiceStatus{Verdict: verdict}, nil
		}
		got := byName(Run(context.Background(), f.cfg))["t3"]
		if !got.OK || strings.Contains(got.Detail, "atelier --host @self service repair t3") != noted {
			t.Errorf("%s: t3 = %+v", verdict, got)
		}
	}
}

// TestRunFindsCopiesOfAtelier: the first atelier on PATH wins, so on a
// workstation it must be mise's, and any other copy is reported, whether
// a shim comes first or not.
func TestRunFindsCopiesOfAtelier(t *testing.T) {
	f := newFixture(t)
	mise := strings.Split(f.cfg.Path, ":")[0]
	shims := filepath.Join(f.home, ".local", "share", "mise", "shims")
	executable(t, filepath.Join(shims, "atelier"))
	other := filepath.Join(f.home, "bin")
	executable(t, filepath.Join(other, "atelier"))
	// A link to the same atelier is no copy.
	link := filepath.Join(f.home, "link")
	if err := os.MkdirAll(link, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(mise, "atelier"), filepath.Join(link, "atelier")); err != nil {
		t.Fatal(err)
	}

	for _, tt := range []struct {
		path []string
		ok   bool
		want string
	}{
		{[]string{shims, link, mise}, true, filepath.Join(shims, "atelier")},
		{[]string{shims, other}, false, filepath.Join(shims, "atelier") + ", which wins, and " + filepath.Join(other, "atelier") + "; keep one"},
		{[]string{other, shims}, false, filepath.Join(other, "atelier") + " comes first, not mise's atelier; also " + filepath.Join(shims, "atelier")},
	} {
		f.cfg.Path = strings.Join(tt.path, ":")
		got := byName(Run(context.Background(), f.cfg))["atelier on PATH"]
		if got.OK != tt.ok || got.Detail != tt.want {
			t.Errorf("atelier on PATH with %s = %+v, want %q", f.cfg.Path, got, tt.want)
		}
	}
}

// desktop is a desktop Mac whose Atelier.app runs the server, with its
// atelier linked into Homebrew's bin, as brew-cask: links it.
func desktop(t *testing.T) (Config, string) {
	t.Helper()
	home := t.TempDir()
	app := filepath.Join(home, "Atelier.app")
	write(t, filepath.Join(app, service.AppAgentPath), "<plist/>")
	executable(t, filepath.Join(app, "Contents", "Helpers", "atelier"))
	brew := filepath.Join(home, "homebrew", "bin")
	if err := os.MkdirAll(brew, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(app, "Contents", "Helpers", "atelier"), filepath.Join(brew, "atelier")); err != nil {
		t.Fatal(err)
	}
	runner := fakeRunner{replies: map[string]string{
		"launchctl print gui/501/dev.atelier.server": "gui/501/dev.atelier.server = {\n\tstate = running\n\tpid = 42\n}",
	}}
	m, err := service.New(service.Config{
		Platform: service.MacOS, Home: home, UID: 501, AppPath: app,
		Socket: filepath.Join(home, "server.sock"),
		Runner: runner, ServerStatus: listening("", "100.64.0.2:8443", "[fd7a:115c:a1e0::2]:8443"),
	})
	if err != nil {
		t.Fatal(err)
	}
	return Config{
		Role: setup.Desktop, User: "tester", Home: home, Path: brew, Service: m,
		GitHubScopes:  packageScopes,
		Rex:           func(context.Context) (rex.Version, error) { return rex.Version{}, rex.ErrNotRunning },
		Tailnet:       func(context.Context) (bool, error) { return true, nil },
		CoreInstalled: func(context.Context) (bool, error) { return false, nil },
		T3: func(context.Context) (t3.Environment, error) {
			t.Error("doctor asked a desktop about T3 Code")
			return t3.Environment{}, nil
		},
		Operator: func(context.Context) (string, error) {
			t.Error("doctor asked a Mac for Tailscale's operator")
			return "", nil
		},
	}, brew
}

func TestRunOnADesktop(t *testing.T) {
	cfg, brew := desktop(t)
	checks := Run(context.Background(), cfg)
	want := []string{
		"ok  atelier on PATH  " + filepath.Join(brew, "atelier"),
		"ok  atelier service  run by Atelier.app, running; tailnet listening at 100.64.0.2:8443, [fd7a:115c:a1e0::2]:8443",
		"ok  rex              installed, but no Rex server is running",
		"ok  GitHub packages  saved github.com login covers read:packages",
	}
	if diff := cmp.Diff(want, Lines(checks)); diff != "" {
		t.Errorf("lines (-want +got):\n%s", diff)
	}
}

// TestRunOnADesktopFindsMisesCopy advises removing mise's copy only when
// Atelier.app's atelier comes first, so the Mac keeps one.
func TestRunOnADesktopFindsMisesCopy(t *testing.T) {
	cfg, brew := desktop(t)
	cfg.CoreInstalled = func(context.Context) (bool, error) { return true, nil }
	got := byName(Run(context.Background(), cfg))["atelier on PATH"]
	if want := filepath.Join(brew, "atelier") + ", and a leftover mise copy; remove it with `mise uninstall --all github:jeremytondo/atelier`"; got.OK || got.Detail != want {
		t.Errorf("atelier on PATH = %+v, want %q", got, want)
	}

	installs := filepath.Join(cfg.Home, ".local", "share", "mise", "installs", "github-jeremytondo-atelier", "0.2.1")
	executable(t, filepath.Join(installs, "atelier"))
	cfg.Path = installs + ":" + brew
	got = byName(Run(context.Background(), cfg))["atelier on PATH"]
	if got.OK || strings.Contains(got.Detail, "mise uninstall") || !strings.Contains(got.Detail, "comes first, not Atelier.app's atelier") {
		t.Errorf("atelier on PATH with mise's first = %+v", got)
	}
}

// TestRunOffTheTailnet: Tailscale's checks don't apply off the tailnet, as
// on a VM; Tailscale that doesn't answer is a problem, and says why.
func TestRunOffTheTailnet(t *testing.T) {
	f := newFixture(t)
	f.cfg.Tailnet = func(context.Context) (bool, error) { return false, nil }
	f.cfg.Operator = func(context.Context) (string, error) {
		t.Error("doctor asked for the operator off the tailnet")
		return "", nil
	}
	delete(f.runner.replies, "tailscale serve status --json")
	f.cfg.Service.ServerStatus = listening("this machine isn't on the tailnet: tailscale isn't installed")
	checks := byName(Run(context.Background(), f.cfg))
	for name, want := range map[string]string{
		"atelier service":    "atelier.service active; off the tailnet, so its tailnet listener doesn't apply",
		"tailscale operator": "off the tailnet, so it doesn't apply",
		"rex":                "Rex 0.1.0, API revision 27; rex.service active; off the tailnet, so :7297 doesn't apply",
	} {
		if got := checks[name]; !got.OK || got.Detail != want {
			t.Errorf("%s = %+v, want ok, %q", name, got, want)
		}
	}

	f.cfg.Tailnet = func(context.Context) (bool, error) { return false, errors.New("tailscale: command not found") }
	checks = byName(Run(context.Background(), f.cfg))
	for _, name := range []string{"atelier service", "tailscale operator", "rex"} {
		if got := checks[name]; got.OK || !strings.Contains(got.Detail, "tailscale: command not found") {
			t.Errorf("%s = %+v, want Tailscale's error", name, got)
		}
	}
}

func TestRunFindsWhatSetupWouldFix(t *testing.T) {
	f := newFixture(t)
	f.serving(map[string]string{"7297": "/elsewhere.sock"})
	f.cfg.Operator = func(context.Context) (string, error) { return "", nil }
	checks := byName(Run(context.Background(), f.cfg))
	for name, want := range map[string]string{
		"tailscale operator": "none; `atelier setup` makes tester the operator",
		"rex":                "Rex 0.1.0, API revision 27; rex.service active; Tailscale Serve's :7297 points at unix:/elsewhere.sock, not /run/user/1000/rex-serve.sock",
	} {
		if got := checks[name]; got.OK || got.Detail != want {
			t.Errorf("%s = %+v, want a problem: %q", name, got, want)
		}
	}
}

// TestRunNeedsTheServerRunning: an installed service that's stopped, whose
// server.sock doesn't answer, or that doesn't listen on the tailnet while
// the machine is on it, is a problem.
func TestRunNeedsTheServerRunning(t *testing.T) {
	for _, tt := range []struct {
		name   string
		state  string
		status func(context.Context, string) (server.Status, error)
		want   string
	}{
		{
			name: "stopped", state: "failed",
			status: listening("", "100.64.0.1:8443"),
			want:   "atelier.service failed; tailnet listening at 100.64.0.1:8443",
		},
		{
			name: "silent", state: "active",
			status: func(context.Context, string) (server.Status, error) {
				return server.Status{}, errors.New("connection refused")
			},
			want: "atelier.service active; server.sock doesn't answer; tailnet not listening: the server doesn't answer on server.sock, so it can't say",
		},
		{
			name: "not on the tailnet", state: "active",
			status: listening("listen tcp [fd7a:115c:a1e0::1]:8443: bind: address already in use", "100.64.0.1:8443"),
			want:   "atelier.service active; tailnet listening at 100.64.0.1:8443 only: listen tcp [fd7a:115c:a1e0::1]:8443: bind: address already in use",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.runner.replies[showAtelier] = "LoadState=loaded\nActiveState=" + tt.state
			f.cfg.Service.ServerStatus = tt.status
			if got := byName(Run(context.Background(), f.cfg))["atelier service"]; got.OK || got.Detail != tt.want {
				t.Errorf("atelier service = %+v, want a problem: %q", got, tt.want)
			}
		})
	}
}

// TestRunFindsOldServe: a Tailscale Serve rule an older Atelier left on
// :8443 takes peers' connections before the listener sees them, so it's a
// problem setup fixes, even while the server listens.
func TestRunFindsOldServe(t *testing.T) {
	f := newFixture(t)
	f.serving(map[string]string{"7297": "/run/user/1000/rex-serve.sock", "8443": "/run/user/1000/atelier/serve.sock"})
	got := byName(Run(context.Background(), f.cfg))["atelier service"]
	want := "atelier.service active; tailnet listening at 100.64.0.1:8443; Tailscale Serve still takes :8443 (/ -> unix:/run/user/1000/atelier/serve.sock), so peers reach Serve, not the server; `atelier setup` turns it off"
	if got.OK || got.Detail != want {
		t.Errorf("atelier service = %+v, want a problem: %q", got, want)
	}
}

// TestRunToleratesAnUnreadableTailnet: a server still bound while it can't
// read its tailnet addresses is fine, and says why it can't.
func TestRunToleratesAnUnreadableTailnet(t *testing.T) {
	f := newFixture(t)
	f.cfg.Service.ServerStatus = func(_ context.Context, path string) (server.Status, error) {
		return server.Status{Listeners: []server.ListenerInfo{
			{Endpoint: "unix://" + path, Admission: server.PeerCredentials, Primary: true},
			{Endpoint: "tailnet://:8443", Admission: server.TailscaleOwner, Addresses: []string{"100.64.0.1:8443"}, Warning: "can't read this machine's tailnet addresses: timeout"},
		}}, nil
	}
	got := byName(Run(context.Background(), f.cfg))["atelier service"]
	want := "atelier.service active; tailnet listening at 100.64.0.1:8443 (can't read this machine's tailnet addresses: timeout)"
	if !got.OK || got.Detail != want {
		t.Errorf("atelier service = %+v, want ok, %q", got, want)
	}
}
