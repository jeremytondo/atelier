package doctor

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/jeremytondo/atelier/internal/integrations/rex"
	"github.com/jeremytondo/atelier/internal/integrations/t3"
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

// newFixture is a Linux workstation where everything is as setup leaves it.
func newFixture(t *testing.T) *fixture {
	t.Helper()
	home := t.TempDir()
	f := &fixture{home: home, runner: fakeRunner{replies: map[string]string{}, fails: map[string]error{}}}
	serveSock := filepath.Join(home, "run", "serve.sock")
	m, err := service.New(service.Config{
		Platform:    service.Linux,
		Home:        home,
		UID:         1000,
		Socket:      filepath.Join(home, "run", "server.sock"),
		ServeSocket: serveSock,
		Runner:      f.runner,
		Ping:        func(context.Context, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, m.UnitPath(), "# Installed by `atelier server install`; `atelier server uninstall` removes it.\n")
	f.runner.replies["systemctl --user show --timestamp=utc atelier.service --property=LoadState,ActiveState,SubState,UnitFileState,MainPID,ActiveEnterTimestamp"] = "LoadState=loaded\nActiveState=active"
	f.runner.replies["systemctl --user show --timestamp=utc rex.service --property=LoadState,ActiveState,SubState,UnitFileState,MainPID,ActiveEnterTimestamp"] = "LoadState=loaded\nActiveState=active"
	f.serving(map[string]string{"8443": serveSock, "7297": "/run/user/1000/rex-serve.sock"})

	bin := filepath.Join(home, ".local", "share", "mise", "installs", "github-jeremytondo-atelier", "0.3.0")
	write(t, filepath.Join(bin, "atelier"), "")
	if err := os.Chmod(filepath.Join(bin, "atelier"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.cfg = Config{
		Role:    setup.Workstation,
		User:    "tester",
		Home:    home,
		Path:    bin + ":" + filepath.Join(home, ".local", "share", "mise", "shims"),
		Service: m,
		Rex: func(context.Context) (rex.Version, error) {
			return rex.Version{RexVersion: "0.1.0", APIRevision: 27}, nil
		},
		T3:       func(context.Context) (t3.Environment, error) { return t3.Environment{ServerVersion: "0.9.0"}, nil },
		Operator: func(context.Context) (string, error) { return "tester", nil },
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
		"ok  atelier service     atelier.service active; Tailscale Serve :8443",
		"ok  tailscale operator  tester",
		"ok  rex                 Rex 0.1.0, API revision 27",
		"ok  rex service         rex.service active; Tailscale Serve :7297",
		"ok  t3                  T3 Code 0.9.0",
	}
	if diff := cmp.Diff(want, Lines(checks)); diff != "" {
		t.Errorf("lines (-want +got):\n%s", diff)
	}
	if Problems(checks) {
		t.Error("Problems() on a healthy workstation")
	}
}

// TestRunReportsRexAndT3 reports a Rex or T3 Code that's missing, stopped,
// or answering in a way Atelier doesn't read, which only a workstation
// needs.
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
		{name: "missing on a workstation", role: setup.Workstation, rexErr: rex.ErrNotInstalled, t3Err: t3.ErrNotInstalled, rex: "not installed", t3: "not installed"},
		{name: "stopped on a workstation", role: setup.Workstation, rexErr: rex.ErrNotRunning, t3Err: t3.ErrNotRunning, rex: "installed, but no Rex server is running", t3: "installed, but no T3 Code server is running"},
		{name: "missing on a desktop", role: setup.Desktop, rexErr: rex.ErrNotInstalled, t3Err: t3.ErrNotInstalled, wantOK: true, rex: "not installed", t3: "not installed"},
		{
			name: "incompatible on a desktop", role: setup.Desktop,
			rexErr: errors.New("rex api call server.version: unknown method"), t3Err: errors.New("T3 Code's environment descriptor isn't one: <html>"),
			rex: "doesn't answer as Atelier expects, so rex.* fails: rex api call server.version: unknown method",
			t3:  "doesn't answer as Atelier expects, so t3.* fails: T3 Code's environment descriptor isn't one: <html>",
		},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newFixture(t)
			f.cfg.Role = tt.role
			f.cfg.Rex = func(context.Context) (rex.Version, error) { return rex.Version{}, tt.rexErr }
			f.cfg.T3 = func(context.Context) (t3.Environment, error) { return t3.Environment{}, tt.t3Err }
			checks := byName(Run(context.Background(), f.cfg))
			if got := checks["rex"]; got.OK != tt.wantOK || got.Detail != tt.rex {
				t.Errorf("rex = %+v, want ok %v, %q", got, tt.wantOK, tt.rex)
			}
			if got := checks["t3"]; got.OK != tt.wantOK || got.Detail != tt.t3 {
				t.Errorf("t3 = %+v, want ok %v, %q", got, tt.wantOK, tt.t3)
			}
		})
	}
}

