package mactest

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/testutil"
	"github.com/jeremytondo/atelier/internal/testutil/testclient"
	"github.com/jeremytondo/atelier/internal/testutil/testserver"
)

const fakeJump = `
 "run --net-fd=3 --no-audio --no-clipboard --no-graphics --no-usb-accessories --vsock-socket 15900 probe")
   printf 'discard' >&3
   test "$(cat "$TART_HOME/vms/probe/disk.img")" = seed
   touch booted
   trap 'exit 1' INT
   # Only the fake VM owns the discard socket and probe lock. A sleep
   # surviving an interrupted shell must not keep either descriptor open.
   while [ ! -e shutdown ]; do sleep 0.02 3>&- 4>&-; done
   cp ../payload/disk.img "$TART_HOME/vms/probe/disk.img"
   rm -f received index booted
   exit 0 ;;
 "exec -i probe /bin/dd of="*"/bridge") cat > staged ;;
 "exec probe /usr/bin/shasum -a 256 "*"/bridge")
   test "$(cat staged)" = bridge
   if command -v shasum >/dev/null; then s=$(shasum -a 256 staged); else s=$(sha256sum staged); fi
   echo "${s%% *}  $6" ;;
 "exec probe /bin/chmod 700 "*"/bridge") ;;
 "exec probe /bin/launchctl submit -l org.atelier.jump -- "*"/bridge") touch submitted ;;
 "exec probe /bin/test -f "*"/done") test -f done && touch done-seen ;;
 "exec probe /usr/bin/touch "*"/confirmed") pause confirmed; touch confirmed ;;
 "exec probe /bin/test -f "*"/sealed") test -e confirmed ;;
 "exec probe /bin/launchctl list")
   echo 'PID Status Label'
   echo '20 0 test.agent'
   if [ ! -e stopped ]; then touch stopped; echo '30 0 org.atelier.jump'; fi ;;
 "exec probe /bin/launchctl print-disabled system") echo '"com.apple.screensharing" => disabled' ;;
 "exec probe /bin/sh -c /usr/sbin/netstat -an -p tcp 2>&1 && echo netstat-ok")
   if [ ! -e closed ] || { [ -e shutdown ] && [ -e ../sharing ]; }; then
     touch closed
     echo 'Proto Recv-Q Send-Q Local Address Foreign Address (state)'
     echo 'tcp6 0 0 *.5900 *.* LISTEN'
   fi
   echo netstat-ok ;;
 "exec probe /usr/bin/touch "*"/shutdown") touch shutdown ;;
`

// Give the simulated TCP viewer a distinct identity from the phone's
// control request while keeping every connection on loopback.
type testJumpListener struct{ net.Listener }
type testJumpConn struct{ net.Conn }

func (testJumpConn) RemoteAddr() net.Addr {
	return &net.TCPAddr{IP: net.IPv4(127, 0, 0, 2), Port: 1234}
}
func (l testJumpListener) Accept() (net.Conn, error) {
	c, e := l.Listener.Accept()
	if e != nil {
		return nil, e
	}
	return testJumpConn{c}, nil
}

