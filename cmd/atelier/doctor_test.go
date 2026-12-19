package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/doctor"
	"github.com/jeremytondo/atelier/internal/integrations/rex"
	"github.com/jeremytondo/atelier/internal/integrations/t3"
	"github.com/jeremytondo/atelier/internal/service"
)

// TestDoctorRejectsRemote: doctor checks this machine only.
func TestDoctorRejectsRemote(t *testing.T) {
	if _, stderr, code := cli(t, "", "doctor", "--endpoint", "ws1"); code != 2 || !strings.Contains(stderr, "works on this machine only") {
		t.Errorf("doctor -S: exit %d: %s", code, stderr)
	}
}

// Exercise the real gh probe with only a fake executable on PATH.
func TestDoctorGitHubPackages(t *testing.T) {
	runner, svc := fakeService(t, service.Linux)
	t.Setenv("HOME", svc.Home)
	t.Setenv("PATH", svc.Home)
	t.Setenv("GH_TOKEN", "private-override")
	t.Setenv("GITHUB_TOKEN", "private-override")
	t.Setenv("GH_HOST", "private.invalid")
	t.Setenv("DEBUG", "api")
	t.Setenv("GH_DEBUG", "api")
	saved := doctorConfig
	t.Cleanup(func() { doctorConfig = saved })
	cfg := machineDoctor("")
	cfg.Mac = nil
	cfg.Tailnet = func(context.Context) (bool, error) { return false, nil }
	cfg.Rex = func(context.Context) (rex.Version, error) { return rex.Version{}, rex.ErrNotRunning }
	cfg.T3 = func(context.Context) (t3.Environment, error) { return t3.Environment{}, t3.ErrNotInstalled }
	doctorConfig = func(string) doctor.Config { return cfg }
	runner.reply["systemctl --user show --timestamp=utc atelier.service --property=LoadState,ActiveState,SubState,UnitFileState,MainPID,ActiveEnterTimestamp"] = "LoadState=loaded\nActiveState=active"
	unit := cfg.Service.UnitPath()
	if err := os.MkdirAll(filepath.Dir(unit), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(unit, []byte("# Installed by `atelier server install`; `atelier server uninstall` removes it.\n"), 0600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(svc.Home, "atelier"), nil, 0700); err != nil {
		t.Fatal(err)
	}

	const script = `#!/bin/sh
[ "$*" = "api --hostname github.com --include --silent user" ] || exit 9
[ -z "$GH_TOKEN$GITHUB_TOKEN$GH_HOST$DEBUG$GH_DEBUG" ] || exit 9
echo "private-error" >&2
printf '%s\r\n\r\nprivate-body\n' "$REPLY"
exit "$CODE"
`
	shim := filepath.Join(svc.Home, ".local", "share", "mise", "shims", "gh")
	if err := os.MkdirAll(filepath.Dir(shim), 0700); err != nil {
		t.Fatal(err)
	}
	const granted = "HTTP/2.0 200 OK\r\nX-OAuth-Scopes: "
	for _, tc := range []struct {
		name, reply, code, want string
		exit                    int
	}{
		{"gh absent", "", "", "~/.local/share/mise/shims", 1},
		{"dangling shim", granted + "read:packages", "0", "gh installation", 1},
		{"non-executable shim", granted + "read:packages", "0", "gh installation", 1},
		{"read", granted + "read:packages, delete_repo", "0", "covers read:packages", 0},
		{"existing write", granted + "write:packages", "0", "covers read:packages", 0},
		{"missing", granted + "delete_repo, repo", "0", "env -u GH_TOKEN -u GITHUB_TOKEN gh auth refresh -h github.com -s read:packages", 1},
		{"revoked", "HTTP/2.0 401 Unauthorized", "1", "atelier setup", 1},
		{"signed out", "", "4", "atelier setup", 1},
		{"offline", "", "1", "Couldn't verify read:packages", 1},
		{"forbidden", "HTTP/2.0 403 Forbidden\r\nX-OAuth-Scopes: repo", "1", "Couldn't verify read:packages", 1},
		{"non-200 success", "HTTP/2.0 403 Forbidden\r\nX-OAuth-Scopes: read:packages", "0", "Couldn't verify read:packages", 1},
		{"malformed status", "HTTP/x 200 OK\r\nX-OAuth-Scopes: read:packages", "0", "Couldn't verify read:packages", 1},
		{"duplicate header", granted + "read:packages\r\nX-Oauth-Scopes: repo", "0", "didn't report OAuth scopes", 1},
		{"oversized", granted + "read:packages\r\nExtra: " + strings.Repeat("x", 65536), "0", "Couldn't verify read:packages", 1},
		{"unknown scopes", "HTTP/2.0 200 OK", "0", "didn't report OAuth scopes", 1},
		{"malformed", granted + "read:packages, repo write:packages", "0", "didn't report OAuth scopes", 1},
		{"empty scopes", granted, "0", "didn't report OAuth scopes", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.code != "" {
				path := filepath.Join(svc.Home, "gh")
				if err := os.WriteFile(path, []byte(script), 0700); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Remove(path) })
			}
			// A broken shim must not fall back to the working gh on PATH.
			switch tc.name {
			case "dangling shim":
				if err := os.Symlink("missing", shim); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Remove(shim) })
			case "non-executable shim":
				if err := os.WriteFile(shim, nil, 0600); err != nil {
					t.Fatal(err)
				}
				t.Cleanup(func() { os.Remove(shim) })
			}
			cfg.GitHubScopes = machineDoctor("").GitHubScopes
			t.Setenv("REPLY", tc.reply)
			t.Setenv("CODE", tc.code)
			for _, args := range [][]string{{"doctor"}, {"doctor", "--json"}} {
				out, stderr, code := cli(t, "", args...)
				if code != tc.exit || stderr != "" || !strings.Contains(out, "GitHub packages") || !strings.Contains(out, tc.want) ||
					strings.Contains(out, "private-") || strings.Contains(out, "delete_repo") || strings.Contains(out, "write:packages") {
					t.Fatalf("%v: %d %s %s", args, code, out, stderr)
				}
				if len(args) == 2 {
					var report struct{ Checks []doctor.Check }
					oneLine(t, out, &report)
					if doctor.Problems(report.Checks) != (tc.exit != 0) {
						t.Fatal(out)
					}
				}
			}
		})
	}
}

func TestDoctorPrefersMiseGH(t *testing.T) {
	_, svc := fakeService(t, service.Linux)
	t.Setenv("HOME", svc.Home)
	shim := filepath.Join(svc.Home, ".local", "share", "mise", "shims", "gh")
	if err := os.MkdirAll(filepath.Dir(shim), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(shim, []byte("#!/bin/sh\necho 'HTTP/2.0 200 OK'\necho 'X-OAuth-Scopes: read:packages'\n"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(svc.Home, "gh"), []byte("#!/bin/sh\nexit 1\n"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, path := range []string{"", svc.Home} {
		t.Setenv("PATH", path)
		scopes, ok, err := machineDoctor("").GitHubScopes(t.Context())
		if err != nil || !ok || len(scopes) != 1 || scopes[0] != "read:packages" {
			t.Fatalf("didn't use the shim with PATH %q: %q, %v, %v", path, scopes, ok, err)
		}
	}
}
