package tailscale

import (
	"os"
	"os/exec"
	"runtime"
	"strings"
	"testing"
)

func TestParseStatus(t *testing.T) {
	status, err := ParseStatus([]byte(`{
		"Version": "1.90.0",
		"BackendState": "Running",
		"Self": {"ID": "n1", "HostName": "ws1", "DNSName": "ws1.example.ts.net.", "UserID": 42, "Online": true},
		"User": {
			"42": {"ID": 42, "LoginName": "me@example.com", "DisplayName": "Me"},
			"7": {"ID": 7, "LoginName": "other@example.com", "DisplayName": "Other"}
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	if !status.Running() {
		t.Error("Running() = false, want true")
	}
	if status.Self.DNSName != "ws1.example.ts.net." {
		t.Errorf("Self.DNSName = %q", status.Self.DNSName)
	}
	owner, ok := status.Owner()
	if !ok || owner.LoginName != "me@example.com" || owner.DisplayName != "Me" {
		t.Errorf("Owner() = %+v, %v; want me@example.com", owner, ok)
	}
}

func TestOwnerMissing(t *testing.T) {
	for name, doc := range map[string]string{
		"logged out":  `{"BackendState": "NeedsLogin"}`,
		"unknown uid": `{"BackendState": "Running", "Self": {"UserID": 9}, "User": {}}`,
		"tagged":      `{"BackendState": "Running", "Self": {"UserID": 9}, "User": {"9": {"ID": 9, "LoginName": "tagged-devices"}}}`,
		"self tags":   `{"BackendState": "Running", "Self": {"UserID": 9, "Tags": ["tag:server"]}, "User": {"9": {"ID": 9, "LoginName": "me@example.com"}}}`,
	} {
		t.Run(name, func(t *testing.T) {
			status, err := ParseStatus([]byte(doc))
			if err != nil {
				t.Fatal(err)
			}
			if owner, ok := status.Owner(); ok {
				t.Errorf("Owner() = %+v, want none", owner)
			}
		})
	}
}

func TestOwnedPeers(t *testing.T) {
	status, err := ParseStatus([]byte(`{
		"BackendState": "Running",
		"Self": {"DNSName": "ws1.example.ts.net.", "UserID": 42},
		"User": {"42": {"ID": 42, "LoginName": "me@example.com"}, "7": {"ID": 7, "LoginName": "other@example.com"}},
		"Peer": {
			"nodekey:2": {"DNSName": "vm1.example.ts.net.", "OS": "linux", "UserID": 42, "Online": true},
			"nodekey:3": {"DNSName": "mac.example.ts.net.", "OS": "macOS", "UserID": 42, "Online": true},
			"nodekey:4": {"DNSName": "off.example.ts.net.", "OS": "linux", "UserID": 42, "Online": false},
			"nodekey:5": {"DNSName": "theirs.example.ts.net.", "OS": "linux", "UserID": 7, "Online": true},
			"nodekey:6": {"DNSName": "ci.example.ts.net.", "OS": "linux", "UserID": 42, "Online": true, "Tags": ["tag:ci"]},
			"nodekey:7": {"DNSName": "shared.other.ts.net.", "OS": "linux", "UserID": 42, "Online": true, "ShareeNode": true}
		}
	}`))
	if err != nil {
		t.Fatal(err)
	}
	var got []string
	for _, n := range status.OwnedPeers() {
		got = append(got, n.DNSName+" "+n.OS)
	}
	want := []string{"mac.example.ts.net. macOS", "off.example.ts.net. linux", "vm1.example.ts.net. linux"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("OwnedPeers() = %q, want %q", got, want)
	}

	status.User["42"] = UserProfile{ID: 42, LoginName: "tagged-devices"}
	if peers := status.OwnedPeers(); len(peers) != 0 {
		t.Errorf("OwnedPeers() of a tagged node = %d peers, want none", len(peers))
	}
}

func TestPickCommand(t *testing.T) {
	app := func(path string) bool { return path == MacAppCommand }
	none := func(string) bool { return false }
	for _, tc := range []struct {
		goos   string
		exists func(string) bool
		want   string
	}{
		// The app's binary, even with a tailscale on PATH.
		{"darwin", app, MacAppCommand},
		{"darwin", none, "tailscale"},
		{"linux", app, "tailscale"},
	} {
		if got := pickCommand(tc.goos, tc.exists); got != tc.want {
			t.Errorf("pickCommand(%s, ...) = %q, want %q", tc.goos, got, tc.want)
		}
	}
}

func TestParseOperator(t *testing.T) {
	for data, want := range map[string]string{
		`{"ControlURL":"https://controlplane.tailscale.com","OperatorUser":"jeremy"}`: "jeremy",
		`{"ControlURL":"https://controlplane.tailscale.com"}`:                         "",
	} {
		if got, err := ParseOperator([]byte(data)); err != nil || got != want {
			t.Errorf("ParseOperator(%s) = %q, %v, want %q", data, got, err, want)
		}
	}
	if _, err := ParseOperator([]byte("not json")); err == nil {
		t.Error("ParseOperator(not json) succeeded")
	}
}

// TestCommandAppIsCLI checks that running Tailscale's Mac app binary has it
// act as its command line: under Atelier.app's agent there's no TERM, and
// without TAILSCALE_BE_CLI the binary starts its GUI instead.
func TestCommandAppIsCLI(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("Tailscale's app is only on macOS")
	}
	if _, err := os.Stat(MacAppCommand); err != nil {
		t.Skip("Tailscale.app isn't installed")
	}
	t.Setenv(beCLI, "")
	t.Setenv("TERM", "") // as under Atelier.app's agent
	name := Command()
	if name != MacAppCommand {
		t.Fatalf("Command() = %q, want %q", name, MacAppCommand)
	}
	// It runs `version`, which needs no login and changes nothing.
	out, err := exec.Command(name, "version").CombinedOutput()
	if err != nil || strings.Contains(string(out), "GUI") || strings.Contains(string(out), "Warning") {
		t.Errorf("%s version = %q, %v; want the CLI's version", name, out, err)
	}
}
