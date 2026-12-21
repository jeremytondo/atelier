package main

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/doctor"
	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/integrations/rex"
	"github.com/jeremytondo/atelier/internal/macapp"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/service"
	"github.com/jeremytondo/atelier/internal/serviceapi"
	"github.com/jeremytondo/atelier/internal/setup"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
	"github.com/jeremytondo/atelier/internal/version"
)

const nativeReport = `{"versions":{"state":"running","installed":{"version":"2.4","build":"102","core":"v0.4.0"},"running":{"version":"2.3","build":"99","core":"v0.3.0"},"update":"in_progress","restart_phase":"quitting","restarting_as":{"version":"2.4","build":"102"}},"checks":[{"name":"Accessibility","ok":true,"detail":"Granted to Atelier.app."},{"name":"Configuration","ok":true,"detail":"/private/test/config.toml"}]}`

// Exercise the actual subprocess boundary, with no access to live helpers.
func fakeMacHelper(t *testing.T, reply string) (macapp.Helper, func() string) {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	noLocalServer(t)
	t.Setenv("REPLY", reply)
	path := filepath.Join(home, "helper")
	if err := os.WriteFile(path, []byte(`#!/bin/sh
echo "$*" >> "$HOME/actions"
printf '%s\n' "$REPLY"
`), 0700); err != nil {
		t.Fatal(err)
	}
	saved := macHelper
	t.Cleanup(func() { macHelper = saved })
	macHelper = func() macapp.Helper {
		return macapp.Helper{Path: path, Run: func(ctx context.Context, action string) ([]byte, error) {
			return exec.CommandContext(ctx, path, "support", action).Output()
		}}
	}
	return macHelper(), func() string {
		data, err := os.ReadFile(filepath.Join(home, "actions"))
		if err != nil && !errors.Is(err, os.ErrNotExist) {
			t.Fatal(err)
		}
		return string(data)
	}
}

func TestMacRecoveryOffline(t *testing.T) {
	for _, tc := range []struct {
		action, outcome, code string
		exit                  int
	}{
		{"quit", "quitting", "", 0},
		{"quit", "already_quitting", "", 0},
		{"restart", "not_running", "", 0},
		{"restart", "restarted", "", 0},
		{"restart", "already_quitting", "", 0},
		{"restart", "busy", "timeout", 6},
		{"restart", "invalid signature", "refused", 5},
		{"quit", "missing", "not_found", 3},
		{"quit", "lost reply", "unavailable", 7},
	} {
		t.Run(tc.action+"/"+tc.outcome, func(t *testing.T) {
			_, calls := fakeMacHelper(t, `{"outcome":"`+tc.outcome+`","message":"app `+tc.outcome+`","code":"`+tc.code+`"}`)
			t.Setenv(client.ServerEnv, "mini")
			for _, args := range [][]string{{"mac", tc.action, "--json"}, {"--endpoint", "mini", "mac", tc.action}, {"--host", "@self", "mac", tc.action, "extra"}} {
				if out, _, code := cli(t, "", args...); code != 2 || out != "" || calls() != "" {
					t.Fatalf("%v ran: %q", args, calls())
				}
			}
			t.Setenv(client.ServerEnv, "")
			args := []string{"--host", "@self", "mac", tc.action}
			out, stderr, code := cli(t, "", args...)
			if code != tc.exit || !strings.Contains(out+stderr, "app "+tc.outcome) {
				t.Fatalf("%d %q %q", code, out, stderr)
			}
			out, stderr, code = cli(t, "", append(args, "--json")...)
			if code != tc.exit || calls() != strings.Repeat("support "+tc.action+"\n", 2) {
				t.Fatalf("%d %q %q calls %q", code, out, stderr, calls())
			}
			if code == 0 {
				var result macapp.Action
				oneLine(t, out, &result)
				if result.Outcome != tc.outcome || stderr != "" {
					t.Fatalf("result %q %q", out, stderr)
				}
			} else {
				var failure struct{ Error rpc.Error }
				oneLine(t, stderr, &failure)
				if string(failure.Error.Data.Code) != tc.code || out != "" {
					t.Fatalf("failure %q %q", out, stderr)
				}
			}
		})
	}
}

