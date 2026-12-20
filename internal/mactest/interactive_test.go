package mactest

import (
	"bytes"
	"context"
	"encoding/json"
	"image/png"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/client"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
)

func waitReady(t *testing.T, c *client.Client, ref sessionRef, next int) result {
	t.Helper()
	var r result
	testutil.WaitFor(t, 20*time.Second, func() bool {
		raw, err := testclient.Call(t, c, "job.get", encode(job.GetParams{JobID: ref.SessionID}))
		var snap job.Snapshot
		r = result{}
		if err != nil || json.Unmarshal(raw, &snap) != nil || snap.HostID != ref.HostID || snap.Done() || json.Unmarshal(snap.Result, &r) != nil || r.Session == nil || strings.Contains(string(raw), "sensitive-") {
			t.Fatalf("session: %s %v", raw, err)
		}
		return r.Session.Ready && r.Session.Next == next
	})
	return r
}
func action(t *testing.T, c *client.Client, method string, p any) receipt {
	t.Helper()
	raw, err := testclient.Call(t, c, "mac_test."+method, encode(p))
	var reply receipt
	if err != nil || json.Unmarshal(raw, &reply) != nil || reply.Sequence < 1 {
		t.Fatalf("%s: %s %v", method, raw, err)
	}
	return reply
}
func (f *pullTest) stopReady(t *testing.T, id string) {
	t.Helper()
	ref := sessionRef{f.id, id}
	waitReady(t, f.c, ref, 1)
	if action(t, f.c, "stop", actionParams{ref, 1}).Outcome != "stopping" {
		t.Fatal("stop")
	}
}

func evidenceFile(t *testing.T, c *client.Client, ref sessionRef, name string) []byte {
	t.Helper()
	var b []byte
	for {
		raw, err := testclient.Call(t, c, "mac_test.read", encode(readParams{ref, name, int64(len(b))}))
		var part chunk
		if err != nil || json.Unmarshal(raw, &part) != nil || len(part.Data) == 0 || len(raw) >= 1<<20 {
			t.Fatalf("read: %v", err)
		}
		b = append(b, part.Data...)
		if int64(len(b)) == part.Size {
			return b
		}
	}
}

