package mactest

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
)

func encode(v any) string { b, _ := json.Marshal(v); return string(b) }
func sessionFixture(t *testing.T) *pullTest {
	t.Helper()
	f := pullFixture(t)
	for _, name := range vmNames {
		b, err := os.ReadFile(filepath.Join(f.root, "payload", name))
		if err != nil {
			t.Fatal(err)
		}
		write(t, filepath.Join(f.dest, name), string(b))
	}
	b, _ := os.ReadFile(filepath.Join(f.root, "payload/manifest.json"))
	write(t, filepath.Join(f.root, filepath.Base(f.dest)+".json"), string(b))
	write(t, f.policyFile, encode(policy{HostID: f.id, Base: filepath.Base(f.dest), SessionImage: f.image}))
	if err := os.Mkdir(filepath.Join(f.home, "atelier-mac-test/evidence"), 0700); err != nil {
		t.Fatal(err)
	}
	return f
}

func TestSelectLiveMac(t *testing.T) {
	f := sessionFixture(t)
	// Only the relay is simulated. Exercise the actual local RPC and preflight.
	rpc.Register(f.reg, rpc.Spec{Name: "host.list", Safety: rpc.ReadOnly, Summary: "Fixture inventory."}, func(context.Context, struct{}) (fleet.Inventory, error) {
		var inv fleet.Inventory
		for _, name := range []string{"down", "replaced", "busy", "idle"} {
			m := fleet.ListEntry{Host: name, NodeID: "n" + name, HostID: "id" + name, Status: fleet.Online}
			if name == "down" {
				m.Status = fleet.Offline
			}
			inv.Hosts = append(inv.Hosts, fleet.Snapshot{ListEntry: m})
		}
		return inv, nil
	})
	rpc.Register(f.reg, rpc.Spec{Name: "host.call", Safety: rpc.Mutating, Summary: "Fixture relay."}, func(_ context.Context, p fleet.CallParams) (readiness, error) {
		if len(p.Hosts) != 1 || p.Method != "mac_test.ready" {
			t.Error("unexpected dispatch")
			return readiness{}, nil
		}
		n := p.Hosts[0]
		r := readiness{HostID: "id" + n, Slots: 1, Image: f.image}
		switch n {
		case "down":
			t.Error("contacted offline peer")
		case "replaced":
			r.HostID = "other"
		case "busy":
			r.Busy = true
			r.Slots = 0
			r.Reason = slotBusy
		}
		return r, nil
	})
	check := func(name, want string) {
		t.Helper()
		raw, err := testclient.Call(t, f.c, "mac_test.select", encode(target{Host: name}))
		var got selection
		if err != nil || json.Unmarshal(raw, &got) != nil || len(got.Checked) == 0 || want == "" && got.Selected != nil || want != "" && (got.Selected == nil || got.Selected.Host != want) {
			t.Fatalf("%s: %s %v", name, raw, err)
		}
	}
	check("", "@self")
	check("idle", "idle")
	for _, name := range []string{"busy", "down", "replaced", "unknown"} {
		check(name, "")
	}
	write(t, f.policyFile, encode(policy{HostID: f.id, Base: "golden", Image: f.image}))
	check("@self", "")
	check("", "idle")
	if !absent(f.workspace) || !absent(filepath.Join(f.root, "calls")) {
		t.Fatal("selection mutated state")
	}
}

func TestSessionStorage(t *testing.T) {
	for _, name := range []string{".tart", ".tart/vms"} {
		for _, mode := range []string{"symlink", "writable"} {
			t.Run(name+"/"+mode, func(t *testing.T) {
				f := sessionFixture(t)
				path := filepath.Join(f.home, name)
				if mode == "symlink" {
					if os.Rename(path, path+"-real") != nil || os.Symlink(path+"-real", path) != nil {
						t.Fatal("fixture")
					}
				} else if err := os.Chmod(path, 0770); err != nil {
					t.Fatal(err)
				}
				raw, e := testclient.Call(t, f.c, "mac_test.ready", "{}")
				var st readiness
				if e != nil || json.Unmarshal(raw, &st) != nil || st.Slots != 0 || !strings.Contains(st.Reason, "owner-controlled") {
					t.Fatalf("unsafe storage: %s %v", raw, e)
				}
			})
		}
	}
}

func TestSessionManifestPermissions(t *testing.T) {
	f := sessionFixture(t)
	path := filepath.Join(f.root, filepath.Base(f.dest)+".json")
	for _, mode := range []os.FileMode{0644, 0660, 0600} {
		if err := os.Chmod(path, mode); err != nil {
			t.Fatal(err)
		}
		raw, err := testclient.Call(t, f.c, "mac_test.ready", "{}")
		var st readiness
		if err != nil || json.Unmarshal(raw, &st) != nil || (st.Slots == 1) != (mode == 0600) {
			t.Errorf("mode %04o: %s %v", mode, raw, err)
		}
	}
}

func TestSessionExchangePermissions(t *testing.T) {
	for _, name := range []string{".", "apps", "evidence"} {
		t.Run(name, func(t *testing.T) {
			f := sessionFixture(t)
			path := filepath.Join(f.home, "atelier-mac-test", name)
			for _, mode := range []os.FileMode{0500, 0600, 0750, 0700} {
				if err := os.Chmod(path, mode); err != nil {
					t.Fatal(err)
				}
				raw, err := testclient.Call(t, f.c, "mac_test.ready", "{}")
				var st readiness
				if err != nil || json.Unmarshal(raw, &st) != nil {
					t.Fatalf("mac_test.ready: %s %v", raw, err)
				}
				if mode == 0700 {
					if st.Slots != 1 {
						t.Errorf("restored mode 0700: %s", raw)
					}
				} else if st.Slots != 0 || !strings.Contains(st.Reason, "0700") {
					t.Errorf("mode %04o: %s", mode, raw)
				}
			}
		})
	}
}