func TestRunFindsCopiesOfAtelier(t *testing.T) {
	f := newFixture(t)
	other := filepath.Join(f.home, "bin")
	write(t, filepath.Join(other, "atelier"), "")
	if err := os.Chmod(filepath.Join(other, "atelier"), 0o755); err != nil {
		t.Fatal(err)
	}
	// A link to the same atelier is no copy, and neither is mise's shim.
	link := filepath.Join(f.home, "link")
	if err := os.MkdirAll(link, 0o755); err != nil {
		t.Fatal(err)
	}
	first := strings.Split(f.cfg.Path, ":")[0]
	if err := os.Symlink(filepath.Join(first, "atelier"), filepath.Join(link, "atelier")); err != nil {
		t.Fatal(err)
	}
	shims := filepath.Join(f.home, ".local", "share", "mise", "shims")
	write(t, filepath.Join(shims, "atelier"), "")
	if err := os.Chmod(filepath.Join(shims, "atelier"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.cfg.Path = strings.Join([]string{first, link, shims, other}, ":")

	got := byName(Run(context.Background(), f.cfg))["atelier on PATH"]
	want := "2 different copies, and the first one wins: " + filepath.Join(first, "atelier") + ", " + filepath.Join(other, "atelier") + "; keep one"
	if got.OK || got.Detail != want {
		t.Errorf("atelier on PATH = %+v, want %q", got, want)
	}
}

// TestRunOnADesktop finds the leftover mise copy beside Atelier.app's
// atelier, and asks nothing about Linux's services.
func TestRunOnADesktop(t *testing.T) {
	home := t.TempDir()
	app := filepath.Join(home, "Atelier.app")
	write(t, filepath.Join(app, service.AppAgentPath), "<plist/>")
	bin := filepath.Join(app, "Contents", "Helpers")
	write(t, filepath.Join(bin, "atelier"), "")
	if err := os.Chmod(filepath.Join(bin, "atelier"), 0o755); err != nil {
		t.Fatal(err)
	}
	leftover := filepath.Join(home, ".local", "share", "mise", "installs", "github-jeremytondo-atelier")
	write(t, filepath.Join(leftover, "0.2.1", "atelier"), "")
	runner := fakeRunner{replies: map[string]string{
		"launchctl print gui/501/dev.atelier.server": "gui/501/dev.atelier.server = {\n\tstate = running\n\tpid = 42\n}",
	}}
	serveSock := filepath.Join(home, "serve.sock")
	runner.replies["tailscale serve status --json"] = `{"TCP":{"8443":{"HTTPS":true}},"Web":{"mac.tailnet.ts.net:8443":{"Handlers":{"/":{"Proxy":"unix:` + serveSock + `"}}}}}`
	m, err := service.New(service.Config{
		Platform: service.MacOS, Home: home, UID: 501, AppPath: app,
		Socket: filepath.Join(home, "server.sock"), ServeSocket: serveSock,
		Runner: runner, Ping: func(context.Context, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	cfg := Config{
		Role: setup.Desktop, User: "tester", Home: home, Path: bin, Service: m,
		Rex: func(context.Context) (rex.Version, error) { return rex.Version{}, rex.ErrNotRunning },
		T3:  func(context.Context) (t3.Environment, error) { return t3.Environment{}, t3.ErrNotInstalled },
		Operator: func(context.Context) (string, error) {
			t.Error("doctor asked a Mac for Tailscale's operator")
			return "", nil
		},
	}

	checks := Run(context.Background(), cfg)
	want := []string{
		"!!  atelier on PATH  " + filepath.Join(bin, "atelier") + ", and a leftover mise copy in " + leftover + "; remove it with `mise uninstall --all github:jeremytondo/atelier`",
		"ok  atelier service  run by Atelier.app, running; Tailscale Serve :8443",
		"ok  rex              installed, but no Rex server is running",
		"ok  t3               not installed",
	}
	if diff := cmp.Diff(want, Lines(checks)); diff != "" {
		t.Errorf("lines (-want +got):\n%s", diff)
	}
}

// TestRunOnAHeadlessMac checks Rex's LaunchAgent and Serve's :7297, which
// a sandboxed Tailscale app may have refused setup.
func TestRunOnAHeadlessMac(t *testing.T) {
	home := t.TempDir()
	runner := fakeRunner{replies: map[string]string{
		"launchctl print gui/501/dev.atelier.server": "gui/501/dev.atelier.server = {\n\tstate = running\n\tpid = 42\n}",
		"launchctl print gui/501/dev.atelier.rex":    "gui/501/dev.atelier.rex = {\n\tstate = running\n\tpid = 43\n}",
	}}
	serveSock := filepath.Join(home, "serve.sock")
	runner.replies["tailscale serve status --json"] = `{"TCP":{"8443":{"HTTPS":true}},"Web":{"mac.tailnet.ts.net:8443":{"Handlers":{"/":{"Proxy":"unix:` + serveSock + `"}}}}}`
	m, err := service.New(service.Config{
		Platform: service.MacOS, Home: home, UID: 501, AppPath: filepath.Join(home, "Atelier.app"),
		Socket: filepath.Join(home, "server.sock"), ServeSocket: serveSock,
		Runner: runner, Ping: func(context.Context, string) error { return nil },
	})
	if err != nil {
		t.Fatal(err)
	}
	write(t, m.UnitPath(), "<!-- Installed by `atelier server install`; `atelier server uninstall` removes it. -->\n")
	cfg := Config{
		Role: setup.Workstation, User: "tester", Home: home, Service: m,
		Rex: func(context.Context) (rex.Version, error) {
			return rex.Version{RexVersion: "0.1.0", APIRevision: 27}, nil
		},
		T3: func(context.Context) (t3.Environment, error) { return t3.Environment{ServerVersion: "0.9.0"}, nil },
		Operator: func(context.Context) (string, error) {
			t.Error("doctor asked a Mac for Tailscale's operator")
			return "", nil
		},
	}

	checks := byName(Run(context.Background(), cfg))
	want := "dev.atelier.rex running; Tailscale Serve doesn't serve :7297; `atelier setup` sets it up"
	if got := checks["rex service"]; got.OK || got.Detail != want {
		t.Errorf("rex service = %+v, want a problem: %q", got, want)
	}
	if got := checks["atelier service"]; !got.OK {
		t.Errorf("atelier service = %+v", got)
	}
}

// TestRunOffTheTailnet doesn't blame the services for Serve when Tailscale
// can't be asked, as on a VM off the tailnet.
func TestRunOffTheTailnet(t *testing.T) {
	f := newFixture(t)
	f.runner.fails["tailscale serve status --json"] = errors.New("failed to connect to local tailscaled")
	checks := byName(Run(context.Background(), f.cfg))
	if got := checks["atelier service"]; !got.OK || !strings.Contains(got.Detail, "Tailscale isn't reachable") {
		t.Errorf("atelier service = %+v", got)
	}
}

func TestRunFindsWhatSetupWouldFix(t *testing.T) {
	f := newFixture(t)
	f.serving(map[string]string{"8443": "/elsewhere.sock"})
	f.cfg.Operator = func(context.Context) (string, error) { return "", nil }
	checks := byName(Run(context.Background(), f.cfg))
	for name, want := range map[string]string{
		"atelier service":    "atelier.service active; Tailscale Serve's :8443 points at unix:/elsewhere.sock, not serve.sock",
		"tailscale operator": "none; `atelier setup` makes tester the operator",
		"rex service":        "rex.service active; Tailscale Serve doesn't serve :7297; `atelier setup` sets it up",
	} {
		if got := checks[name]; got.OK || got.Detail != want {
			t.Errorf("%s = %+v, want a problem: %q", name, got, want)
		}
	}
}

// TestRunFindsAtelierThroughMisesShim, as setup's shell does, which has no
// mise activated.
func TestRunFindsAtelierThroughMisesShim(t *testing.T) {
	f := newFixture(t)
	shims := filepath.Join(f.home, ".local", "share", "mise", "shims")
	write(t, filepath.Join(shims, "atelier"), "")
	if err := os.Chmod(filepath.Join(shims, "atelier"), 0o755); err != nil {
		t.Fatal(err)
	}
	f.cfg.Path = shims
	got := byName(Run(context.Background(), f.cfg))["atelier on PATH"]
	if want := filepath.Join(shims, "atelier") + ", mise's shim"; !got.OK || got.Detail != want {
		t.Errorf("atelier on PATH = %+v, want %q", got, want)
	}
}