// Exercise the real controller, guard, request storage, TCP admission,
// opaque stream and seal/validation path. Only Tart, WhoIs and the
// Darwin interface-bound listen syscall are replaced.
func TestJump(t *testing.T) {
	t.Setenv("TMPDIR", "/tmp") // Darwin sockaddr_un is limited to 104 bytes.
	f, q := approvalFixture(t)
	var node, rawNode atomic.Value
	var revokePhone atomic.Bool
	var revokeAtDone, outageAtDone atomic.Pointer[preparation]
	finalLookup := make(chan struct{}, 1)
	rawNode.Store("nPhone")
	checking := make(chan struct{}, 2)
	node.Store("nPhone")
	h := &host{home: f.home, supported: true, verify: f.verify, capacity: f.capacity, cloneFile: fakeClone, guard: true,
		listenJump: func(ctx context.Context, ap netip.AddrPort) (net.Listener, error) {
			if !ap.Addr().IsLoopback() || ap.Port() != 15900 {
				t.Error("wrong address")
			}
			ln, e := net.Listen("tcp4", "127.0.0.1:0")
			return testJumpListener{ln}, e
		}}
	var warning atomic.Bool
	var receiver atomic.Value
	receiver.Store("nMac")
	ts := testserver.StartWith(t, testserver.Options{Configure: h.register,
		TailnetAddrs: func(context.Context) ([]netip.Addr, error) {
			if warning.Load() {
				return nil, context.DeadlineExceeded
			}
			return []netip.Addr{netip.MustParseAddr("127.0.0.1")}, nil
		},
		Tailscale: func(context.Context) (tailscale.Status, error) {
			return tailscale.Status{BackendState: "Running", Self: &tailscale.Node{ID: receiver.Load().(string), DNSName: "mini.example.ts.net.", TailscaleIPs: []string{"127.0.0.1"}, UserID: 1}, User: map[string]tailscale.UserProfile{"1": {ID: 1, LoginName: "test"}}}, nil
		},
		WhoIs: func(ctx context.Context, ip netip.Addr) (tailscale.WhoIs, error) {
			if r := outageAtDone.Load(); r != nil && h.jumpStatus(*r).State == "closing" {
				select {
				case finalLookup <- struct{}{}:
				default:
				}
				return tailscale.WhoIs{}, context.DeadlineExceeded
			}
			if r := revokeAtDone.Load(); r != nil && h.jumpStatus(*r).State == "closing" {
				revokeAtDone.Store(nil)
				revokePhone.Store(true)
			}
			if server.PersonalNode(ctx) == "nPhone" && revokePhone.Swap(false) {
				if err := os.Rename(f.policyFile+".revoked", f.policyFile); err != nil {
					t.Error(err)
				}
			}
			id := node.Load().(string)
			if ip.String() == "127.0.0.2" {
				id = rawNode.Load().(string)
				if id == "outage" {
					return tailscale.WhoIs{}, context.DeadlineExceeded
				}
				if id == "checking" {
					checking <- struct{}{}
					<-ctx.Done()
					return tailscale.WhoIs{}, ctx.Err()
				}
			}
			return tailscale.WhoIs{Node: &tailscale.WhoIsNode{StableID: id, User: 1}, UserProfile: &tailscale.UserProfile{ID: 1, LoginName: "test"}}, nil
		}})
	f.host = h
	f.c = testclient.New(t, ts)
	q.HostID = h.id
	hash := func(s string) string { return fmt.Sprintf("%x", sha256.Sum256([]byte(s))) }
	cfg := policyFile{policy: policy{HostID: h.id, Peer: "nBuilder", SessionImage: f.image, Console: &consolePolicy{
		Nodes: []string{"nPhone", "nLaptop"}, SHA256: hash("legacy"),
		Projects: map[string]projectRule{q.Image: {q.AppName, q.TeamID, q.BundleID, q.Permissions, hash("installer")}},
	}}, Sessions: new(true)}
	save := func() { write(t, f.policyFile, encode(cfg)) }
	save()
	req := f.prepareForTest(t, q, "needs_owner")
	ref := encode(requestRef{h.id, req.ID})
	driver := strings.Replace(fakeTart, fakeActions, fakeJump+strings.Replace(fakeAttendance, "touch done", "true", 1)+fakeActions, 1)
	// An unrelated upload replaces the shared basename before the owner
	// returns. Compare both guest transfers to the original signed input.
	upload := filepath.Join(f.home, "atelier-mac-test/apps/Demo.zip")
	write(t, upload, "unrelated update")
	write(t, filepath.Join(f.root, "expected-zip"), "signed")
	driver = strings.Replace(driver, "../../atelier-mac-test/apps/Demo.zip", "../expected-zip", 1)
	write(t, f.tart, fakePull+"if [ ! -f ../fake/shutdown ]; then source=../atelier-jump-seed; fi\n"+strings.ReplaceAll(driver, "../vms/golden/$name", "$source/$name"))
	write(t, filepath.Join(f.root, "expected-build"), q.Artifact.Build+"\n")
	write(t, filepath.Join(f.home, ".config/atelier/mac-test-demo.sh"), "installer")
	seed := &jumpPolicy{Clean: f.image, Bridge: hash("bridge")}
	for i, field := range []*string{&seed.Config, &seed.NVRAM, &seed.Disk} {
		b, e := os.ReadFile(filepath.Join(f.dest, vmNames[i]))
		if e != nil {
			t.Fatal(e)
		}
		if vmNames[i] == "disk.img" {
			b = []byte("seed")
		}
		write(t, filepath.Join(h.seedPath(), vmNames[i]), string(b))
		*field = hash(string(b))
	}
	cfg.Console.Jump = seed
	save()
	if _, e := testclient.Call(t, f.c, "mac_test.console", ref); e == nil || !strings.Contains(e.Message, "bridge") {
		t.Fatal("missing bridge admitted", e)
	}
	binary := filepath.Join(f.home, ".config/atelier/mac-test-jump")
	write(t, binary, "bridge")
	if os.Chmod(binary, 0700) != nil {
		t.Fatal("bridge fixture")
	}
	info := func() consoleLink {
		t.Helper()
		raw, e := testclient.Call(t, f.c, "mac_test.console", ref)
		var result consoleLink
		if e != nil || json.Unmarshal(raw, &result) != nil || result.Jump == nil {
			t.Fatal("lookup failed", e)
		}
		return result
	}
	link := info()
	origin := "http://" + ts.Tailnet
	client := &http.Client{Transport: &http.Transport{DisableKeepAlives: true}, Timeout: 10 * time.Second}
	request := func(action, from, attempt string, want int) string {
		t.Helper()
		method := "GET"
		if action != "" {
			method = "POST"
		}
		r, _ := http.NewRequestWithContext(t.Context(), method, link.URL, nil)
		if from != "" {
			r.Header.Set("Origin", from)
		}
		r.Header.Set("Atelier-Action", action)
		r.Header.Set("Atelier-Attempt", attempt)
		resp, err := client.Do(r)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		if resp.StatusCode != want {
			t.Fatalf("controller returned %d want %d", resp.StatusCode, want)
		}
		return string(body)
	}
	pendingPage := request("", "", "", 200)
	if link.Jump.State != "pending" || !strings.Contains(pendingPage, "Start preparation") || !strings.Contains(pendingPage, "Confirming start") || strings.Contains(pendingPage, "setTimeout") {
		t.Fatal("missing controls")
	}
	request("start", "", "", 404)
	request("start", "http://other.invalid", "", 404)
	for _, id := range []string{"nBuilder", "nOther"} {
		node.Store(id)
		request("start", origin, "", 404)
	}
	node.Store("nPhone")
	if f.inventory(t).Active || !absent(f.workspace) {
		t.Fatal("slot used before start")
	}
	idle := func() {
		t.Helper()
		testutil.WaitFor(t, 25*time.Second, func() bool { return !f.inventory(t).Active })
		if !absent(f.workspace) {
			t.Fatalf("workspace residue after guest exit: %s", f.inventory(t).Recovery)
		}
	}
	// Preserve unknown residue and withhold Start until it is resolved.
	write(t, filepath.Join(f.workspace, "foreign"), "preserve")
	if _, e := testclient.Call(t, f.c, "mac_test.console", ref); e == nil || !strings.Contains(e.Message, "atelier-validation") {
		t.Fatal("start link offered during recovery")
	}
	page := request("", "", "", 200)
	if strings.Contains(page, "Start preparation") || !strings.Contains(page, "atelier-validation") || !strings.Contains(request("start", origin, "", 409), "atelier-validation") {
		t.Fatal("controls hid cleanup blocker")
	}
	if err := os.Rename(f.workspace, filepath.Join(f.root, "preserved")); err != nil {
		t.Fatal(err)
	}
	if info().URL != link.URL || f.inventory(t).Recovery != "" {
		t.Fatal("resolved workspace blocked retry")
	}
	// A pin mismatch fails before any clone. Reuse the migrated request.
	disk := seed.Disk
	seed.Disk = hash("wrong")
	save()
	request("start", origin, "", 204)
	idle()
	if f.inventory(t).Pending[0].Failure != "verify_jump_seed" || !absent(filepath.Join(f.root, "calls")) {
		t.Fatal("seed mismatch")
	}
	seed.Disk = disk
	cfg.Console.SHA256 = ""
	save()
	const greeting = "RFB 003.889\n"
	badHeader := true
	start := func() jumpStatus {
		t.Helper()
		if err := os.RemoveAll(filepath.Join(f.root, "fake")); err != nil {
			t.Fatal(err)
		}
		prepareFakeApp(t, f)
		request("start", origin, "", 204)
		if info().Jump.State != "preparing" {
			t.Fatal("not preparing")
		}
		testutil.WaitFor(t, 10*time.Second, func() bool { return !absent(filepath.Join(f.root, "fake/submitted")) })
		if badHeader {
			// Status fails as the guest becomes reachable. Readiness must
			// wait for a live binding instead of parsing an empty endpoint.
			warning.Store(true)
			ts.RefreshConsoleAddress()
			testutil.WaitFor(t, 2*time.Second, func() bool { return ts.ConsoleAddress() == "" })
		}
		ln, err := net.ListenUnix("unix", &net.UnixAddr{Name: filepath.Join(f.workspace, "vms/probe", jumpSocket), Net: "unix"})
		if err != nil {
			t.Fatal(err)
		}
		ln.SetUnlinkOnClose(false)
		t.Cleanup(func() { ln.Close() })
		retry := make(chan struct{})
		bad := badHeader
		go func() {
			for {
				c, e := ln.Accept()
				if e != nil {
					return
				}
				if bad {
					io.WriteString(c, "RFB invalid\n")
					c.Close()
					bad = false
					continue
				}
				select {
				case <-retry:
				default:
					close(retry)
				}
				go func() { defer c.Close(); io.WriteString(c, greeting); io.Copy(c, c) }()
			}
		}()
		if badHeader {
			select {
			case <-retry:
			case <-time.After(6 * time.Second):
				t.Fatal("invalid RFB reply did not trigger another readiness probe")
			}
			if h.jumpStatus(req.preparation).State != "rechecking" {
				t.Fatal("published readiness or ended the guest during address outage")
			}
			warning.Store(false)
			testutil.WaitFor(t, 5*time.Second, func() bool { return ts.ConsoleAddress() == ts.Tailnet })
			badHeader = false
		}
		var status jumpStatus
		testutil.WaitFor(t, 10*time.Second, func() bool { status = *info().Jump; return status.State == "ready" })
		if status.Verified == nil || *status.Verified != *q.Artifact || status.Attempt == "" || status.Expires == nil || time.Until(*status.Expires) > jumpWindow || len(status.Permissions) != 1 || status.Permissions[0] != "accessibility" {
			t.Fatal("incomplete notice")
		}
		return status
	}
	status := start()
	dial := func() net.Conn {
		t.Helper()
		c, err := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", status.Host, status.Port), time.Second)
		if err != nil {
			t.Fatal("listener unavailable")
		}
		t.Cleanup(func() { c.Close() })
		return c
	}
	refused := func(c net.Conn) {
		t.Helper()
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		var b [1]byte
		if n, err := c.Read(b[:]); n != 0 || err == nil || os.IsTimeout(err) {
			t.Fatal("viewer admitted or queued")
		}
	}
	viewer := func() net.Conn {
		t.Helper()
		c := dial()
		c.SetDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, len(greeting)+1)
		io.WriteString(c, "x")
		if _, err := io.ReadFull(c, buf); err != nil || string(buf) != greeting+"x" {
			t.Fatal("no guest stream", err)
		}
		c.SetDeadline(time.Time{})
		return c
	}
	for _, id := range []string{"nBuilder", "nOther", "nLaptop"} {
		rawNode.Store(id)
		refused(dial())
	}
	slowCheck := func() net.Conn {
		t.Helper()
		rawNode.Store("checking")
		pending := dial()
		select {
		case <-checking:
		case <-time.After(2 * time.Second):
			t.Fatal("WhoIs not reached")
		}
		return pending
	}
	// A slow unverified peer may not take the only viewer position.
	pending := slowCheck()
	rawNode.Store("nPhone")
	phone := viewer()
	refused(pending)
	refused(dial())
	busyPage := request("", "", "", 200)
	if info().Jump.State != "busy" || !strings.Contains(busyPage, "Viewer busy") || !strings.Contains(busyPage, "snapshot") || strings.Contains(busyPage, "setTimeout") {
		t.Fatal("busy hidden")
	}
	// A failed watcher probe retains the listener, but neither the HTTP
	// control nor the raw viewer can use it until both checks pass again.
	addressOutage := func(viewer net.Conn) {
		t.Helper()
		warning.Store(true)
		ts.RefreshConsoleAddress()
		refused(viewer)
		if ts.ConsoleAddress() != "" || h.jumpStatus(req.preparation).State != "rechecking" {
			t.Fatal("lost guest on transient address warning")
		}
		refused(dial())
		request("handoff", origin, status.Attempt, 404)
	}
	// A slow current-viewer lookup must not defer the disconnect until
	// its own five-second timeout.
	rawNode.Store("checking")
	select {
	case <-checking:
	case <-time.After(5 * time.Second):
		t.Fatal("missing viewer recheck")
	}
	addressOutage(phone)
	rawNode.Store("nPhone")
	warning.Store(false)
	testutil.WaitFor(t, 5*time.Second, func() bool {
		return ts.ConsoleAddress() == ts.Tailnet && info().Jump.State == "ready"
	})
	if after := info().Jump; after.Attempt != status.Attempt || !after.Expires.Equal(*status.Expires) {
		t.Fatal("address warning changed attempt or expiry")
	}
	phone = viewer()
	phone.Close()
	testutil.WaitFor(t, 2*time.Second, func() bool { return info().Jump.State == "ready" })
	phone = viewer()
	node.Store("nLaptop")
	page = request("", "", "", 200)
	if !strings.Contains(page, "/Applications/"+q.AppName) || !strings.Contains(page, "Approve.command") {
		t.Fatal("missing app-specific guest approval steps")
	}
	if !strings.Contains(page, "Reserved for another device") {
		t.Fatal("takeover page did not identify the existing reservation")
	}
	request("handoff", origin, "stale", 409)
	request("handoff", origin, status.Attempt, 204)
	refused(phone)
	if page := request("", "", "", 200); !strings.Contains(page, "Reserved for this device") || strings.Contains(page, "nLaptop") || strings.Contains(page, "nPhone") {
		t.Fatal("cannot privately confirm the handoff after disconnect")
	}
	refused(dial()) // old device cannot reclaim the empty slot
	rawNode.Store("nLaptop")
	laptop := viewer()
	if info().Jump.Attempt != status.Attempt {
		t.Fatal("rebooted on handoff")
	}
	laptop.Close()
	testutil.WaitFor(t, 2*time.Second, func() bool { return info().Jump.State == "ready" })
	node.Store("nPhone")
	request("handoff", origin, status.Attempt, 204)
	checks := make([]net.Conn, maxJumpChecks)
	for i := range checks {
		checks[i] = slowCheck()
	}
	refused(dial())
	node.Store("nLaptop")
	request("handoff", origin, status.Attempt, 204)
	for _, pending := range checks {
		refused(pending)
	}
	rawNode.Store("nLaptop")
	laptop = viewer()
	rawNode.Store("outage")
	testutil.WaitFor(t, 6*time.Second, func() bool { return info().Jump.State == "rechecking" })
	refused(laptop)
	refused(dial())
	request("handoff", origin, status.Attempt, 409)
	rawNode.Store("nLaptop")
	testutil.WaitFor(t, 4*time.Second, func() bool { return info().Jump.State == "ready" })
	if after := info().Jump; after.Attempt != status.Attempt || !after.Expires.Equal(*status.Expires) {
		t.Fatal("outage changed attempt or expiry")
	}
	laptop = viewer()
	hold := filepath.Join(f.root, "pause-confirmed")
	write(t, hold, "")
	addressOutage(laptop)
	write(t, filepath.Join(f.root, "fake/done"), "")
	testutil.WaitFor(t, 5*time.Second, func() bool { return !absent(filepath.Join(f.root, "fake/done-seen")) })
	if !absent(filepath.Join(f.root, "paused")) {
		t.Fatal("confirmed during outage")
	}
	warning.Store(false)
	testutil.WaitFor(t, 6*time.Second, func() bool { return !absent(filepath.Join(f.root, "paused")) })
	if info().Jump.State != "validating" || !absent(filepath.Join(f.root, "fake/confirmed")) {
		t.Fatal("wrong state before confirmation")
	}
	if _, e := testclient.Call(t, f.c, "mac_test.cancel_preparation", ref); e == nil {
		t.Fatal("canceled detached validation")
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
	preflight("busy")
	refused(laptop)
	listenerClosed := func() {
		t.Helper()
		if c, e := net.DialTimeout("tcp", fmt.Sprintf("%s:%d", status.Host, status.Port), time.Second); e == nil {
			c.Close()
			t.Fatal("listener survived Done")
		}
	}
	listenerClosed()
	if err := os.Remove(hold); err != nil {
		t.Fatal(err)
	}
	idle()
	inv := f.inventory(t)
	previous := inv.Images[q.Image].Image
	if len(inv.Pending) != 0 || !localImage(previous) {
		t.Fatalf("activation failed: %+v", inv.Pending)
	}
	if preflight("ready") != previous || !absent(filepath.Join(f.root, requestDir, req.ID+".zip")) {
		t.Fatal("missed activation or retained ZIP after detached verification")
	}
	request("", "", "", 404)
	calls, _ := os.ReadFile(filepath.Join(f.root, "calls"))
	if strings.Count(string(calls), "--vsock-socket") != 1 || strings.Contains(string(calls), "--vnc") || strings.Count(string(calls), "print-disabled system") != 3 || !strings.Contains(string(calls), "atelier-test-accessibility") {
		t.Fatal("unsafe boot or incomplete checks")
	}
	// Revoking the project removes its effective approval even though the
	// validated local candidate is retained. A canceled link never reopens.
	cfg.Console.Projects = nil
	save()
	if inv := f.inventory(t); inv.Images[q.Image].Image != "" || len(inv.Local) != 1 {
		t.Fatal("revoked project still granted")
	}
	cfg.Console.Projects = map[string]projectRule{q.Image: {q.AppName, q.TeamID, q.BundleID, q.Permissions, hash("installer")}}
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
	if _, e := testclient.Call(t, f.c, "mac_test.console", ref); e == nil || !strings.Contains(e.Message, "installer") {
		t.Fatal("revised installer not checked")
	}
	cfg.Console.Projects[q.Image] = original
	save()
	link = info()
	write(t, filepath.Join(f.root, "sharing"), "")
	status = start()
	write(t, filepath.Join(f.root, "fake/done"), "")
	idle()
	inv = f.inventory(t)
	if len(inv.Pending) != 1 || inv.Pending[0].Failure != "screen_sharing_disabled" || inv.Images[q.Image].Image != previous || !absent(filepath.Join(f.root, "fake/launched")) {
		t.Fatalf("unsafe refresh: %+v", inv.Pending)
	}
	status = start()
	c := viewer()
	outageAtDone.Store(&req.preparation)
	write(t, filepath.Join(f.root, "fake/done"), "")
	select {
	case <-finalLookup:
		listenerClosed()
	case <-time.After(6 * time.Second):
		t.Fatal("missing final Done lookup")
	}
	refused(c)
	idle()
	outageAtDone.Store(nil)
	if inv := f.inventory(t); inv.Pending[0].Failure != "jump_authorization_unavailable" || !absent(filepath.Join(f.root, "fake/confirmed")) {
		t.Fatal("persistent identity outage did not block sealing")
	}
	rawNode.Store("nLaptop")
	for _, identity := range []*atomic.Value{&rawNode, &node} {
		status = start()
		c = viewer()
		identity.Store("nBuilder")
		c.SetReadDeadline(time.Now().Add(7 * time.Second))
		var b [1]byte
		if n, e := c.Read(b[:]); n != 0 || e == nil || os.IsTimeout(e) {
			t.Fatal("revoked connection survived")
		}
		if info().Jump.State == "rechecking" {
			t.Fatal("an explicit refusal must end the attempt without retrying")
		}
		idle()
		if inv := f.inventory(t); inv.Pending[0].Failure != "jump_authorization_lost" {
			t.Fatal("missing authorization failure")
		}
		identity.Store("nLaptop")
	}

	// A healthy address alone is insufficient if the receiver changed
	// during the outage, even with the original owner and viewer IDs.
	status = start()
	addressOutage(viewer())
	receiver.Store("nReplacement")
	warning.Store(false)
	idle()
	if inv := f.inventory(t); inv.Pending[0].Failure != "jump_authorization_lost" || inv.Images[q.Image].Image != previous {
		t.Fatal("accepted a different receiver after address recovery")
	}
	receiver.Store("nMac")

	// Remove the second device during its final WhoIs, after the initial
	// policy check. The handoff must not report success or transfer control.
	status = start()
	c = viewer()
	cfg.Console.Nodes = []string{"nLaptop"}
	write(t, f.policyFile+".revoked", encode(cfg))
	revokePhone.Store(true)
	node.Store("nPhone")
	request("handoff", origin, status.Attempt, 409)
	if revokePhone.Load() {
		t.Fatal("handoff never rechecked the requesting device")
	}
	idle()
	refused(c)
	if inv := f.inventory(t); inv.Pending[0].Failure != "jump_authorization_lost" {
		t.Fatal("policy change did not close the attempt")
	}
	cfg.Console.Nodes = []string{"nPhone", "nLaptop"}
	save()
	rawNode.Store("nPhone")

	// Done closes the port before the last identity lookup. Change the
	// policy during that lookup and require refusal before guest confirmation.
	status = start()
	cfg.Console.Nodes = []string{"nLaptop"}
	write(t, f.policyFile+".revoked", encode(cfg))
	revokeAtDone.Store(&req.preparation)
	write(t, filepath.Join(f.root, "fake/done"), "")
	idle()
	if revokeAtDone.Load() != nil || revokePhone.Load() || !absent(filepath.Join(f.root, "fake/confirmed")) {
		t.Fatal("Done did not reject revocation during the final lookup")
	}
	if inv := f.inventory(t); inv.Pending[0].Failure != "jump_authorization_lost" || inv.Images[q.Image].Image != previous {
		t.Fatal("revocation at Done lost the failure reason or prior approval")
	}
	cfg.Console.Nodes = []string{"nPhone", "nLaptop"}
	save()

	h.jumpLimit = time.Second
	status = start()
	c = viewer()
	refused(c)
	if time.Now().Before(*status.Expires) {
		t.Fatal("viewer disconnected before published expiry")
	}
	idle()
	h.jumpLimit = 0
	if inv := f.inventory(t); len(inv.Pending) != 1 || inv.Pending[0].Failure != "jump_expired" || inv.Pending[0].ID != req.ID {
		t.Fatal("expiry lost request or recovery guidance")
	}
	status = start()
	c = viewer()
	if _, e := testclient.Call(t, f.c, "mac_test.cancel_preparation", ref); e != nil {
		t.Fatal(e)
	}
	refused(c)
	idle()
	request("", "", "", 404)
	if inv := f.inventory(t); len(inv.Pending) != 0 || inv.Images[q.Image].Image != previous {
		t.Fatal("cancellation lost previous approval")
	}

	if !absent(filepath.Join(f.root, requestDir, req.ID+".zip")) {
		t.Fatal("canceled request retained its ZIP")
	}

	// The preserved digest must still boot and pass a different signed build.
	if err := os.RemoveAll(filepath.Join(f.root, "fake")); err != nil {
		t.Fatal(err)
	}
	p := prepareFakeApp(t, f)
	write(t, filepath.Join(f.root, "fake/shutdown"), "")
	cfg.Console.SHA256, cfg.Console.Jump = hash("legacy"), nil
	save()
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
	cfg.Console.Jump = seed
	save()
	q.Artifact = &p.Artifact
	retry := f.prepareForTest(t, q, "console_eligible")
	if retry.ID == req.ID || retry.Previous != previous {
		t.Fatal("retry lost prior activation or revived canceled request")
	}
	ref = encode(requestRef{h.id, retry.ID})
	link = info()
	if err := os.Remove(filepath.Join(f.root, "sharing")); err != nil {
		t.Fatal(err)
	}
	write(t, filepath.Join(f.root, "payload/disk.img"), "refreshed disk")
	status = start()
	write(t, filepath.Join(f.root, "fake/done"), "")
	idle()
	inv = f.inventory(t)
	active := inv.Images[q.Image].Image
	if active == previous || len(inv.Local) != 2 || !slices.Contains(inv.Local, active) || !slices.Contains(inv.Local, previous) ||
		len(inv.Pending) != 0 || inv.Active || !absent(h.workspace) {
		t.Fatalf("refresh retry failed: %+v", inv)
	}
	request("", "", "", 404)

	// A graceful service shutdown should give the same retry guidance as a crash.
	req = f.prepareForTest(t, q, "console_eligible")
	ref = encode(requestRef{h.id, req.ID})
	link = info()
	status = start()
	c = viewer()
	ts.Stop(t)
	refused(c)
	db, failure := h.records()
	if failure != nil || len(db.Requests) != 1 || db.Requests[0].ID != req.ID || db.Requests[0].Failure != "interrupted" || !absent(f.workspace) {
		t.Fatal("service shutdown did not preserve the interrupted request")
	}
}

