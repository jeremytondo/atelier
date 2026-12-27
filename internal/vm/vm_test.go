package vm

import (
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

// fakeTart keeps each VM's state in a file. run stays up until it is stopped,
// as Tart does.
const fakeTart = `#!/bin/sh
set -eu
[ "$TART_HOME" = "$HOME" ] && [ "$TART_NO_AUTO_PRUNE" = 1 ]
s="$TART_HOME/fake"; mkdir -p "$s/local" "$s/oci"
echo "$*" >> "$TART_HOME/calls"
[ ! -e "$TART_HOME/fail-$1" ] || { echo "injected $1 failure" >&2; exit 1; }
case "$1" in
list)
  sep=""; printf '['
  for f in "$s"/local/*; do [ -e "$f" ] || continue
    printf '%s{"Name":"%s","Source":"local","State":"%s"}' "$sep" "${f##*/}" "$(cat "$f")"; sep=,; done
  for f in "$s"/oci/*; do [ -e "$f" ] || continue
    printf '%s{"Name":"%s","Source":"OCI","State":"stopped"}' "$sep" "$(cat "$f")"; sep=,; done
  printf ']' ;;
pull) echo "$2" > "$s/oci/${2##*:}" ;;
clone)
  case "$2" in ghcr.io/*) [ -e "$s/oci/${2##*:}" ] ;; *) [ -e "$s/local/$2" ] ;; esac
  [ ! -e "$s/local/$3" ]; printf stopped > "$s/local/$3" ;;
set) ;;
run)
  for name; do :; done
  printf running > "$s/local/$name"
  while [ "$(cat "$s/local/$name" 2>/dev/null)" = running ]; do sleep 0.02; done ;;
ip) [ "$(cat "$s/local/$2")" = running ]; echo "$TART_HOME/fake/local" ;;
stop) printf stopped > "$s/local/$2" ;;
delete) case "$2" in ghcr.io/*) rm "$s/oci/${2##*:}" ;; *) rm "$s/local/$2" ;; esac ;;
esac
`

type fakeGuest struct{ m *manager }

func (g fakeGuest) run(_ context.Context, c command) (output, error) {
	switch c.argv[0] {
	case "/usr/bin/sw_vers":
		return output{stdout: []byte("27.3\n")}, nil
	case "/usr/bin/sudo":
		// Shut every guest down. Tests that care have just one.
		files, _ := filepath.Glob(filepath.Join(g.m.home, "fake/local/*"))
		for _, f := range files {
			os.WriteFile(f, []byte("stopped"), 0o600)
		}
	}
	return output{}, nil
}

type fixture struct {
	*manager
	*testing.T
	srv *testserver.Server
}

func setup(t *testing.T) fixture {
	t.Helper()
	m := &manager{home: t.TempDir(), supported: true, now: time.Now, bootLimit: 20 * time.Second, poll: 20 * time.Millisecond,
		memory: func() int { return 16384 }, space: func(string) uint64 { return 100 << 30 }}
	m.tart = filepath.Join(t.TempDir(), "tart")
	m.connect = func(string) guest { return fakeGuest{m} }
	m.dial = func(context.Context, string) (net.Conn, error) { return nil, errors.New("no screen") }
	if err := os.WriteFile(m.tart, []byte(fakeTart), 0o700); err != nil {
		t.Fatal(err)
	}
	srv := testserver.Start(t)
	m.register(srv.Server)
	t.Cleanup(func() {
		// Ends the fake guests that a test left running.
		os.RemoveAll(filepath.Join(m.home, "fake"))
	})
	return fixture{m, t, srv}
}

func (f fixture) call(method string, params, result any) error {
	f.Helper()
	raw, err := json.Marshal(params)
	if err != nil {
		f.Fatal(err)
	}
	ctx := rpc.WithClientRevision(f.Context(), []string{strconv.Itoa(rpc.APIRevision)})
	reply, err := f.srv.Registry().Call(ctx, method, raw)
	if err == nil && result != nil {
		if err := json.Unmarshal(reply, result); err != nil {
			f.Fatal(err)
		}
	}
	return err
}

// finish starts a job and waits for its end.
func (f fixture) finish(method string, params any) job.Snapshot {
	f.Helper()
	var s job.Snapshot
	if err := f.call(method, params, &s); err != nil {
		f.Fatalf("%s: %v", method, err)
	}
	s, err := f.srv.Jobs().Await(f.Context(), s.JobID, 20*time.Second)
	if err != nil || !s.Done() {
		f.Fatalf("%s: %+v %v", method, s, err)
	}
	return s
}

func (f fixture) must(method string, params any) {
	f.Helper()
	if s := f.finish(method, params); s.State != job.Succeeded {
		f.Fatalf("%s: %+v", method, s.Error)
	}
}

func (f fixture) refuse(method string, params any, code rpc.ErrorCode, want string) {
	f.Helper()
	err := f.call(method, params, nil)
	if err == nil || rpc.AsError(err).Data.Code != code || !strings.Contains(err.Error(), want) {
		f.Fatalf("%s: got %v, want %s %q", method, err, code, want)
	}
}

func (f fixture) listed() listing {
	f.Helper()
	var l listing
	if err := f.call("vm.list", struct{}{}, &l); err != nil {
		f.Fatal(err)
	}
	return l
}

func (f fixture) calls(prefix string) (n int) {
	data, _ := os.ReadFile(filepath.Join(f.home, "calls"))
	for line := range strings.Lines(string(data)) {
		if strings.HasPrefix(line, prefix) {
			n++
		}
	}
	return n
}

func TestLifecycle(t *testing.T) {
	f := setup(t)
	f.must("vm.create", createParams{Name: "one", MacOS: "27.3", Network: offline})
	l := f.listed()
	if len(l.VMs) != 1 || l.VMs[0].State != running || l.VMs[0].MacOS != "27.3" || l.Slots != 1 || len(l.Images) != 1 || l.Images[0].MacOS != "27.3" {
		t.Fatalf("after create: %+v", l)
	}
	if f.calls("run --no-graphics --no-audio --no-clipboard --net-host one") != 1 {
		t.Fatal("offline VM did not get a host-only network")
	}
	f.refuse("vm.create", createParams{Name: "one", MacOS: "27.3"}, rpc.CodeRefused, "exists")
	f.refuse("vm.start", nameParams{"one"}, rpc.CodeRefused, "already running")

	// A save restarts the VM. The image then works without a download.
	f.must("vm.save", saveParams{"one", "ready"})
	f.refuse("vm.save", saveParams{"one", "ready"}, rpc.CodeRefused, "exists")
	f.must("vm.create", createParams{Name: "two", Image: "ready"})
	if l = f.listed(); l.Slots != 0 || len(l.VMs) != 2 || l.VMs[0].State != running || f.calls("pull") != 1 {
		t.Fatalf("after save: %+v", l)
	}
	f.refuse("vm.create", createParams{MacOS: "27.3"}, rpc.CodeUnavailable, "one, two")

	if err := f.call("vm.delete", nameParams{"two"}, nil); err != nil {
		t.Fatal(err)
	}
	f.must("vm.stop", nameParams{"one"})
	f.refuse("vm.exec", execParams{VM: "one", Argv: []string{"true"}}, rpc.CodeUnavailable, "vm.start")
	f.must("vm.start", nameParams{"one"})
	if err := f.call("vm.delete", nameParams{"one"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.call("vm.delete_image", imageParams{Image: "ready"}, nil); err != nil {
		t.Fatal(err)
	}
	if err := f.call("vm.delete_image", imageParams{MacOS: "27.3"}, nil); err != nil {
		t.Fatal(err)
	}
	if l = f.listed(); len(l.VMs)+len(l.Images) != 0 || l.Slots != maxRunning {
		t.Fatalf("after deletion: %+v", l)
	}
}

func TestFailedCreateLeavesNothing(t *testing.T) {
	for _, step := range []string{"pull", "clone", "set", "run"} {
		t.Run(step, func(t *testing.T) {
			f := setup(t)
			if err := os.WriteFile(filepath.Join(f.home, "fail-"+step), nil, 0o600); err != nil {
				t.Fatal(err)
			}
			s := f.finish("vm.create", createParams{Name: "one", MacOS: "27.3"})
			if s.State != job.Failed {
				t.Fatalf("job %s", s.State)
			}
			if step == "pull" && !strings.HasSuffix(s.Error.Message, "published: exit status 1: injected pull failure") {
				t.Fatal(s.Error.Message)
			}
			if step == "run" && !strings.Contains(s.Error.Message, "injected run failure") {
				t.Fatalf("Tart's own reason is missing: %s", s.Error.Message)
			}
			if l := f.listed(); len(l.VMs) != 0 || l.Slots != maxRunning {
				t.Fatalf("left %+v", l)
			}
		})
	}
}

func TestCancelledCreateLeavesNothing(t *testing.T) {
	f := setup(t)
	f.connect = func(string) guest { return deafGuest{} }
	var s job.Snapshot
	if err := f.call("vm.create", createParams{Name: "one", MacOS: "27.3"}, &s); err != nil {
		t.Fatal(err)
	}
	for f.calls("run") == 0 {
		time.Sleep(10 * time.Millisecond)
	}
	if s, err := f.srv.Jobs().Cancel(t.Context(), s.JobID, 10*time.Second); err != nil || s.State != job.Canceled {
		t.Fatalf("%+v %v", s, err)
	}
	if l := f.listed(); len(l.VMs) != 0 || l.Slots != maxRunning {
		t.Fatalf("left %+v", l)
	}
}

func TestCreateKeepsUnrecordedVM(t *testing.T) {
	f := setup(t)
	f.must("vm.create", createParams{Name: "one", MacOS: "27.3"})
	if err := os.Remove(f.recordPath("one")); err != nil {
		t.Fatal(err)
	}
	f.refuse("vm.create", createParams{Name: "one", MacOS: "27.3"}, rpc.CodeRefused, "exists")
	if data, err := os.ReadFile(filepath.Join(f.home, "fake/local/one")); err != nil || string(data) != "running" {
		t.Fatalf("the existing VM was touched: %q %v", data, err)
	}
}

func TestFailedBootEndsTart(t *testing.T) {
	f := setup(t)
	f.must("vm.create", createParams{Name: "one", MacOS: "27.3"})
	f.must("vm.stop", nameParams{"one"})
	f.connect = func(string) guest { return deafGuest{} }
	// As when Tart hasn't registered the VM yet.
	if err := os.WriteFile(filepath.Join(f.home, "fail-stop"), nil, 0o600); err != nil {
		t.Fatal(err)
	}
	f.bootLimit = 300 * time.Millisecond
	// The job only ends once the process has.
	if s := f.finish("vm.start", nameParams{"one"}); s.State != job.Failed {
		t.Fatalf("job %s", s.State)
	}
	runs := f.calls("run")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := f.boot(ctx, nil, VM{Name: "one"}); !errors.Is(err, context.Canceled) || f.calls("run") != runs {
		t.Fatalf("a cancelled boot started Tart: %v", err)
	}
}

type deafGuest struct{}

func (deafGuest) run(context.Context, command) (output, error) { return output{}, errors.New("no") }

func TestAdmission(t *testing.T) {
	f := setup(t)
	bad := func(p createParams, code rpc.ErrorCode, want string) {
		t.Helper()
		f.refuse("vm.create", p, code, want)
	}
	bad(createParams{}, rpc.CodeBadRequest, "either")
	bad(createParams{MacOS: "27.3", Image: "x"}, rpc.CodeBadRequest, "either")
	bad(createParams{MacOS: "14.1"}, rpc.CodeBadRequest, "15, 26 or 27")
	bad(createParams{MacOS: "27.3@sha256:0"}, rpc.CodeBadRequest, "15, 26 or 27")
	bad(createParams{Image: "missing"}, rpc.CodeNotFound, "missing")
	bad(createParams{MacOS: "27.3", Name: "image-x"}, rpc.CodeBadRequest, "image-")
	bad(createParams{MacOS: "27.3", Name: "../x"}, rpc.CodeBadRequest, "letters")
	bad(createParams{MacOS: "27.3", Lifetime: "200h"}, rpc.CodeBadRequest, "168h")
	bad(createParams{MacOS: "27.3", MemoryMB: 13000}, rpc.CodeUnavailable, "12288 MiB")
	f.refuse("vm.delete", nameParams{"../records"}, rpc.CodeBadRequest, "not a VM name")
	f.refuse("vm.delete", nameParams{"other"}, rpc.CodeNotFound, "other")
	f.refuse("vm.delete_image", imageParams{Image: "../x"}, rpc.CodeBadRequest, "not an image")

	// A clone needs far less room than a download.
	f.space = func(string) uint64 { return 20 << 30 }
	if s := f.finish("vm.create", createParams{MacOS: "27.3"}); s.State != job.Failed || !strings.Contains(s.Error.Message, "45 GiB") {
		t.Fatalf("download without room: %+v", s)
	}
	f.space = func(string) uint64 { return 100 << 30 }
	f.must("vm.create", createParams{Name: "one", MacOS: "27.3"})
	f.space = func(string) uint64 { return 20 << 30 }
	f.must("vm.create", createParams{Name: "two", MacOS: "27.3"})
}

func TestSweep(t *testing.T) {
	f := setup(t)
	f.must("vm.create", createParams{Name: "kept", MacOS: "27.3"})
	f.must("vm.create", createParams{Name: "old", MacOS: "27.3", Lifetime: "1h"})
	// What a server that died mid-create leaves behind.
	if err := f.save("partial", VM{Name: "partial", State: creating, ExpiresAt: time.Now().Add(time.Hour)}); err != nil {
		t.Fatal(err)
	}
	// Something Atelier has no record of.
	if err := os.WriteFile(filepath.Join(f.home, "fake/local/stranger"), []byte("stopped"), 0o600); err != nil {
		t.Fatal(err)
	}
	f.now = func() time.Time { return time.Now().Add(2 * time.Hour) }
	release, err := f.claim("old", "saving")
	if err != nil {
		t.Fatal(err)
	}
	f.sweep(t.Context())
	if l := f.listed(); len(l.VMs) != 2 {
		t.Fatalf("a busy VM must survive and a partial one must not: %+v", l)
	}
	release()
	f.sweep(t.Context())
	l := f.listed()
	if len(l.VMs) != 1 || l.VMs[0].Name != "kept" || l.VMs[0].State != running {
		t.Fatalf("after expiry: %+v", l)
	}
	if _, err := os.Stat(filepath.Join(f.home, "fake/local/stranger")); err != nil {
		t.Fatal("deleted a VM that Atelier didn't create")
	}
	var v VM
	if err := f.call("vm.extend", extendParams{"kept", "72h"}, &v); err != nil || v.ExpiresAt.Before(f.now().Add(71*time.Hour)) {
		t.Fatalf("%+v %v", v, err)
	}
}

func TestPrune(t *testing.T) {
	f := setup(t)
	start := time.Now()
	at := func(days int) { f.now = func() time.Time { return start.AddDate(0, 0, days) } }
	images := func() (names []string) {
		t.Helper()
		for _, i := range f.listed().Images {
			names = append(names, i.Name+i.MacOS)
		}
		slices.Sort(names)
		return names
	}
	f.must("vm.create", createParams{Name: "one", MacOS: "27.3"})
	f.must("vm.save", saveParams{"one", "used"})
	f.must("vm.save", saveParams{"one", "unused"})
	// One that Atelier has never seen used, as after its notes are lost.
	if err := os.WriteFile(filepath.Join(f.home, "fake/oci/26.6"), []byte("ghcr.io/cirruslabs/macos-tahoe-vanilla:26.6"), 0o600); err != nil {
		t.Fatal(err)
	}
	at(10)
	f.must("vm.create", createParams{Name: "two", Image: "used"})
	if !f.prune(t.Context()) || len(images()) != 4 {
		t.Fatalf("pruned too early: %v", images())
	}
	at(15)
	release, err := f.hold("image-unused")
	if err != nil {
		t.Fatal(err)
	}
	f.refuse("vm.delete_image", imageParams{Image: "unused"}, rpc.CodeUnavailable, "being created from unused")
	if !f.prune(t.Context()) || !slices.Contains(images(), "unused") {
		t.Fatal("deleted an image that a VM is being created from")
	}
	release()
	if release, err = f.claim("image-used", "deleting"); err != nil {
		t.Fatal(err)
	}
	f.refuse("vm.create", createParams{Name: "three", Image: "used"}, rpc.CodeUnavailable, "deleting")
	release()
	if !f.prune(t.Context()) || !slices.Equal(images(), []string{"26.6", "used"}) {
		t.Fatalf("after 15 days: %v", images())
	}
	if l := f.listed(); len(l.VMs) != 2 || l.VMs[0].State != running {
		t.Fatalf("VMs must outlive their image: %+v", l)
	}
	at(25)
	if !f.prune(t.Context()) || len(images()) != 0 {
		t.Fatalf("after 25 days: %v", images())
	}
}

// A second manager stands in for a restarted server.
func TestRestartFindsRunningVM(t *testing.T) {
	f := setup(t)
	f.must("vm.create", createParams{Name: "one", MacOS: "27.3"})
	next := &manager{home: f.home, tart: f.tart, supported: true, now: time.Now, log: f.log, busy: map[string]string{}, sources: map[string]int{}, booting: map[string]VM{}, screens: map[string]*screen{}}
	next.sweep(t.Context())
	v, err := next.get(t.Context(), "one")
	if err != nil || v.State != running {
		t.Fatalf("%+v %v", v, err)
	}
	if err := next.delete(t.Context(), "one"); err != nil || slices.ContainsFunc(f.listed().VMs, func(v VM) bool { return v.Name == "one" }) {
		t.Fatal("not deleted", err)
	}
}