func TestPackageBinaryVersion(t *testing.T) {
	_, calls := fakeMacHelper(t, nativeReport)
	fakeLocal(t, version.Info{Version: "v0.5.1-dev.2+abc1234", Commit: testSHA}, "", false)
	t.Setenv("ATELIER_SERVER", "")
	t.Setenv("ATELIER_PACKAGE_BUILD_ONLY", "1")
	out, stderr, code := cli(t, "", "version")
	if code != 0 || stderr != "" || out != "Atelier CLI  v0.5.1-dev.2+abc1234\n" || calls() != "" {
		t.Fatalf("package probe = %d %q %q, helper calls %q", code, out, stderr, calls())
	}

	// The private probe never overrides flags or an explicit target.
	for _, args := range [][]string{{"version", "--json"}, {"--host", "@self", "version"}} {
		out, stderr, code = cli(t, "", args...)
		if code == 0 || stderr != "" || !strings.Contains(out, "v0.4.0") {
			t.Errorf("%v = %d %q %q, want full report", args, code, out, stderr)
		}
	}
}

func TestMacVersionOfflineAndTargeted(t *testing.T) {
	helper, calls := fakeMacHelper(t, nativeReport)
	fakeLocal(t, version.Info{Version: "v9.0.0"}, "caller-image", true)
	out, stderr, code := cli(t, "", "version", "--json")
	var v versions
	oneHost(t, out, &v)
	if code == 0 || stderr != "" || v.ServerError == "" || v.Mac == nil || v.Mac.Update != "in_progress" || v.Mac.Installed.Core != "v0.4.0" || v.Mac.Running.Build != "99" || strings.Contains(out, "/private") {
		t.Fatalf("offline version = %d %s %s", code, out, stderr)
	}
	ts := testserver.Start(t)
	serviceapi.Register(ts.Server, serviceapi.Config{Home: t.TempDir(), Platform: service.MacOS, MacReport: helper.Report, Versions: serviceapi.VersionProbes{Build: func() string { return "v0.4.0" }}})
	t.Setenv("ATELIER_SOCKET", ts.Socket)
	t.Setenv("REPLY", `{"versions":{"state":"not_running","installed":{"version":"2.4","build":"102"}},"checks":[{"name":"Running app","ok":false,"detail":"Not running"}]}`)
	out, stderr, code = cli(t, "", "version")
	if code != 0 || stderr != "" || !strings.Contains(out, "not running") || !strings.Contains(out, "2.4 (102)") || !strings.Contains(out, "v0.4.0") {
		t.Fatalf("closed = %d %s %s", code, out, stderr)
	}
	t.Setenv("REPLY", strings.Replace(nativeReport, "v0.4.0", "v0.5.0", 1))
	out, stderr, code = cli(t, "", "version", "--json")
	var pending versions
	oneHost(t, out, &pending)
	if code != 0 || stderr != "" || pending.Server == nil || pending.Server.NeedsRestart == nil || !*pending.Server.NeedsRestart || pending.Server.Compatibility != "compatible" {
		t.Fatalf("core mismatch = %d %s %s", code, out, stderr)
	}
	t.Setenv("REPLY", nativeReport)

	macHelper = func() macapp.Helper { t.Fatal("targeted version used the caller's app"); return macapp.Helper{} }
	raw, err := ts.Registry().Call(t.Context(), "host.status", nil)
	if err != nil {
		t.Fatal(err)
	}
	var h host.Status
	oneLine(t, string(raw)+"\n", &h)
	h.Role = "mac"
	h.Hostname = "mini"
	ts.Registry().Remove("host.status")
	rpc.Register(ts.Registry(), rpc.Spec{Name: "host.status", Summary: "Mac fixture", Safety: rpc.ReadOnly}, func(context.Context, struct{}) (host.Status, error) { return h, nil })
	target := "unix://" + ts.Socket
	for _, args := range [][]string{{"version"}, {"version", "--json"}, {"api", "call", "atelier.version"}} {
		out, stderr, code = cli(t, "", append([]string{"--endpoint", target}, args...)...)
		if code != 0 || stderr != "" || !strings.Contains(out, "2.4") || !strings.Contains(out, "2.3") || !strings.Contains(out, "quitting") || strings.Contains(out, "caller-image") || strings.Contains(out, "/private") || strings.Contains(out, "Accessibility") || (args[0] == "version" && !strings.Contains(out, "mini")) {
			t.Fatalf("targeted %v = %d %s %s", args, code, out, stderr)
		}
	}
	if calls() != strings.Repeat("support report\n", 6) {
		t.Fatalf("calls %q", calls())
	}
}

