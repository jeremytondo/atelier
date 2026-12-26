package main

import (
	"context"
	"errors"
	"io/fs"
	"log/slog"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/jeremytondo/atelier/internal/macapp"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/serviceapi"
	"github.com/jeremytondo/atelier/internal/version"
)

func TestSkillShow(t *testing.T) {
	saved := version.Version
	t.Cleanup(func() { version.Version = saved })
	version.Version = "v1.2.3"

	stdout, stderr, code := cli(t, "", "skill", "show")
	if code != 0 {
		t.Fatalf("exit %d: %s", code, stderr)
	}
	for _, want := range []string{
		"# Atelier agent guide\n",
		"(v1.2.3)",
		"atelier whoami --json",
		"--host NAME",
		"--endpoint",
		"atelier api describe",
		"atelier skill show mac-vm`",
		"atelier skill show mac-test`",
		"atelier skill show mac-test-setup`",
		"atelier events --json",
		"| 2 | `bad_request` |",
		"| 7 | `unavailable` |",
		"| 1 | anything else",
	} {
		if !strings.Contains(stdout, want) {
			t.Errorf("guide doesn't say %q", want)
		}
	}
	if strings.Contains(stdout, "{{") {
		t.Errorf("guide has an unfilled placeholder:\n%s", stdout)
	}
	// Every exit code the CLI uses is in the guide's table.
	for _, c := range exitCodes {
		if !strings.Contains(stdout, "`"+string(c.code)+"`") {
			t.Errorf("guide doesn't document %s", c.code)
		}
	}
}

func TestSkillShowMacTest(t *testing.T) {
	// Guides must work offline, including on a Linux source machine.
	t.Setenv("ATELIER_SOCKET", filepath.Join(skillHome(t), "missing.sock"))
	for topic, want := range map[string][]string{
		"mac-test-installer":     {"#!/bin/bash", "/usr/bin/jq", "accessibility-ok", "\nPROBE\n", "/usr/local/libexec/atelier-test-accessibility"},
		"mac-test-accessibility": {"#!/bin/bash", ".mac.running.build", "api call atelier.version", "api call mac.window.list", "accessibility-ok"},
		"mac-vm":                 {"# Use a throwaway Mac VM", "vm.create", "vm.input", "vm.save", "vm.delete", "without asking", `"network":"offline"`},
		"mac-test": {
			"# Test a signed Mac app", "mac test-requirements", "mac_test.preflight", "mac_test.prepare", "mac_test.inventory", "mac_test.console", "Jump Desktop", "jump.attempt", "expires_at", "Take over on this device", "console.jump", "revision 12", "allow_standard_network", "Tailscale node", "owner access", "preapproved", "clean", "offline", "standard", "app_accessibility", "result.app_checks", "result.approval", "netstat",
			"mac_test.select", "mac_test.ready", "mac_test.start @start.json", "mac_test.exec @command.json", "mac_test.capture @action.json", "mac_test.read", "mac_test.stop @action.json",
			"next_sequence", "Never replay", "guest-01.png", "Copy Configuration Path", "pbcopy", "second seed", "parent directory", "mac config init", "Accessibility",
			"atelier cp -r", "received-JOB_ID", "job cancel", "directly on Linux", "running_build",
			"atelier api call mac_test.status", "host_id", "ready_to_validate", "busy",
			"atelier api call mac_test.validate @validation.json", "atelier job wait",
			"result.clean", "result.verified_artifact", "not_tested", "atelier skill show mac-test-setup",
		},
		"mac-test-setup": {
			"# Prepare a Mac test host", "mac/Guest/approval-bridge.c", "atelier-jump-seed", "bridge_sha256", "Start preparation", "Take over on this device", "console.jump", "tailscale status --json", "revision 13 policy",
			"mac_test.attend", "mac_test.remove_image", "owner_node_ids", "helper_sha256", "installer_sha256", "mac-test-accessibility", "atelier-test-NAME", "approvals", `"checks":["screen-recording","microphone"]`, "preapproved", "team_id", "bundle_id", "offline", "standard",
			"session_image", "allow_standard_network", "Tailscale node", "owner access", "peer_node_id", "manifest", "interrupted job",
			"~/.config/atelier/mac-test.json", "ScreenCaptureKit", "App Store & Known Developers",
			"spctl --status --verbose", "read:packages", "atelier skill show mac-test`",
			"--run-rpc", "libswiftCompatibilitySpan.dylib", "read-only", "atelier-pull-residue", "/usr/bin/sandbox-exec",
			"atelier api call mac_test.pull @validation.json", "result.installed_base", "ghcr.io/jeremytondo/atelier-macos-27@sha256:",
			"YYYY.MM.DD.N", "UTC build date", "Never overwrite a published tag", "by approved digest only",
		},
	} {
		stdout, stderr, code := cli(t, "", "skill", "show", topic)
		if code != 0 || stderr != "" || !strings.HasPrefix(stdout, want[0]) {
			t.Fatalf("%s: exit %d: %s", topic, code, stderr)
		}
		for _, part := range want {
			if !strings.Contains(stdout, part) {
				t.Errorf("%s missing %q", topic, part)
			}
		}
	}
	for _, args := range [][]string{{"unknown"}, {"../skill/skill"}, {"mac-test", "mac-test-setup"}, {"mac-test", "--json"}} {
		stdout, stderr, code := cli(t, "", append([]string{"skill", "show"}, args...)...)
		if code != 2 || stdout != "" || stderr == "" {
			t.Errorf("skill show %v: exit %d: %q %q", args, code, stdout, stderr)
		}
	}
}

