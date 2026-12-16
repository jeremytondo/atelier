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
	"github.com/jeremytondo/atelier/internal/macapp"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/serviceapi"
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
		info  version.Info
		image string
		ok    bool
	}{
		"stamped clean on Atelier OS": {
			info:  version.Info{Version: "v1.2.3", Commit: sha, Dirty: false},
			image: "v0.2.1",
			ok:    true,
		},
		"stamped dirty elsewhere": {
			info: version.Info{Version: "v1.2.3", Commit: sha, Dirty: true},
		},
		"stamped no vcs on Atelier OS": {
			info:  version.Info{Version: "v1.2.3"},
			image: "v0.2.1",
			ok:    true,
		},
		"Atelier OS without an IMAGE_VERSION": {
			info:  version.Info{Version: "v1.2.3", Commit: sha},
			image: "",
			ok:    true,
		},
		"stamped no vcs elsewhere": {
			info: version.Info{Version: "v1.2.3"},
		},
		"devel dirty elsewhere": {
			info: version.Info{Version: "devel-" + sha + "-dirty", Commit: sha, Dirty: true},
		},
	} {
		for _, env := range []*string{nil, ptr("")} {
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
				for _, args := range [][]string{{"version"}, {"--host", "@self", "version"}} {
					stdout, stderr, code := cli(t, "", args...)
					first, _, _ := strings.Cut(stdout, "\n")
					if code != 7 || stderr != "" || strings.Join(strings.Fields(first), " ") != "Atelier CLI "+tt.info.Version || !strings.Contains(stdout, "unavailable") || !strings.Contains(stdout, tt.image) {
						t.Errorf("atelier %v: exit %d, printed %q, %q", args, code, stdout, stderr)
					}
					stdout, stderr, code = cli(t, "", append(args, "--json")...)
					var v versions
					oneHost(t, stdout, &v)
					if code != 7 || stderr != "" || v.Target != "local" || v.Server != nil || v.ServerError == "" ||
						v.AtelierVersion != tt.info.Version || v.Commit != tt.info.Commit || v.Dirty != tt.info.Dirty || v.OSImageVersion != tt.image {
						t.Errorf("atelier %v --json: exit %d, printed %q, %q", args, code, stdout, stderr)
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
		info  version.Info
		image string
		ok    bool
	}{
		"clean on Atelier OS": {
			info:  version.Info{Version: "v0.4.0", Commit: sha},
			image: "v0.2.1",
			ok:    true,
		},
		"dirty elsewhere": {
			info: version.Info{Version: "devel-" + sha + "-dirty", Commit: sha, Dirty: true},
		},
		"dirty on Atelier OS": {
			info:  version.Info{Version: "v0.4.0", Commit: sha, Dirty: true},
			image: "v0.2.1",
			ok:    true,
		},
		"no vcs elsewhere": {
			info: version.Info{Version: "v0.4.0"},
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
			versionFixture(t, ts, tt.info.Version)
			unix := "unix://" + ts.Socket
			for _, c := range []struct {
				env  string
				args []string
			}{
				{"", []string{"--endpoint", unix, "version"}},
				{"", []string{"version", "--endpoint", unix}},
				{"", []string{"version", "--endpoint", "http://" + ts.Tailnet}},
			} {
				t.Setenv(client.ServerEnv, c.env)
				stdout, stderr, code := cli(t, "", c.args...)
				if code != 0 || stderr != "" || !strings.Contains(stdout, "ws1") || !strings.Contains(stdout, "Atelier CLI") || !strings.Contains(stdout, "v9.9.9") || !strings.Contains(stdout, "Atelier server") || !strings.Contains(stdout, tt.info.Version) {
					t.Errorf("atelier %v: exit %d, printed %q, %q", c.args, code, stdout, stderr)
				}
				stdout, stderr, code = cli(t, "", append(c.args, "--json")...)
				var v versions
				oneHost(t, stdout, &v)
				target := unix
				if strings.Contains(strings.Join(c.args, " "), "http://") {
					target = "http://" + ts.Tailnet
				}
				if code != 0 || stderr != "" || v.Target != target || v.Hostname != "ws1" || v.HostID == "" ||
					v.AtelierVersion != "v9.9.9" || v.Commit != "local" || v.OSImageVersion != tt.image || v.Server == nil ||
					v.Server.AtelierVersion != tt.info.Version || v.Server.Commit != tt.info.Commit || v.Server.Dirty == nil || *v.Server.Dirty != tt.info.Dirty || v.Server.Compatibility != "compatible" {
					t.Errorf("atelier %v --json: exit %d, printed %q, %q", c.args, code, stdout, stderr)
				}
			}
		})
	}
}

// TestVersionLocalOverridesAtelierServer: --host @self reads this machine's
// versions, without asking the server $ATELIER_SERVER names.
func TestVersionLocalOverridesAtelierServer(t *testing.T) {
	fakeLocal(t, version.Info{Version: "v1.2.3", Commit: testSHA}, "", false)
	noLocalServer(t)
	ts := testserver.Start(t)
	t.Setenv(client.ServerEnv, "unix://"+ts.Socket)
	for _, args := range [][]string{{"--host", "@self", "version"}, {"version", "--host=@self", "--json"}} {
		stdout, stderr, code := cli(t, "", args...)
		if code != 2 || !strings.Contains(stderr, "ATELIER_SERVER") || stdout != "" {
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
	versionFixture(t, ts, "v0.4.0")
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

	stdout, stderr, code := cli(t, "", "--endpoint", unix, "version")
	if code != want || !strings.Contains(stdout, message) || stderr != "" {
		t.Errorf("atelier version: exit %d, printed %q, %q; want not_supported, exit %d", code, stdout, stderr, want)
	}

	stdout, stderr, code = cli(t, "", "--endpoint", unix, "version", "--json")
	var got struct {
		Error struct {
			Message string `json:"message"`
			Data    struct {
				Code string `json:"code"`
			} `json:"data"`
		} `json:"error"`
	}
	oneHost(t, stdout, &got)
	if code != want || stderr != "" || got.Error.Message != message || got.Error.Data.Code != "not_supported" {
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
		"--endpoint": {"", []string{"--endpoint", gone, "version"}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Setenv(client.ServerEnv, c.env)
			stdout, stderr, code := cli(t, "", c.args...)
			if code != 7 || stderr != "" || !strings.Contains(stdout, "unavailable") {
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
			oneHost(t, stdout, &got)
			if code != 7 || stderr != "" || got.Error.Data.Code != "unavailable" || got.Error.Message == "" {
				t.Errorf("atelier %s --json: exit %d, printed %q, %q; want unavailable, exit 7", strings.Join(c.args, " "), code, stdout, stderr)
			}
		})
	}
	t.Run("timeout", func(t *testing.T) {
		t.Setenv(client.ServerEnv, "")
		stdout, stderr, code := cli(t, "", "version", "--endpoint", gone, "--request-timeout", "-1s", "--json")
		if code != 2 || stdout != "" || !strings.Contains(stderr, `"bad_request"`) {
			t.Errorf("atelier version --request-timeout -1s: exit %d, printed %q, %q; want bad_request", code, stdout, stderr)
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

func versionFixture(t *testing.T, ts *testserver.Server, build string) {
	t.Helper()
	rpc.Register(ts.Registry(), rpc.Spec{Name: "atelier.version", Summary: "Fixture", Safety: rpc.ReadOnly}, func(context.Context, struct{}) (serviceapi.AtelierVersion, error) {
		v := serviceapi.AtelierVersion{Core: serviceapi.Versions{Installed: build, Running: build, Channel: "stable"}}
		if testRole() == "mac" {
			v.Mac = &macapp.Versions{State: "not_running"}
		}
		return v, nil
	})
}
