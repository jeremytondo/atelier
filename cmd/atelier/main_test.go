package main

import (
	"context"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/host"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
	"github.com/jeremytondo/atelier/internal/version"
)

const testSHA = "3cf51890a1b2c3d4e5f60718293a4b5c6d7e8f90"

// fakeLocal makes this machine's binary info and its Atelier OS image
// those given, for the rest of the test.
func fakeLocal(t *testing.T, info version.Info, image string, ok bool) {
	t.Helper()
	savedBuild, savedImage := buildInfo, atelierLinux
	t.Cleanup(func() { buildInfo, atelierLinux = savedBuild, savedImage })
	buildInfo = func() version.Info { return info }
	atelierLinux = func() (string, bool) { return image, ok }
}

// noLocalServer points this machine's server socket at one nothing
// listens on, so a command that tries to reach it fails.
func noLocalServer(t *testing.T) {
	t.Helper()
	t.Setenv("ATELIER_SOCKET", filepath.Join(t.TempDir(), "server.sock"))
}

// TestVersion: atelier version reads this machine's versions itself, with
// no server running, when the target is local.
func TestVersion(t *testing.T) {
	const sha = testSHA
	for name, tt := range map[string]struct {
		info     version.Info
		image    string
		ok       bool
		want     string
		wantJSON string
	}{
		"stamped clean on Atelier OS": {
			info:     version.Info{Version: "v1.2.3", Commit: sha, Dirty: false},
			image:    "v0.2.1",
			ok:       true,
			want:     "Atelier CLI  v1.2.3\nCommit       " + sha + "\nAtelier OS   v0.2.1\n",
			wantJSON: `{"atelier_version":"v1.2.3","commit":"` + sha + `","dirty":false,"os_image_version":"v0.2.1"}` + "\n",
		},
		"stamped dirty elsewhere": {
			info:     version.Info{Version: "v1.2.3", Commit: sha, Dirty: true},
			want:     "Atelier CLI  v1.2.3\nCommit       " + sha + " (dirty)\n",
			wantJSON: `{"atelier_version":"v1.2.3","commit":"` + sha + `","dirty":true}` + "\n",
		},
		"stamped no vcs on Atelier OS": {
			info:     version.Info{Version: "v1.2.3"},
			image:    "v0.2.1",
			ok:       true,
			want:     "Atelier CLI  v1.2.3\nAtelier OS   v0.2.1\n",
			wantJSON: `{"atelier_version":"v1.2.3","dirty":false,"os_image_version":"v0.2.1"}` + "\n",
		},
		"Atelier OS without an IMAGE_VERSION": {
			info:     version.Info{Version: "v1.2.3", Commit: sha},
			image:    "",
			ok:       true,
			want:     "Atelier CLI  v1.2.3\nCommit       " + sha + "\n",
			wantJSON: `{"atelier_version":"v1.2.3","commit":"` + sha + `","dirty":false}` + "\n",
		},
		"stamped no vcs elsewhere": {
			info:     version.Info{Version: "v1.2.3"},
			want:     "Atelier CLI  v1.2.3\n",
			wantJSON: `{"atelier_version":"v1.2.3","dirty":false}` + "\n",
		},
		"devel dirty elsewhere": {
			info:     version.Info{Version: "devel-" + sha + "-dirty", Commit: sha, Dirty: true},
			want:     "Atelier CLI  devel-" + sha + "-dirty\nCommit       " + sha + " (dirty)\n",
			wantJSON: `{"atelier_version":"devel-` + sha + `-dirty","commit":"` + sha + `","dirty":true}` + "\n",
		},
	} {
		for _, env := range []*string{nil, ptr(""), ptr("  "), ptr("local")} {
			label := "unset"
			if env != nil {
				label = "ATELIER_SERVER=" + *env
			}
			t.Run(name+"/"+label, func(t *testing.T) {
				fakeLocal(t, tt.info, tt.image, tt.ok)
				noLocalServer(t)
				t.Setenv(client.ServerEnv, "")
				if env == nil {
					os.Unsetenv(client.ServerEnv)
				} else {
					t.Setenv(client.ServerEnv, *env)
				}
				for _, args := range [][]string{{"version"}, {"-S", "local", "version"}, {"version", "--server="}} {
					stdout, stderr, code := cli(t, "", args...)
					if code != 0 || stderr != "" || stdout != tt.want {
						t.Errorf("atelier %s: exit %d, printed %q, %q; want %q", strings.Join(args, " "), code, stdout, stderr, tt.want)
					}
					args = append(args, "--json")
					stdout, stderr, code = cli(t, "", args...)
					if code != 0 || stderr != "" || stdout != tt.wantJSON {
						t.Errorf("atelier %s: exit %d, printed %q, %q; want %q", strings.Join(args, " "), code, stdout, stderr, tt.wantJSON)
					}
				}
			})
		}
	}
}

