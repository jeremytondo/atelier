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
)

// fakeDoctor has doctor check a machine with no atelier service, where Rex
// and T3 Code are as given, and reports the role doctor was asked about.
func fakeDoctor(t *testing.T, rexErr, t3Err error) *string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	var asked string
	saved := doctorConfig
	t.Cleanup(func() { doctorConfig = saved })
	doctorConfig = func(role string) doctor.Config {
		asked = role
		return doctor.Config{
			Role: role, User: "tester", Home: home, Path: "",
			ServiceErr: os.ErrNotExist,
			Rex:        func(context.Context) (rex.Version, error) { return rex.Version{RexVersion: "0.1.0"}, rexErr },
			T3:         func(context.Context) (t3.Environment, error) { return t3.Environment{ServerVersion: "0.9.0"}, t3Err },
			Operator:   func(context.Context) (string, error) { return "tester", nil },
		}
	}
	return &asked
}

func TestDoctor(t *testing.T) {
	asked := fakeDoctor(t, rex.ErrNotRunning, nil)
	home, _ := os.UserHomeDir()
	if err := os.MkdirAll(filepath.Join(home, ".config", "mise"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(home, ".config", "mise", "miserc.local.toml"), []byte(`env = ["desktop"]`+"\n"), 0o644); err != nil {
		t.Fatal(err)
	}

	stdout, stderr, code := cli(t, "", "doctor")
	if code != 1 {
		t.Fatalf("doctor exited %d, want 1 for the missing service\n%s", code, stderr)
	}
	if *asked != "desktop" {
		t.Errorf("doctor checked the %q role, want setup's", *asked)
	}
	for _, want := range []string{
		"Role: desktop\n",
		"!!  atelier on PATH  no atelier on PATH\n",
		"!!  atelier service  file does not exist\n",
		"ok  rex              installed, but no Rex server is running\n",
		"ok  t3               T3 Code 0.9.0\n",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("doctor printed\n%s\nwant %q", stdout, want)
		}
	}

	var report struct {
		Role   string         `json:"role"`
		Checks []doctor.Check `json:"checks"`
	}
	stdout, _, code = cli(t, "", "doctor", "--json")
	if code != 1 {
		t.Errorf("doctor --json exited %d, want 1", code)
	}
	oneLine(t, stdout, &report)
	if report.Role != "desktop" || len(report.Checks) != 4 || report.Checks[2].Name != "rex" {
		t.Errorf("report = %+v", report)
	}

	if _, stderr, code := cli(t, "", "doctor", "-H", "ws1"); code != 2 || !strings.Contains(stderr, "-H/--host doesn't apply") {
		t.Errorf("doctor -H: exit %d: %s", code, stderr)
	}
}