// skillHome makes a temporary home for the skill commands.
func skillHome(t *testing.T) string {
	t.Helper()
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", "")
	t.Setenv("CODEX_HOME", "")
	return home
}

func skillStates(t *testing.T) map[string]string {
	t.Helper()
	stdout, stderr, code := cli(t, "", "skill", "status", "--json")
	if code != 0 {
		t.Fatalf("skill status: exit %d: %s", code, stderr)
	}
	var installs []skillInstall
	oneLine(t, stdout, &installs)
	states := map[string]string{}
	for _, in := range installs {
		states[in.Agent] = in.State
	}
	return states
}

func TestSkillLifecycle(t *testing.T) {
	home := skillHome(t)
	claude := filepath.Join(home, ".claude", "skills", "atelier", "SKILL.md")
	codex := filepath.Join(home, ".agents", "skills", "atelier", "SKILL.md")

	// No agent found: nothing to do, and nothing created.
	if _, stderr, code := cli(t, "", "skill", "setup"); code != 3 || !strings.Contains(stderr, "--agent") {
		t.Errorf("setup with no agent: exit %d: %s", code, stderr)
	}

	// Only Claude Code is here, so only it gets the skill.
	if err := os.Mkdir(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	stdout, stderr, code := cli(t, "", "skill", "setup")
	if code != 0 || !strings.Contains(stdout, "Claude Code  installed  "+claude) {
		t.Fatalf("setup: exit %d:\n%s%s", code, stdout, stderr)
	}
	data, err := os.ReadFile(claude)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(string(data), "---\nname: atelier\ndescription: ") ||
		!strings.Contains(string(data), "Mac app testing") || !strings.Contains(string(data), "atelier skill show") {
		t.Errorf("SKILL.md:\n%s", data)
	}
	if diff := cmp.Diff(map[string]string{"antigravity": skillMissing, "claude": skillInstalled, "codex": skillMissing}, skillStates(t)); diff != "" {
		t.Errorf("status after setup (-want +got):\n%s", diff)
	}

	// An older atelier's skill is outdated, and setup updates it.
	if err := os.WriteFile(claude, []byte("---\nname: atelier\n---\n"+skillMarker+"\nold\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if got := skillStates(t)["claude"]; got != skillOutdated {
		t.Errorf("state after an older install = %s, want outdated", got)
	}
	if _, stderr, code := cli(t, "", "skill", "setup"); code != 0 {
		t.Fatalf("setup over an outdated skill: exit %d: %s", code, stderr)
	}
	if got := skillStates(t)["claude"]; got != skillInstalled {
		t.Errorf("state after updating = %s, want installed", got)
	}

	// Status and removal leave a custom skill alone until setup replaces it.
	mine := []byte("---\nname: atelier\n---\nmy own\n")
	if err := os.MkdirAll(filepath.Dir(codex), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(codex, mine, 0o644); err != nil {
		t.Fatal(err)
	}
	if diff := cmp.Diff(map[string]string{"antigravity": skillMissing, "claude": skillInstalled, "codex": skillUnmanaged}, skillStates(t)); diff != "" {
		t.Errorf("status (-want +got):\n%s", diff)
	}

	// remove deletes only what setup installed.
	if _, stderr, code := cli(t, "", "skill", "remove"); code != 0 {
		t.Fatalf("remove: exit %d: %s", code, stderr)
	}
	if _, err := os.Stat(filepath.Dir(claude)); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("Claude Code's skill directory remains: %v", err)
	}
	if data, err := os.ReadFile(codex); err != nil || string(data) != string(mine) {
		t.Errorf("remove touched the unmanaged skill: %q, %v", data, err)
	}
	if diff := cmp.Diff(map[string]string{"antigravity": skillMissing, "claude": skillMissing, "codex": skillUnmanaged}, skillStates(t)); diff != "" {
		t.Errorf("status after remove (-want +got):\n%s", diff)
	}

	notes := filepath.Join(filepath.Dir(codex), "notes")
	if err := os.WriteFile(notes, mine, 0o644); err != nil {
		t.Fatal(err)
	}
	if _, stderr, code := cli(t, "", "skill", "setup", "--agent", "codex"); code != 0 {
		t.Fatalf("setup over a custom skill: exit %d: %s", code, stderr)
	}
	if got := skillStates(t)["codex"]; got != skillInstalled {
		t.Errorf("custom skill after setup = %s, want installed", got)
	}
	if data, err := os.ReadFile(notes); err != nil || string(data) != string(mine) {
		t.Errorf("setup changed a sibling: %q, %v", data, err)
	}

	if _, stderr, code := cli(t, "", "skill", "setup", "--agent", "cursor"); code != 2 {
		t.Errorf("setup --agent cursor: exit %d: %s", code, stderr)
	}
}

func TestSkillHonorsAgentHomes(t *testing.T) {
	skillHome(t)
	dir := t.TempDir()
	t.Setenv("CODEX_HOME", filepath.Join(dir, "codex"))
	if _, stderr, code := cli(t, "", "skill", "setup", "--agent", "codex"); code != 0 {
		t.Fatalf("setup: exit %d: %s", code, stderr)
	}
	if _, err := os.Stat(filepath.Join(dir, "codex", "skills", "atelier", "SKILL.md")); err != nil {
		t.Error(err)
	}
}

func TestSkillRefreshRespectsOwnership(t *testing.T) {
	home := skillHome(t)
	claude := filepath.Join(home, ".claude", "skills", "atelier", "SKILL.md")
	codex := filepath.Join(home, ".agents", "skills", "atelier", "SKILL.md")
	for _, path := range []string{claude, codex} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(claude, []byte("custom"), 0o644); err != nil {
		t.Fatal(err)
	}
	refreshInstalledSkills(slog.Default())
	if got, err := os.ReadFile(claude); err != nil || string(got) != "custom" {
		t.Fatalf("changed custom launcher: %q, %v", got, err)
	}
	if _, err := os.Lstat(codex); !errors.Is(err, fs.ErrNotExist) {
		t.Fatalf("reinstalled removed launcher: %v", err)
	}

	// An inaccessible agent home must not prevent another agent's refresh.
	t.Setenv("CLAUDE_CONFIG_DIR", claude)
	if err := os.WriteFile(codex, []byte(skillMarker), 0o644); err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	refreshInstalledSkills(slog.New(slog.NewTextHandler(&log, nil)))
	if !strings.Contains(log.String(), "agent=claude") {
		t.Errorf("missing warning: %s", log.String())
	}
	if got, err := os.ReadFile(codex); err != nil || string(got) != skillFile {
		t.Errorf("failed to update Codex: %q, %v", got, err)
	}
}

func TestSkillSetupReplacesFileLinks(t *testing.T) {
	home := skillHome(t)
	claude := filepath.Join(home, ".claude", "skills", "atelier", "SKILL.md")
	codex := filepath.Join(home, ".agents", "skills", "atelier", "SKILL.md")
	for _, path := range []string{claude, codex} {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	// A dangling link and a link to an outdated launcher.
	dangling := filepath.Join(home, "nowhere.md")
	if err := os.Symlink(dangling, claude); err != nil {
		t.Fatal(err)
	}
	marked := filepath.Join(home, "marked.md")
	if err := os.WriteFile(marked, []byte(skillMarker), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(marked, codex); err != nil {
		t.Fatal(err)
	}

	if diff := cmp.Diff(map[string]string{"antigravity": skillMissing, "claude": skillUnmanaged, "codex": skillUnmanaged}, skillStates(t)); diff != "" {
		t.Errorf("status (-want +got):\n%s", diff)
	}
	refreshInstalledSkills(slog.Default())
	if _, stderr, code := cli(t, "", "skill", "remove"); code != 0 {
		t.Fatalf("remove: exit %d: %s", code, stderr)
	}
	for _, path := range []string{claude, codex} {
		if _, err := os.Readlink(path); err != nil {
			t.Errorf("refresh or remove changed %s: %v", path, err)
		}
	}
	if _, stderr, code := cli(t, "", "skill", "setup"); code != 0 {
		t.Fatalf("setup over symlinks: exit %d: %s", code, stderr)
	}
	if states := skillStates(t); states["claude"] != skillInstalled || states["codex"] != skillInstalled {
		t.Errorf("setup did not replace file links: %v", states)
	}
	if _, err := os.Lstat(dangling); !errors.Is(err, fs.ErrNotExist) {
		t.Errorf("setup wrote through the dangling symlink: %v", err)
	}
	if got, err := os.ReadFile(marked); err != nil || string(got) != skillMarker {
		t.Errorf("changed link target: %q, %v", got, err)
	}
}

// TestSkillSetupRemoveJSON: skill setup and skill remove print what they
// did, with --json, as one line of JSON.
func TestSkillSetupRemoveJSON(t *testing.T) {
	home := skillHome(t)
	if err := os.MkdirAll(filepath.Join(home, ".claude"), 0o755); err != nil {
		t.Fatal(err)
	}
	for _, step := range []struct {
		cmd, state string
	}{{"setup", skillInstalled}, {"remove", skillMissing}} {
		stdout, stderr, code := cli(t, "", "skill", step.cmd, "--agent", "claude", "--json")
		if code != 0 || stderr != "" {
			t.Fatalf("skill %s --json: exit %d: %s", step.cmd, code, stderr)
		}
		var installs []skillInstall
		oneLine(t, stdout, &installs)
		if len(installs) != 1 || installs[0].Agent != "claude" || installs[0].State != step.state {
			t.Errorf("skill %s --json = %s, want claude %s", step.cmd, stdout, step.state)
		}
	}
}

// Feed actual CLI output to the shipped probe. The human-facing version
// command wraps its results in hosts, unlike the raw atelier.version RPC.
func TestMacTestAccessibilityProbe(t *testing.T) {
	home := skillHome(t)
	ts := startServer(t)
	t.Setenv("ATELIER_SOCKET", ts.Socket)
	build := &macapp.Build{Version: "1.2.3", Build: "466"}
	rpc.Register(ts.Registry(), rpc.Spec{Name: "atelier.version", Summary: "Version", Safety: rpc.ReadOnly}, func(context.Context, struct{}) (serviceapi.AtelierVersion, error) {
		return serviceapi.AtelierVersion{Mac: &macapp.Versions{State: "running", Installed: build, Running: build}}, nil
	})
	type windows struct {
		OnDesktop bool     `json:"on_desktop"`
		Windows   []string `json:"windows"`
	}
	rpc.Register(ts.Registry(), rpc.Spec{Name: "mac.window.list", Summary: "Windows", Safety: rpc.ReadOnly}, func(context.Context, struct{}) (windows, error) {
		return windows{true, []string{}}, nil
	})
	probe, stderr, code := cli(t, "", "skill", "show", "mac-test-accessibility")
	if code != 0 {
		t.Fatal(stderr)
	}
	read := func(method string) string {
		t.Helper()
		args := "--request-timeout 3s api call " + method + " --json"
		out, stderr, code := cli(t, "", strings.Fields(args)...)
		if code != 0 || !strings.Contains(probe, `"$cli" `+args) {
			t.Fatalf("probe call %s: %d %s", args, code, stderr)
		}
		return out
	}
	version, validWindows := read("atelier.version"), read("mac.window.list")
	jq, err := exec.LookPath("jq")
	if _, e := os.Stat("/usr/bin/jq"); e == nil {
		jq = "/usr/bin/jq"
	} else if err != nil {
		t.Skip("executing the probe requires jq")
	}
	// Replace guest-only paths and plist lookup, keeping the filters intact.
	probe = strings.NewReplacer(`cli="$app/Contents/Helpers/atelier"`, `replay() { if grep -q refused "$app/$5"; then cat "$app/$5" >&2; return 5; fi; cat "$app/$5"; }
cli=replay`, "/usr/local/share/atelier-test/jq", `"$JQ"`, "/usr/bin/plutil", "echo_version", "sleep 1", "exit 1").Replace(probe)
	for _, tc := range []struct {
		name, version, windows string
		wantOK                 bool
	}{
		{"success", version, validWindows, true},
		{"wrong running build", `{"mac":{"state":"running","running":{"build":"405","version":"1.2.3"},"installed":{"build":"466"}}}`, validWindows, false},
		{"wrong installed build", `{"mac":{"state":"running","running":{"build":"466","version":"1.2.3"},"installed":{"build":"405"}}}`, validWindows, false},
		{"denied", version, `{"error":{"data":{"code":"refused"},"message":"Atelier needs the Accessibility permission. Open Atelier in the menu bar to grant it."}}`, false},
		{"refused", version, `{"error":{"data":{"code":"refused"}}}`, false},
		{"malformed", version, `{"on_desktop":true,"windows":null}`, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if err := os.WriteFile(filepath.Join(home, "atelier.version"), []byte(tc.version), 0600); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(home, "mac.window.list"), []byte(tc.windows), 0600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "/bin/bash", "-c", "echo_version() { echo 1.2.3; }\n"+probe, "probe", home, "123", build.Build)
			cmd.Env = []string{"HOME=" + home, "PATH=/usr/bin:/bin", "JQ=" + jq}
			out, err := cmd.CombinedOutput()
			if tc.name == "denied" {
				if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 77 || string(out) != "accessibility-denied\n" {
					t.Fatalf("missing denial signal: %v %s", err, out)
				}
			} else if tc.wantOK {
				if err != nil || string(out) != "accessibility-ok\n" {
					t.Fatalf("probe: %v %s", err, out)
				}
			} else if cmd.ProcessState == nil || cmd.ProcessState.ExitCode() != 1 || len(out) != 0 {
				t.Fatalf("expected silent refusal, got %v %s", err, out)
			}
		})
	}
}