// TestVersionRemote: atelier version asks the server of the machine -S, or
// else $ATELIER_SERVER, names for its versions, and prints them as it does
// this machine's.
func TestVersionRemote(t *testing.T) {
	const sha = testSHA
	// This machine's versions differ from every test server's, so output
	// that came from here instead shows.
	fakeLocal(t, version.Info{Version: "v9.9.9", Commit: "local"}, "v9.9.9", true)
	for name, tt := range map[string]struct {
		info     version.Info
		image    string
		ok       bool
		want     string
		wantJSON string
	}{
		"clean on Atelier OS": {
			info:     version.Info{Version: "v0.4.0", Commit: sha},
			image:    "v0.2.1",
			ok:       true,
			want:     "Atelier server  v0.4.0\nCommit          " + sha + "\nAtelier OS      v0.2.1\n",
			wantJSON: `{"atelier_version":"v0.4.0","commit":"` + sha + `","dirty":false,"os_image_version":"v0.2.1"}` + "\n",
		},
		"dirty elsewhere": {
			info:     version.Info{Version: "devel-" + sha + "-dirty", Commit: sha, Dirty: true},
			want:     "Atelier server  devel-" + sha + "-dirty\nCommit          " + sha + " (dirty)\n",
			wantJSON: `{"atelier_version":"devel-` + sha + `-dirty","commit":"` + sha + `","dirty":true}` + "\n",
		},
		"dirty on Atelier OS": {
			info:     version.Info{Version: "v0.4.0", Commit: sha, Dirty: true},
			image:    "v0.2.1",
			ok:       true,
			want:     "Atelier server  v0.4.0\nCommit          " + sha + " (dirty)\nAtelier OS      v0.2.1\n",
			wantJSON: `{"atelier_version":"v0.4.0","commit":"` + sha + `","dirty":true,"os_image_version":"v0.2.1"}` + "\n",
		},
		"no vcs elsewhere": {
			info:     version.Info{Version: "v0.4.0"},
			want:     "Atelier server  v0.4.0\n",
			wantJSON: `{"atelier_version":"v0.4.0","dirty":false}` + "\n",
		},
	} {
		t.Run(name, func(t *testing.T) {
			noLocalServer(t)
			t.Setenv(client.ServerEnv, "")
			ts := testserver.StartWith(t, testserver.Options{
				Build:   func() version.Info { return tt.info },
				OSImage: func() (string, bool) { return tt.image, tt.ok },
				// Its tailnet callers are its owner's machines.
				Tailscale: func(context.Context) (tailscale.Status, error) {
					return tailscale.Status{
						BackendState: "Running",
						Self:         &tailscale.Node{ID: "nWS1", TailscaleIPs: []string{"100.64.0.1"}, UserID: 1},
						User:         map[string]tailscale.UserProfile{"1": {ID: 1, LoginName: "me@example.com"}},
					}, nil
				},
				WhoIs: func(context.Context, netip.Addr) (tailscale.WhoIs, error) {
					return tailscale.WhoIs{
						Node:        &tailscale.WhoIsNode{StableID: "nMAC", Name: "mac.example.ts.net.", User: 1},
						UserProfile: &tailscale.UserProfile{ID: 1, LoginName: "me@example.com"},
					}, nil
				},
			})
			unix := "unix://" + ts.Socket
			for _, c := range []struct {
				env  string
				args []string
			}{
				{"", []string{"-S", unix, "version"}},
				{"", []string{"version", "--server", unix}},
				{"", []string{"version", "-S", "http://" + ts.Tailnet}},
				{unix, []string{"version"}},
				{unix, []string{"version", "-S", ""}},
				{"unix:///nonexistent/server.sock", []string{"version", "-S", unix}},
			} {
				t.Setenv(client.ServerEnv, c.env)
				stdout, stderr, code := cli(t, "", c.args...)
				if code != 0 || stderr != "" || stdout != tt.want {
					t.Errorf("ATELIER_SERVER=%q atelier %s: exit %d, printed %q, %q; want %q", c.env, strings.Join(c.args, " "), code, stdout, stderr, tt.want)
				}
				args := append(c.args, "--json")
				stdout, stderr, code = cli(t, "", args...)
				if code != 0 || stderr != "" || stdout != tt.wantJSON {
					t.Errorf("ATELIER_SERVER=%q atelier %s: exit %d, printed %q, %q; want %q", c.env, strings.Join(args, " "), code, stdout, stderr, tt.wantJSON)
				}
			}
		})
	}
}