func TestInteractiveGuest(t *testing.T) {
	f, p := appFixture(t)
	id := testclient.StartJob(t, f.c, run, encode(p))
	ref := sessionRef{f.id, id}
	r := waitReady(t, f.c, ref, 1)
	if r.Session.PID != 123 || r.Session.Start != "100" ||
		r.VerifiedArtifact == nil || *r.VerifiedArtifact != p.Artifact || r.DeveloperIDAssessment != "accepted" ||
		r.Image != p.Image || time.Until(r.Session.Expires) <= 0 || r.Clean || len(r.Session.Screenshots) != 1 {
		t.Fatal(encode(r))
	}
	if _, err := png.Decode(bytes.NewReader(evidenceFile(t, f.c, ref, "guest-01.png"))); err != nil {
		t.Fatal(err)
	}
	a := actionParams{ref, 1}
	for name, params := range map[string]any{
		run: p, "mac_test.exec": execParams{actionParams: a, Argv: []string{"true"}},
		"mac_test.capture": a, "mac_test.stop": a,
	} {
		for _, revision := range [][]string{nil, {"9"}, {"10"}} {
			ctx := rpc.WithClientRevision(t.Context(), revision)
			if _, err := f.reg.Call(ctx, name, json.RawMessage(encode(params))); err == nil || rpc.AsError(err).Data.Code != rpc.CodeNotSupported {
				t.Fatalf("%s without a compatible revision: %v", name, err)
			}
		}
	}
	for _, bad := range []execParams{
		{actionParams: a},
		{actionParams: a, Argv: []string{"a\x00b"}},
		{actionParams: a, Argv: []string{"cat"}, Stdin: "a", StdinBase64: []byte("b")},
		{actionParams: a, Argv: []string{"cat"}, Stdin: strings.Repeat("x", streamLimit+1)},
		{actionParams: actionParams{ref, 2}, Argv: []string{"false"}},
		{actionParams: actionParams{sessionRef{"wrong", id}, 1}, Argv: []string{"false"}},
		{actionParams: actionParams{sessionRef{f.id, "stale"}, 1}, Argv: []string{"false"}},
	} {
		if _, err := testclient.Call(t, f.c, "mac_test.exec", encode(bad)); err == nil {
			t.Fatal("accepted invalid command")
		}
	}
	if !absent(filepath.Join(f.root, "fake/dispatched")) {
		t.Fatal("unexpected dispatch")
	}
	args := []string{"/bin/sh", "-c", `printf '<%s>' "$@"; cat; printf 'sensitive-stderr\n' >&2; exit 7`, "test", "", "--help", "--net-fd=4", "$(touch injected)", "a b\n'雪\n"}
	q := execParams{actionParams: a, Argv: args, Stdin: "sensitive-stdin\n\x00end"}
	failed := action(t, f.c, "exec", q)
	if failed.Outcome != "exited" || failed.ExitCode == nil || *failed.ExitCode != 7 ||
		failed.Stdout != "<"+strings.Join(args[4:], "><")+">"+q.Stdin || failed.Stderr != "sensitive-stderr\n" || !absent(filepath.Join(f.root, "fake/injected")) {
		t.Fatalf("%+v", failed)
	}
	if _, err := testclient.Call(t, f.c, "mac_test.exec", encode(q)); err == nil {
		t.Fatal("accepted replay")
	}
	a.Sequence++
	input := []byte{0xff, 0, 1, 2, 10}
	ok := action(t, f.c, "exec", execParams{actionParams: a, Argv: []string{"/bin/cat"}, StdinBase64: input})
	if ok.Outcome != "exited" || *ok.ExitCode != 0 || !bytes.Equal(ok.StdoutBase64, input) || ok.Stderr != "" {
		t.Fatalf("%+v", ok)
	}
	a.Sequence++
	large := action(t, f.c, "exec", execParams{actionParams: a, Argv: []string{"/bin/sh", "-s"}, Stdin: "head -c 600000 /dev/zero; head -c 600000 /dev/zero >&2\n"})
	if !large.StdoutTruncated || !large.StderrTruncated || len(large.StdoutBase64) != streamLimit || len(large.StderrBase64) != streamLimit || *large.ExitCode != 0 {
		t.Fatal("incorrect stream bounds")
	}
	if got := evidenceFile(t, f.c, ref, large.File); string(got) != encode(large)+"\n" {
		t.Fatal("chunked receipt mismatch")
	}
	a.Sequence++
	// A program inspecting stdin from offset zero must see only the
	// requested bytes. The argv envelope must not turn empty stdin nonempty.
	empty := action(t, f.c, "exec", execParams{actionParams: a, Argv: []string{"/bin/sh", "-c", "test ! -s /dev/stdin"}})
	if empty.Outcome != "exited" || *empty.ExitCode != 0 {
		t.Fatalf("empty stdin exposed framing: %+v", empty)
	}
	a.Sequence++
	shot := action(t, f.c, "capture", a)
	if shot.Outcome != "captured" || shot.File != "guest-02.png" {
		t.Fatal(shot)
	}
	a.Sequence++
	action(t, f.c, "stop", a)
	snap, r := f.waitSession(t, id)
	if snap.State != job.Succeeded || !r.Clean || r.Session.Ready || !absent(f.workspace) {
		t.Fatal(string(snap.Result))
	}
	f.checkExport(t, snap)
	// Staging may have been removed after the verified installation.
	if err := os.Rename(filepath.Join(f.home, "atelier-mac-test/apps"), filepath.Join(f.home, "old-apps")); err != nil {
		t.Fatal(err)
	}
	if got := evidenceFile(t, f.c, ref, failed.File); string(got) != encode(failed)+"\n" {
		t.Fatal("retained receipt mismatch")
	}
	if _, err := png.Decode(bytes.NewReader(evidenceFile(t, f.c, ref, shot.File))); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"../result.json", "command-005.json", "guest-03.png"} {
		if _, e := testclient.Call(t, f.c, "mac_test.read", encode(readParams{ref, name, 0})); e == nil {
			t.Fatal("unpublished evidence")
		}
	}
	if _, err := testclient.Call(t, f.c, "mac_test.exec", encode(q)); err == nil {
		t.Fatal("accepted stale command")
	}
	log := checkNoReplay(t, f.root)
	if strings.Contains(log, "sensitive-") || strings.Contains(log, "--net-fd=4") || strings.Count(log, "exec -i probe /bin/bash") != 4 {
		t.Fatal("leaked argv or duplicate execution")
	}
}

func TestCommandReceiptWriteFailure(t *testing.T) {
	f, p := appFixture(t)
	id := testclient.StartJob(t, f.c, run, encode(p))
	ref := sessionRef{f.id, id}
	waitReady(t, f.c, ref, 1)
	// An existing file must neither be replaced nor published as our receipt.
	name := "command-001.json"
	path := filepath.Join(f.home, "atelier-mac-test/evidence", id, name)
	write(t, path, "preserve")
	reply := action(t, f.c, "exec", execParams{actionParams: actionParams{ref, 1}, Argv: []string{"/bin/echo", "once"}})
	if reply.File != "" || reply.Outcome != "exited" || reply.ExitCode == nil || *reply.ExitCode != 0 || reply.Stdout != "once\n" {
		t.Fatalf("lost command result: %+v", reply)
	}
	snap, r := f.waitSession(t, id)
	if snap.State != job.Failed || !r.Clean || r.Failed != "export_command" || r.Session.Last.Outcome != "exited" || len(r.Session.Commands) != 0 {
		t.Fatal(string(snap.Result))
	}
	if data, err := os.ReadFile(path); err != nil || string(data) != "preserve" {
		t.Fatal("replaced existing file")
	}
	if _, err := testclient.Call(t, f.c, "mac_test.read", encode(readParams{ref, name, 0})); err == nil {
		t.Fatal("published unrelated receipt")
	}
}

