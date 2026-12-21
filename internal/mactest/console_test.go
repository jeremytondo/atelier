package mactest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"
	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

// Use a real private WebSocket, process, pipes and guest RPCs. The fake
// helper never records input and only the expected gesture can signal Done.
const fakeHelper = `#!/bin/bash
set -eu
test -d vms/probe
test -z "${GH_TOKEN:-}"
test "$TART_HOME" -ef .
test ! "$HOME" -ef .
test "$HOME" -ef "$CFFIXED_USER_HOME"
mkdir -p "$HOME/Library/Caches"
touch "$TMPDIR/test" "$HOME/Library/Caches/test"
cd ../fake
touch booted
while [[ ! -f confirmed ]]; do
  if IFS= read -r -t 1 line; then
    case "$line" in
      '{"type":"frame"}') printf '\000\000\000\004test' ;;
      *'"type":"pointer"'*) touch gesture ;;
      *'"type":"key"'*) test -f gesture; touch done ;;
      *) exit 1 ;;
    esac
  fi
done
while [[ -e ../hold-confirmed ]]; do sleep 0.02; done
# Simulate a changed disk on successful refresh. Update fake Tart's
# expected clone contents separately from the immutable clean VM.
if [[ -e ../refresh ]]; then
  cp ../refresh "$TART_HOME/vms/probe/disk.img"
  cp ../refresh ../payload/disk.img
fi
rm -f received index booted
exit 0
`

func TestCanceledViewer(t *testing.T) {
	// Both buffered channels can win the select even after cancellation.
	for range 64 {
		ctx, cancel := context.WithCancel(t.Context())
		v := &viewer{ctx: ctx, events: make(chan []byte, 1)}
		v.ready.Store(true)
		ticks := make(chan time.Time, 1)
		ticks <- time.Now()
		v.events <- []byte("queued")
		cancel()
		var in bytes.Buffer
		v.stream(&in, strings.NewReader(""), ticks)
		if in.Len() != 0 {
			t.Fatal("forwarded input or requested a frame after cancellation")
		}
	}

	// Cancel after a frame is requested. The reply must still be drained
	// without attempting a WebSocket write.
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	v := &viewer{ctx: ctx}
	v.ready.Store(true)
	ticks := make(chan time.Time, 1)
	ticks <- time.Now()
	in, writer := io.Pipe()
	defer in.Close()
	frames := strings.NewReader("\x00\x00\x00\x04test")
	done := make(chan struct{})
	go func() {
		defer close(done)
		v.stream(writer, frames, ticks)
	}()
	if _, err := io.ReadFull(in, make([]byte, len("{\"type\":\"frame\"}\n")-1)); err != nil {
		t.Fatal(err)
	}
	cancel()
	if _, err := io.ReadFull(in, make([]byte, 1)); err != nil {
		t.Fatal(err)
	}
	<-done
	if frames.Len() != 0 {
		t.Fatal("did not drain outstanding frame")
	}
}