// TestVersionLocalOverridesAtelierServer: -S local reads this machine's
// versions, without asking the server $ATELIER_SERVER names.
func TestVersionLocalOverridesAtelierServer(t *testing.T) {
	fakeLocal(t, version.Info{Version: "v1.2.3", Commit: testSHA}, "", false)
	noLocalServer(t)
	ts := testserver.Start(t)
	t.Setenv(client.ServerEnv, "unix://"+ts.Socket)
	for _, args := range [][]string{{"-S", "local", "version"}, {"version", "--server=local", "--json"}} {
		stdout, stderr, code := cli(t, "", args...)
		if code != 0 || stderr != "" || !strings.Contains(stdout, "v1.2.3") || strings.Contains(stdout, "v0.4.0") {
			t.Errorf("atelier %s: exit %d, printed %q, %q; want this machine's v1.2.3", strings.Join(args, " "), code, stdout, stderr)
		}
	}
}

// TestVersionHostStatusFails: when the target's server answers
// server.status but host.status fails, atelier version prints nothing on
// stdout, not even the versions it did get, and reports host.status's
// error, with its exit code.
func TestVersionHostStatusFails(t *testing.T) {
	noLocalServer(t)
	t.Setenv(client.ServerEnv, "")
	ts := testserver.Start(t)
	if !ts.Registry().Remove("host.status") {
		t.Fatal("the test server has no host.status")
	}
	const message = "host.status is broken here"
	rpc.Register(ts.Registry(), rpc.Spec{Name: "host.status", Summary: "Fail.", Safety: rpc.ReadOnly},
		func(context.Context, struct{}) (host.Status, error) {
			return host.Status{}, rpc.Errorf(rpc.CodeNotSupported, message)
		})
	unix := "unix://" + ts.Socket
	want := exitCode(rpc.CodeNotSupported)

	stdout, stderr, code := cli(t, "", "-S", unix, "version")
	if code != want || stdout != "" || stderr != "atelier: not_supported: "+message+"\n" {
		t.Errorf("atelier version: exit %d, printed %q, %q; want not_supported, exit %d", code, stdout, stderr, want)
	}

	t.Setenv(client.ServerEnv, unix)
	stdout, stderr, code = cli(t, "", "version", "--json")
	var got struct {
		Error struct {
			Message string `json:"message"`
			Data    struct {
				Code string `json:"code"`
			} `json:"data"`
		} `json:"error"`
	}
	oneLine(t, stderr, &got)
	if code != want || stdout != "" || got.Error.Message != message || got.Error.Data.Code != "not_supported" {
		t.Errorf("atelier version --json: exit %d, printed %q, %q; want not_supported, exit %d", code, stdout, stderr, want)
	}
}

// TestVersionUnreachable: atelier version fails as other remote commands
// do, with an API error and its exit code, when the target's server can't
// be reached, and prints nothing on stdout.
func TestVersionUnreachable(t *testing.T) {
	noLocalServer(t)
	gone := "unix://" + filepath.Join(t.TempDir(), "server.sock")
	for name, c := range map[string]struct {
		env  string
		args []string
	}{
		"-S":             {"", []string{"-S", gone, "version"}},
		"ATELIER_SERVER": {gone, []string{"version"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(client.ServerEnv, c.env)
			stdout, stderr, code := cli(t, "", c.args...)
			if code != 7 || stdout != "" || !strings.HasPrefix(stderr, "atelier: unavailable: ") {
				t.Errorf("atelier %s: exit %d, printed %q, %q; want unavailable, exit 7", strings.Join(c.args, " "), code, stdout, stderr)
			}
			stdout, stderr, code = cli(t, "", append(c.args, "--json")...)
			var got struct {
				Error struct {
					Message string `json:"message"`
					Data    struct {
						Code string `json:"code"`
					} `json:"data"`
				} `json:"error"`
			}
			oneLine(t, stderr, &got)
			if code != 7 || stdout != "" || got.Error.Data.Code != "unavailable" || got.Error.Message == "" {
				t.Errorf("atelier %s --json: exit %d, printed %q, %q; want unavailable, exit 7", strings.Join(c.args, " "), code, stdout, stderr)
			}
		})
	}
	t.Run("timeout", func(t *testing.T) {
		t.Setenv(client.ServerEnv, "")
		stdout, stderr, code := cli(t, "", "version", "-S", gone, "--timeout", "-1s", "--json")
		if code != 2 || stdout != "" || !strings.Contains(stderr, `"bad_request"`) {
			t.Errorf("atelier version --timeout -1s: exit %d, printed %q, %q; want bad_request", code, stdout, stderr)
		}
	})
}

func TestBig(t *testing.T) {
	want := []string{
		"   ███  ████        ",
		"  █   █ █   █       ",
		"  █████ ████   ███  ",
		"  █   █ █   █       ",
		"  █   █ ████        ",
	}
	if diff := cmp.Diff(want, strings.Split(strings.TrimSuffix(big("AB-"), "\n"), "\n")); diff != "" {
		t.Errorf("big (-want +got):\n%s", diff)
	}
}