func TestMacDoctor(t *testing.T) {
	for _, tc := range []struct {
		name, report, want string
		exit               int
	}{
		{"healthy", nativeReport, "Granted to Atelier.app.", 0},
		{"missing permission", strings.Replace(nativeReport, `true,"detail":"Granted to Atelier.app."`, `false,"detail":"Enable Accessibility"`, 1), "Enable Accessibility", 1},
		{"missing provider", nativeReport, "Not registered", 1},
		{"server down", nativeReport, "atelier server start", 1},
		{"incompatible", nativeReport, "incompatible", 1},
		{"app down", `{"versions":{"state":"not_running"},"checks":[{"name":"Accessibility","ok":false,"detail":"Unavailable until Atelier.app answers."}]}`, "Unavailable until Atelier.app answers", 1},
		{"helper unavailable", "invalid", "Native checks unavailable", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			helper, calls := fakeMacHelper(t, tc.report)
			runner, cfg := fakeService(t, service.MacOS)
			cfg.UID = 502
			cfg.AppPath = filepath.Join(cfg.Home, "Atelier.app")
			bin := filepath.Join(cfg.AppPath, "Contents", "Helpers")
			for _, path := range []string{filepath.Join(bin, "atelier"), filepath.Join(cfg.AppPath, service.AppAgentPath)} {
				if err := os.MkdirAll(filepath.Dir(path), 0700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(path, nil, 0700); err != nil {
					t.Fatal(err)
				}
			}
			runner.reply["launchctl print gui/502/dev.atelier.server"] = "gui/502/dev.atelier.server = {\nstate = running\n}"
			probes := 0
			cfg.ServerStatus = func(context.Context, string) (server.Status, error) {
				probes++
				result := server.Status{AtelierVersion: "v0.4.0", APIRevision: server.APIRevision, APIMinRevision: server.APIMinRevision, Capabilities: []string{"mac"}}
				switch tc.name {
				case "server down":
					return server.Status{}, errors.New("offline")
				case "incompatible":
					result.APIRevision = 4
					result.APIMinRevision = 4
				case "missing provider":
					result.Capabilities = nil
				}
				return result, nil
			}
			m, err := service.New(cfg)
			if err != nil {
				t.Fatal(err)
			}
			saved := doctorConfig
			t.Cleanup(func() { doctorConfig = saved })
			doctorConfig = func(string) doctor.Config {
				return doctor.Config{
					Home: cfg.Home, Path: bin, Role: setup.Desktop, Service: m, Mac: helper.Report,
					GitHubScopes:  func(context.Context) ([]string, bool, error) { return []string{"read:packages"}, true, nil },
					Tailnet:       func(context.Context) (bool, error) { return false, nil },
					CoreInstalled: func(context.Context) (bool, error) { return false, nil },
					Rex:           func(context.Context) (rex.Version, error) { return rex.Version{}, rex.ErrNotRunning },
				}
			}
			for _, args := range [][]string{{"doctor"}, {"doctor", "--json"}} {
				out, stderr, code := cli(t, "", args...)
				if code != tc.exit || stderr != "" || !strings.Contains(out, tc.want) || !strings.Contains(out, "Mac provider") || !strings.Contains(out, "rex") || !strings.Contains(out, "atelier service") {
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
			if probes != 2 || calls() != strings.Repeat("support report\n", 2) {
				t.Fatalf("probes %d, calls %q", probes, calls())
			}
		})
	}
}

func TestVersionIncompatibleServer(t *testing.T) {
	ts := testserver.Start(t)
	t.Setenv("ATELIER_SOCKET", ts.Socket)
	ts.Registry().Remove("server.status")
	rpc.Register(ts.Registry(), rpc.Spec{Name: "server.status", Summary: "Future release", Safety: rpc.ReadOnly}, func(context.Context, struct{}) (server.Status, error) {
		return server.Status{AtelierVersion: "v9.1", APIRevision: server.APIRevision + 1, APIMinRevision: server.APIRevision + 1}, nil
	})
	for _, args := range [][]string{{"version"}, {"version", "--json"}} {
		out, stderr, code := cli(t, "", args...)
		if code == 0 || stderr != "" || !strings.Contains(out, "incompatible") || !strings.Contains(out, "v9.1") {
			t.Fatalf("%v: %d %s %s", args, code, out, stderr)
		}
	}
}

func TestMacCoreRestartState(t *testing.T) {
	ts := testserver.Start(t)
	t.Setenv("ATELIER_SOCKET", ts.Socket)
	for _, tc := range []struct {
		installed string
		restart   *bool
	}{
		{"core/v0.4.0", new(false)}, {"devel", nil}, {"v0.5.0", new(false)},
	} {
		ts.Registry().Remove("atelier.version")
		rpc.Register(ts.Registry(), rpc.Spec{Name: "atelier.version", Safety: rpc.ReadOnly, Summary: "fixture"}, func(context.Context, struct{}) (serviceapi.AtelierVersion, error) {
			return serviceapi.AtelierVersion{Core: serviceapi.Versions{Running: "v0.4.0", Installed: tc.installed, NeedsRestart: tc.restart}, Mac: &macapp.Versions{Installed: &macapp.Build{Core: tc.installed}}}, nil
		})
		out, detail, code := cli(t, "", "version", "--json")
		var v versions
		oneHost(t, out, &v)
		if code != 0 || v.Server == nil || (v.Server.NeedsRestart == nil) != (tc.restart == nil) || v.Server.NeedsRestart != nil && *v.Server.NeedsRestart {
			t.Errorf("%d %s %s", code, out, detail)
		}
	}
}

func TestMacTestRequirements(t *testing.T) {
	root := t.TempDir()
	t.Setenv("HOME", root)
	noLocalServer(t)
	for _, tc := range []struct{ input, want, field string }{
		{"", "null", ""},
		{"[future]\noption = 3", "null", ""},
		{"[mac_test]\nimage='clean'", `{"image":"clean"}`, ""},
		{"[mac_test]\nimage='atelier'\npermissions=['accessibility']", `{"image":"atelier","permissions":["accessibility"]}`, ""},
		{"[mac_test]\nimage='clean'\npermissions=['accessibility']", "", "permissions"},
		{"[mac_test]\nimage='app'", "", "permissions"},
		{"[mac_test]\nimage='app'\npermissions=['ax','ax']", "", "permissions"},
		{"[mac_test]\nimage='app'\npermissions=[1]", "", "permissions"},
		{"[mac_test]\nimage='../../app'", "", "image"},
		{"[mac_test]\nimage='clean'\nhost='secret'", "", "host"},
		{"[mac_test]\nimage = '", "", "line 2"},
		{"[mac_test]\n\"secret\\u001b\"=true", "", "unknown"},
		{"[mac_test]\nsecret" + strings.Repeat("x", 4096) + "=true", "", "unknown"},
	} {
		if tc.input != "" {
			if err := os.WriteFile(filepath.Join(root, "atelier.toml"), []byte(tc.input), 0600); err != nil {
				t.Fatal(err)
			}
		}
		out, stderr, code := cli(t, "", "mac", "test-requirements", root, "--json")
		if strings.TrimSpace(out) != tc.want || (code == 0) != (tc.field == "") || !strings.Contains(stderr, tc.field) || strings.Contains(stderr, "secret") {
			t.Errorf("%q: %d %q %q", tc.input, code, out, stderr)
		}
	}
}