func TestJumpFailureBeforeExpiry(t *testing.T) {
	j := &jumpSession{cancel: func() {}, expires: time.Now().Add(-time.Second)}
	j.stop()
	j.expire()
	if j.failure("interrupted") != "interrupted" {
		t.Fatal("timer overwrote an earlier failure")
	}
}

func TestJumpSeal(t *testing.T) {
	script := ownerScript("Demo.app", []string{"accessibility"}, true)
	for _, step := range []string{
		"Privacy_Accessibility", "click +, select $app", "Leave tart-guest-agent unchanged", `"$dir/done"`, `"$dir/confirmed"`,
		"remove org.atelier.jump || true\n",
		"disable system/com.apple.screensharing\n",
		"bootout system/com.apple.screensharing || true\n",
		`"$dir/sealed"`, `"$dir/shutdown"`, `/bin/rm -rf "$dir"`, "/bin/sync", "/sbin/shutdown",
	} {
		_, after, ok := strings.Cut(script, step)
		if !ok {
			t.Fatalf("missing or out of order: %s", step)
		}
		script = after
	}
	if strings.Contains(ownerScript("Demo.app", nil, false), "launchctl") {
		t.Fatal("changed local approval script")
	}

	const jobs = "PID\tStatus\tLabel\n"
	if !bridgeRemoved(jobs + "10 0 com.apple.agent") {
		t.Fatal("valid launchctl list refused")
	}
	for _, bad := range []string{"", jobs, jobs + "malformed job row", jobs + "- 0 org.atelier.jump"} {
		if bridgeRemoved(bad) {
			t.Fatal("bridge removal unconfirmed")
		}
	}
	for _, bad := range []string{"", `"com.apple.screensharing" => enabled`, `"com.apple.screensharing.agent" => disabled`} {
		if sharingDisabled.MatchString(bad) {
			t.Fatal("sharing disablement unconfirmed")
		}
	}
	const header = "Proto Recv-Q Send-Q Local Address Foreign Address (state)\n"
	const end = "\nnetstat-ok"
	for _, bad := range []string{
		"", header, "Active Internet connections (including servers)" + end, "netstat failed" + end, "warning\n" + header + end,
		"Local Address Foreign Address" + end, header + "tcp4 0 0" + end,
		header + "tcp46 0 0 *.5900 *.* LISTEN" + end,
		header + "tcp6 0 0 ::1.5900 ::1.55555 ESTABLISHED" + end,
	} {
		if screenPortClosed(bad) {
			t.Fatal("Screen Sharing port closure unconfirmed")
		}
	}
	if !screenPortClosed("netstat-ok") {
		t.Fatal("macOS omits the header when no TCP sockets exist")
	}
	if !screenPortClosed("Active Internet connections (including servers)\n" + header + "tcp4 0 0 127.0.0.1.5900 127.0.0.1.55555 TIME_WAIT" + end) {
		t.Fatal("inactive socket blocked shutdown")
	}
}