func TestOwnerConsole(t *testing.T) {
	f, q := approvalFixture(t)
	var node atomic.Value
	node.Store("nPhone")
	h := &host{consoleIdle: time.Second, home: f.home, supported: true, verify: f.verify, capacity: f.capacity, cloneFile: fakeClone, verifyHelper: func(context.Context, string) bool { return true }}
	ts := testserver.StartWith(t, testserver.Options{Configure: h.register,
		Tailscale: func(context.Context) (tailscale.Status, error) {
			return tailscale.Status{BackendState: "Running", Self: &tailscale.Node{ID: "nMac", DNSName: "mini.example.ts.net.", TailscaleIPs: []string{"127.0.0.1"}, UserID: 1}, User: map[string]tailscale.UserProfile{"1": {ID: 1, LoginName: "test"}}}, nil
		},
		WhoIs: func(context.Context, netip.Addr) (tailscale.WhoIs, error) {
			return tailscale.WhoIs{Node: &tailscale.WhoIsNode{StableID: node.Load().(string), User: 1}, UserProfile: &tailscale.UserProfile{ID: 1, LoginName: "test"}}, nil
		}})
	f.host = h
	f.c = testclient.New(t, ts)
	q.HostID = h.id
	cfg := policyFile{policy: policy{HostID: h.id, SessionImage: f.image}, Sessions: new(true)}
	save := func() { write(t, f.policyFile, encode(cfg)) }
	save()
	req := f.prepareForTest(t, q, "needs_owner")
	ref := encode(requestRef{h.id, req.ID})
	link := func() string {
		raw, e := testclient.Call(t, f.c, "mac_test.console", ref)
		var l consoleLink
		if e != nil || json.Unmarshal(raw, &l) != nil {
			return ""
		}
		return l.URL
	}
	blocked := func(why string) {
		t.Helper()
		if _, e := testclient.Call(t, f.c, "mac_test.console", ref); e == nil || !strings.Contains(e.Message, why) {
			t.Fatalf("expected sanitized console blocker for %s", why)
		}
	}
	blocked("trusted console devices")
	installer := "approved"
	hash := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
	cfg.Candidate = &candidatePolicy{q.Requirements, req.ID, f.image, *q.Artifact, hash(installer)}
	cfg.Console = &consolePolicy{Nodes: []string{"nPhone", "nLaptop"}, SHA256: hash(fakeHelper), Projects: map[string]projectRule{q.Image: {q.AppName, q.TeamID, q.BundleID, q.Permissions, hash(installer)}}}
	save()
	blocked("installer")
	write(t, filepath.Join(f.home, ".config/atelier/mac-test-demo.sh"), installer)
	binary := filepath.Join(f.home, ".config/atelier/mac-test-console")
	write(t, binary, "changed")
	if os.Chmod(binary, 0700) != nil || link() != "" {
		t.Fatal("untrusted helper")
	}
	blocked("signed console helper")
	// Installing the helper alone changes neither inventory nor preflight.
	// The same private lookup must now succeed without starting a guest.
	snapshot := func() string {
		t.Helper()
		raw, e := testclient.Call(t, f.c, "mac_test.preflight", encode(projectTarget{Requirements: q.Requirements, Host: "@self"}))
		inv := f.inventory(t)
		if e != nil || inv.Active || len(inv.Pending) != 1 || inv.Pending[0].ID != req.ID || inv.Pending[0].State != "console_eligible" {
			t.Fatal("unexpected setup state")
		}
		return encode(inv) + string(raw)
	}
	before := snapshot()
	write(t, binary, fakeHelper)
	if link() == "" || snapshot() != before || !absent(f.workspace) || !absent(filepath.Join(f.root, "calls")) {
		t.Fatal("private lookup did not recover independently of project readiness")
	}
	pinned := filepath.Join(f.root, requestDir, req.ID+".zip")
	if os.Remove(pinned) != nil {
		t.Fatal("missing request copy")
	}
	blocked("request ZIP")
	if got := f.prepareForTest(t, q, "console_eligible", req.ID); got.ID != req.ID {
		t.Fatal("restoring the identical build replaced the request")
	}
	driver := strings.Replace(fakeTart, fakeActions, strings.Replace(fakeAttendance, "touch done", "true", 1)+fakeActions, 1)
	// An unrelated upload replaces the shared basename before the owner
	// returns. Compare both guest transfers to the original signed input.
	upload := filepath.Join(f.home, "atelier-mac-test/apps/Demo.zip")
	write(t, upload, "unrelated update")
	write(t, filepath.Join(f.root, "expected-zip"), "signed")
	driver = strings.Replace(driver, "../../atelier-mac-test/apps/Demo.zip", "../expected-zip", 1)
	write(t, f.tart, fakePull+strings.ReplaceAll(driver, "../vms/golden/$name", "$source/$name"))
	write(t, filepath.Join(f.root, "expected-build"), q.Artifact.Build+"\n")
	cfg.Peer = "nPhone"
	save()
	if link() != "" {
		t.Fatal("automation peer admitted as owner")
	}
	cfg.Peer = "nBuilder"
	save()
	url := link()
	origin := "http://" + ts.Tailnet
	if !strings.HasPrefix(url, origin+server.ConsolePath) {
		t.Fatal("missing link")
	}
	ctx, cancel := context.WithTimeout(t.Context(), 60*time.Second)
	defer cancel()
	browser := &http.Client{Transport: &http.Transport{}}
	defer browser.CloseIdleConnections()
	get := func(url string, want int) bool {
		t.Helper()
		r, _ := http.NewRequestWithContext(ctx, "GET", url, nil)
		r.Header.Set("Sec-Fetch-Site", "cross-site")
		resp, err := browser.Do(r)
		if err != nil {
			t.Fatal("browser request failed")
		}
		defer resp.Body.Close()
		page, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("HTTP %d want %d", resp.StatusCode, want)
		}
		if want == 200 && (!strings.Contains(string(page), "Open VM Console") || !strings.Contains(string(page), "Demo App.app") || resp.Header.Get("Cache-Control") != "no-store" || !strings.Contains(resp.Header.Get("Content-Security-Policy"), "frame-ancestors 'none'")) {
			t.Fatal("console disclosure controls")
		}
		return resp.Close
	}
	// A failed lookup must not poison browser retries. Even two allowed
	// devices must authenticate on separate connections.
	node.Store("")
	if !get(url, 404) {
		t.Fatal("connection kept open after missing identity")
	}
	node.Store("nLaptop")
	get(url, 200)
	node.Store("nPhone")
	if !get(url, 404) {
		t.Fatal("connection kept open after changed identity")
	}
	get(url, 200)
	cfg.Peer = "nPhone"
	save()
	get(url, 404)
	cfg.Peer = "nBuilder"
	save()
	get(origin+"/ws", 403)
	if f.inventory(t).Active || !absent(f.workspace) {
		t.Fatal("GET booted guest")
	}
	dial := func(from string, want bool) *websocket.Conn {
		t.Helper()
		c, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(url, "http"), &websocket.DialOptions{HTTPClient: &http.Client{Transport: &http.Transport{DisableKeepAlives: true}}, HTTPHeader: http.Header{"Origin": []string{from}}})
		if (err == nil) != want {
			t.Fatalf("unexpected WebSocket admission; wanted %v", want)
		}
		if c != nil {
			t.Cleanup(func() { c.CloseNow() })
		}
		return c
	}
	dial("https://untrusted.invalid", false)
	node.Store("nOther")
	get(url, 404)
	dial(origin, false)
	node.Store("nPhone")
	frame := func(c *websocket.Conn) {
		t.Helper()
		for {
			kind, b, e := c.Read(ctx)
			if e == nil && kind == websocket.MessageText {
				continue
			}
			if e != nil || kind != websocket.MessageBinary || string(b) != "test" {
				t.Fatalf("no frame: %v", e)
			}
			return
		}
	}
	idle := func() {
		t.Helper()
		for f.inventory(t).Active {
			select {
			case <-ctx.Done():
				t.Fatal("slot held")
			case <-time.After(30 * time.Millisecond):
			}
		}
	}
	reset := func() runParams {
		if err := os.RemoveAll(filepath.Join(f.root, "fake")); err != nil {
			t.Fatal(err)
		}
		return prepareFakeApp(t, f)
	}
	// A real boot can exceed a phone's idle connection timeout. Keep the
	// socket active without starting the owner's input timer or sending a frame.
	holdBoot := filepath.Join(f.root, "pause-aqua")
	write(t, holdBoot, "")
	progress := func(c *websocket.Conn) {
		t.Helper()
		starting, stop := context.WithTimeout(ctx, 6*time.Second)
		defer stop()
		kind, b, err := c.Read(starting)
		if err != nil || kind != websocket.MessageText || string(b) != "Starting the offline Mac…" {
			t.Fatalf("missing startup progress while waiting for Aqua: %v", err)
		}
	}
	c := dial(origin, true)
	progress(c)
	c.CloseNow()
	idle()
	if inv := f.inventory(t); len(inv.Pending) != 1 || inv.Pending[0].Failure != "console_disconnected_during_startup" || inv.Recovery != "" || link() != url {
		t.Fatal("interrupted boot should be distinguishable and retryable")
	}
	reset()
	c = dial(origin, true)
	progress(c)
	progress(c)
	if err := os.Remove(holdBoot); err != nil {
		t.Fatal(err)
	}
	frame(c)
	for {
		if _, _, e := c.Read(ctx); e != nil {
			break
		}
	}
	idle()
	homes, err := filepath.Glob(filepath.Join(f.root, "atelier-console-*"))
	if err != nil || len(homes) != 0 || link() != url || !absent(h.workspace) {
		t.Fatal("idle console retained slot or lost request")
	}
	reset()
	c = dial(origin, true)
	frame(c)
	second := dial(origin, true)
	if _, _, e := second.Read(ctx); e == nil {
		t.Fatal("second console")
	}
	node.Store("nOther")
	for {
		if _, _, e := c.Read(ctx); e != nil {
			break
		}
	}
	idle()
	if !absent(h.workspace) {
		t.Fatal("revoked guest survived")
	}
	node.Store("nLaptop")
	if link() != url {
		t.Fatal("lost pending link")
	}
	preflight := func(state string) string {
		t.Helper()
		raw, e := testclient.Call(t, f.c, "mac_test.preflight", encode(projectTarget{Requirements: q.Requirements, Host: "@self", TeamID: q.TeamID, BundleID: q.BundleID, ArtifactSHA256: q.Artifact.SHA256}))
		var got selection
		if e != nil || json.Unmarshal(raw, &got) != nil || len(got.Checked) != 1 || got.Checked[0].State != state || (got.Selected != nil) != (state == "ready") {
			t.Fatalf("preflight %s %v", raw, e)
		}
		return got.Checked[0].Image
	}
	complete := func(testDetach bool) {
		t.Helper()
		hold := filepath.Join(f.root, "hold-confirmed")
		if testDetach {
			write(t, hold, "")
		}
		reset()
		c := dial(origin, true)
		frame(c)
		for _, event := range []string{`{"type":"pointer","action":"down","x":0.5,"y":0.5}`, `{"type":"key","action":"down","code":"Enter","key":"Enter"}`} {
			if err := c.Write(ctx, websocket.MessageText, []byte(event)); err != nil {
				t.Fatal("input failed")
			}
		}
		for {
			if _, _, e := c.Read(ctx); e != nil {
				break
			}
		}
		if testDetach {
			// The socket has closed on Done but the VM cannot shut down yet.
			if _, e := testclient.Call(t, f.c, "mac_test.cancel_preparation", ref); e == nil || !strings.Contains(e.Message, "owner") {
				t.Fatal("canceled detached installation", e)
			}
			if inv := f.inventory(t); !inv.Active || len(inv.Pending) != 1 || inv.Pending[0].State != "validating" || inv.Recovery != "" {
				t.Fatal("lost active validation after Done", inv)
			}
			preflight("busy")
			if err := os.Remove(hold); err != nil {
				t.Fatal(err)
			}
		}
		idle()
	}
	complete(true)
	inv := f.inventory(t)
	if len(inv.Local) != 1 || inv.Images[q.Image].Image != inv.Local[0] || len(inv.Pending) != 0 || link() != "" {
		t.Fatalf("completion failed: %+v", inv)
	}
	if !absent(pinned) {
		t.Fatal("completed request retained its ZIP")
	}
	previous := inv.Images[q.Image].Image
	if preflight("ready") != previous {
		t.Fatal("missed activation after detached verification")
	}
	get(url, 404)
	dial(origin, false)
	// Revoking the project removes its effective approval even though the
	// validated local candidate is retained. A canceled link never reopens.
	cfg.Console.Projects = nil
	save()
	if inv := f.inventory(t); inv.Images[q.Image].Image != "" || len(inv.Local) != 1 {
		t.Fatal("revoked project still granted")
	}
	cfg.Console.Projects = map[string]projectRule{q.Image: {q.AppName, q.TeamID, q.BundleID, q.Permissions, hash(installer)}}
	save()
	write(t, upload, "signed")
	req = f.prepareForTest(t, q, "console_eligible")
	ref = encode(requestRef{h.id, req.ID})
	// A revised owner rule hides the old digest from selection while
	// retaining the previous binding for a refresh of the same project.
	original := cfg.Console.Projects[q.Image]
	changed := original
	changed.Installer = hash("revised")
	cfg.Console.Projects[q.Image] = changed
	save()
	if inv := f.inventory(t); inv.Images[q.Image].Image != "" || len(inv.Pending) != 1 || inv.Pending[0].State != "console_eligible" || inv.Pending[0].Previous != previous {
		t.Fatal("lost saved prior approval after rule change")
	}
	f.prepareForTest(t, q, "console_eligible", req.ID)
	blocked("installer")
	cfg.Console.Projects[q.Image] = original
	save()
	url = link()
	get(url, 200)
	reset()
	c = dial(origin, true)
	frame(c)
	if _, e := testclient.Call(t, f.c, "mac_test.cancel_preparation", ref); e != nil {
		t.Fatal(e)
	}
	for {
		if _, _, e := c.Read(ctx); e != nil {
			break
		}
	}
	idle()
	get(url, 404)
	dial(origin, false)
	if inv := f.inventory(t); len(inv.Pending) != 0 || inv.Images[q.Image].Image != previous || !absent(h.workspace) {
		t.Fatal("failed rollback after cancellation")
	}

	if !absent(filepath.Join(f.root, requestDir, req.ID+".zip")) {
		t.Fatal("canceled request retained its ZIP")
	}

	// The preserved digest must still boot and pass a different signed build.
	p := reset()
	p.Network, p.Permissions, p.Approval, p.Image = offline, preapproved, &q.Image, previous
	p.Artifact = demo("signed update")
	p.Artifact.Build = "406"
	write(t, upload, "signed update")
	write(t, filepath.Join(f.root, "expected-zip"), "signed update")
	write(t, filepath.Join(f.root, "digest"), p.Artifact.SHA256)
	write(t, filepath.Join(f.root, "expected-build"), p.Artifact.Build+"\n")
	id := testclient.StartJob(t, f.c, run, encode(p))
	f.stopReady(t, id)
	snap := testclient.Wait(t, f.c, id)
	var tested result
	if snap.State != job.Succeeded || json.Unmarshal(snap.Result, &tested) != nil ||
		tested.Image != previous || tested.Approval != q.Image || tested.Permissions != preapproved || tested.Network != offline ||
		tested.VerifiedArtifact == nil || *tested.VerifiedArtifact != p.Artifact || tested.DeveloperIDAssessment != "accepted" ||
		!slices.Contains(tested.Passed, "offline_image") || !slices.Contains(tested.Passed, "app_accessibility") ||
		tested.Session == nil || tested.Session.Ready || !tested.Clean || !absent(h.workspace) || f.inventory(t).Active {
		t.Fatalf("previous approval unusable after cancellation: %s %v", snap.Result, snap.Error)
	}

	// A new request can finish the refresh without overwriting the old digest.
	q.Artifact = &p.Artifact
	retry := f.prepareForTest(t, q, "console_eligible")
	if retry.ID == req.ID || retry.Previous != previous {
		t.Fatal("retry lost prior activation or revived canceled request")
	}
	ref = encode(requestRef{h.id, retry.ID})
	url = link()
	get(url, 200)
	write(t, filepath.Join(f.root, "refresh"), "refreshed disk")
	complete(false)
	inv = f.inventory(t)
	active := inv.Images[q.Image].Image
	if active == previous || len(inv.Local) != 2 || !slices.Contains(inv.Local, active) || !slices.Contains(inv.Local, previous) ||
		len(inv.Pending) != 0 || inv.Active || !absent(h.workspace) || link() != "" {
		t.Fatalf("refresh retry failed: %+v", inv)
	}
	get(url, 404)
	dial(origin, false)
}