func TestLostInteractiveReply(t *testing.T) {
	f, p := appFixture(t)
	id := testclient.StartJob(t, f.c, run, encode(p))
	ref := sessionRef{f.id, id}
	waitReady(t, f.c, ref, 1)
	pause := filepath.Join(f.root, "pause-command")
	write(t, pause, "")
	q := execParams{actionParams: actionParams{ref, 1}, Argv: []string{"/bin/sh", "-c", "echo once >> effect; echo sensitive-result"}}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { _, err := f.c.Call(ctx, "mac_test.exec", json.RawMessage(encode(q))); done <- err }()
	testutil.WaitFor(t, 3*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
	cancel()
	if <-done == nil {
		t.Fatal("reply not lost")
	}
	f.c.Close()
	if _, err := testclient.Call(t, f.c, "mac_test.exec", encode(q)); err == nil || err.Data.Code != rpc.CodeRefused {
		t.Fatal("accepted duplicate while pending")
	}
	if err := os.Remove(pause); err != nil {
		t.Fatal(err)
	}
	r := waitReady(t, f.c, ref, 2)
	if r.Session.Last.Outcome != "exited" || !bytes.Contains(evidenceFile(t, f.c, ref, r.Session.Last.File), []byte("sensitive-result")) {
		t.Fatal("missing reply")
	}
	if _, err := testclient.Call(t, f.c, "mac_test.exec", encode(q)); err == nil {
		t.Fatal("replay")
	}
	action(t, f.c, "stop", actionParams{ref, 2})
	_, r = f.waitSession(t, id)
	if b, _ := os.ReadFile(filepath.Join(f.root, "fake/effect")); string(b) != "once\n" || !r.Clean {
		t.Fatal("duplicate or lost effect")
	}
}

func TestInteractiveTransportFailure(t *testing.T) {
	for _, flag := range []string{"short-input", "lost-command", "failed-transport", "cancel"} {
		t.Run(flag, func(t *testing.T) {
			f, p := appFixture(t)
			ref := sessionRef{f.id, testclient.StartJob(t, f.c, run, encode(p))}
			waitReady(t, f.c, ref, 1)
			if flag == "cancel" {
				write(t, filepath.Join(f.root, "pause-command"), "")
			} else {
				write(t, filepath.Join(f.root, flag), "")
			}
			q := execParams{actionParams: actionParams{ref, 1}, Argv: []string{"/bin/sh", "-s"}, Stdin: "touch effect\n"}
			done := make(chan json.RawMessage, 1)
			go func() { raw, _ := f.c.Call(t.Context(), "mac_test.exec", json.RawMessage(encode(q))); done <- raw }()
			if flag == "cancel" {
				testutil.WaitFor(t, 3*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
				if _, err := testclient.Call(t, f.c, "job.cancel", encode(job.CancelParams{JobID: ref.SessionID})); err != nil {
					t.Fatal(err)
				}
			}
			want, state := "unknown", job.Failed
			if flag == "cancel" {
				state = job.Canceled
			}
			if flag == "short-input" {
				want, state = "transport_error", job.Succeeded
			}
			var reply receipt
			if raw := <-done; json.Unmarshal(raw, &reply) != nil || reply.Outcome != want || reply.ExitCode != nil || reply.Sequence != 1 {
				t.Fatalf("unexpected outcome: %s", raw)
			}
			if _, err := testclient.Call(t, f.c, "mac_test.exec", encode(q)); err == nil {
				t.Fatal("replayed command")
			}
			// The returned file must already be published, even during teardown.
			if reply.File == "" || string(evidenceFile(t, f.c, ref, reply.File)) != encode(reply)+"\n" {
				t.Fatal("returned an unreadable receipt")
			}
			if state == job.Succeeded {
				action(t, f.c, "stop", actionParams{ref, 2})
			}
			snap, r := f.waitSession(t, ref.SessionID)
			if snap.State != state || !r.Clean || !absent(f.workspace) || !absent(filepath.Join(f.root, "fake/effect")) || len(r.Session.Commands) != 1 {
				t.Fatalf("transport: %s %s", snap.State, snap.Result)
			}
		})
	}
}
