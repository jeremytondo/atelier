package host

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"testing"

	"github.com/google/go-cmp/cmp"

	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
)

func TestLoadOrCreateID(t *testing.T) {
	path := filepath.Join(t.TempDir(), "state", "atelier", "host_id")
	id, err := LoadOrCreateID(path)
	if err != nil {
		t.Fatal(err)
	}
	if !uuidPattern.MatchString(id) {
		t.Fatalf("host ID %q isn't a UUID", id)
	}
	info, err := os.Stat(filepath.Dir(path))
	if err != nil {
		t.Fatal(err)
	}
	if mode := info.Mode().Perm(); mode != 0o700 {
		t.Errorf("state directory mode = %o, want 700", mode)
	}
	again, err := LoadOrCreateID(path)
	if err != nil {
		t.Fatal(err)
	}
	if again != id {
		t.Errorf("second load = %q, want the persisted %q", again, id)
	}
	entries, _ := os.ReadDir(filepath.Dir(path))
	if len(entries) != 1 {
		t.Errorf("state directory holds %d entries, want only host_id", len(entries))
	}
}

func TestLoadOrCreateIDRejectsGarbage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "host_id")
	if err := os.WriteFile(path, []byte("not a uuid\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if id, err := LoadOrCreateID(path); err == nil {
		t.Fatalf("LoadOrCreateID = %q, want an error", id)
	}
}

func TestNewUUID(t *testing.T) {
	a, b := NewUUID(), NewUUID()
	if !uuidPattern.MatchString(a) || a[14] != '4' {
		t.Errorf("NewUUID() = %q, want a version 4 UUID", a)
	}
	if a == b {
		t.Error("two UUIDs are equal")
	}
}

func TestDefaultIDPath(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("XDG_STATE_HOME", "")
	got, err := DefaultIDPath()
	if err != nil {
		t.Fatal(err)
	}
	want := filepath.Join(home, ".local", "state", "atelier", "host_id")
	if runtime.GOOS == "darwin" {
		want = filepath.Join(home, "Library", "Application Support", "Atelier", "host_id")
	}
	if got != want {
		t.Errorf("DefaultIDPath() = %q, want %q", got, want)
	}
}

func fakeProbes(ts func(context.Context) (tailscale.Status, error)) Probes {
	return Probes{
		Hostname:  func() (string, error) { return "ws1", nil },
		VM:        func(context.Context) bool { return true },
		OSImage:   func() (string, bool) { return "v0.2.1", true },
		Tailscale: ts,
		Version:   func() string { return "v1.2.3" },
	}
}

func TestStatus(t *testing.T) {
	running := func(context.Context) (tailscale.Status, error) {
		return tailscale.Status{
			BackendState: "Running",
			Self:         &tailscale.Node{DNSName: "ws1.example.ts.net.", UserID: 1},
			User:         map[string]tailscale.UserProfile{"1": {ID: 1, LoginName: "me@example.com"}},
		}, nil
	}
	h := New("4362a220-0000-4000-8000-000000000000", fakeProbes(running))
	got := h.Status(context.Background())
	want := Status{
		HostID:         "4362a220-0000-4000-8000-000000000000",
		Hostname:       "ws1",
		OS:             runtime.GOOS,
		Arch:           runtime.GOARCH,
		VM:             true,
		Role:           role(runtime.GOOS, true),
		AtelierVersion: "v1.2.3",
		OSImageVersion: "v0.2.1",
		Tailscale:      TailscaleStatus{State: "running", DNSName: "ws1.example.ts.net", Owner: "me@example.com"},
	}
	if diff := cmp.Diff(want, got); diff != "" {
		t.Errorf("Status (-want +got):\n%s", diff)
	}
}

func TestTailscaleStates(t *testing.T) {
	for name, tt := range map[string]struct {
		status tailscale.Status
		err    error
		want   string
	}{
		"needs login":   {status: tailscale.Status{BackendState: "NeedsLogin"}, want: "needs_login"},
		"no state":      {want: "no_state"},
		"not installed": {err: fmt.Errorf("tailscale status --json: %w", exec.ErrNotFound), want: "not_installed"},
		"failing":       {err: errors.New("tailscaled isn't running"), want: "unavailable"},
	} {
		t.Run(name, func(t *testing.T) {
			h := New("id", fakeProbes(func(context.Context) (tailscale.Status, error) { return tt.status, tt.err }))
			if got := h.Status(context.Background()).Tailscale.State; got != tt.want {
				t.Errorf("tailscale state = %q, want %q", got, tt.want)
			}
		})
	}
}

func TestRole(t *testing.T) {
	for _, tt := range []struct {
		goos string
		vm   bool
		want string
	}{
		{"darwin", false, "mac"},
		{"linux", true, "vm"},
		{"linux", false, "workstation"},
	} {
		if got := role(tt.goos, tt.vm); got != tt.want {
			t.Errorf("role(%q, %v) = %q, want %q", tt.goos, tt.vm, got, tt.want)
		}
	}
}

func TestTailnetOwner(t *testing.T) {
	owned := tailscale.Status{
		BackendState: "Running",
		Self:         &tailscale.Node{UserID: 1},
		User:         map[string]tailscale.UserProfile{"1": {ID: 1, LoginName: "me@example.com"}},
	}
	for name, tt := range map[string]struct {
		status tailscale.Status
		err    error
	}{
		"failing":     {err: errors.New("tailscaled isn't running")},
		"not running": {status: tailscale.Status{BackendState: "Stopped", Self: owned.Self, User: owned.User}},
		"tagged":      {status: tailscale.Status{BackendState: "Running", Self: &tailscale.Node{UserID: 2}, User: map[string]tailscale.UserProfile{"2": {ID: 2, LoginName: "tagged-devices"}}}},
	} {
		t.Run(name, func(t *testing.T) {
			h := New("id", fakeProbes(func(context.Context) (tailscale.Status, error) { return tt.status, tt.err }))
			if owner, err := h.TailnetOwner(context.Background()); err == nil {
				t.Errorf("TailnetOwner() = %q, want an error", owner)
			}
		})
	}

	t.Run("cached", func(t *testing.T) {
		calls := 0
		h := New("id", fakeProbes(func(context.Context) (tailscale.Status, error) {
			calls++
			return owned, nil
		}))
		for range 2 {
			if owner, err := h.TailnetOwner(context.Background()); err != nil || owner != "me@example.com" {
				t.Fatalf("TailnetOwner() = %q, %v", owner, err)
			}
		}
		if calls != 1 {
			t.Errorf("tailscale was read %d times, want once", calls)
		}
	})
}
