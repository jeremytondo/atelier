package mactest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/server"
)

const jumpMode networkMode = "jump-offline"
const jumpSocket = "vsock-15900.sock"
const jumpWindow = 8 * time.Minute

// Leave identity capacity for HTTP controls and live reauthorization.
const maxJumpChecks = 4

// The owner prepares this separate, stopped derivative once per clean
// digest. It has no registry name, selectable manifest or ordinary mode.
type jumpPolicy struct {
	Bridge string `json:"bridge_sha256"`
	Clean  string `json:"clean_image"`
	Config string `json:"config_sha256"`
	NVRAM  string `json:"nvram_sha256"`
	Disk   string `json:"disk_sha256"`
}

func (p jumpPolicy) valid() bool {
	return digest.MatchString(p.Bridge) && registryImage(p.Clean) && digest.MatchString(p.Config) && digest.MatchString(p.NVRAM) && digest.MatchString(p.Disk)
}

func (h *host) bridge(p *jumpPolicy) []byte {
	f := openHomeFile(h.home, ".config", "atelier", "mac-test-jump")
	if f == nil {
		return nil
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil || !regular(st) || st.Mode().Perm() != 0700 || st.Size() < 1 || st.Size() > 1<<20 {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, 1<<20+1))
	sum := sha256.Sum256(data)
	if err != nil || int64(len(data)) != st.Size() || hex.EncodeToString(sum[:]) != p.Bridge {
		return nil
	}
	return data
}

func (h *host) seedPath() string {
	return filepath.Join(filepath.Dir(h.workspace), "atelier-jump-seed")
}

func (h *host) seedAvailable() bool {
	path := h.seedPath()
	if !ownedDir(filepath.Dir(path)) || !ownedDir(path) {
		return false
	}
	info, err := os.Lstat(path)
	if err != nil || info.Mode().Perm() != 0700 {
		return false
	}
	for _, name := range vmNames {
		st, e := os.Lstat(filepath.Join(path, name))
		if e != nil || !regular(st) {
			return false
		}
	}
	return true
}

type jumpListener func(context.Context, netip.AddrPort) (net.Listener, error)

type jumpSession struct {
	s                 *server.Server
	host              *host
	attempt, endpoint string
	ctx               context.Context
	cancel            context.CancelFunc
	cfg               policy
	mu                sync.Mutex
	controller        context.Context
	listener          net.Listener
	expires           time.Time
	checking          map[*jumpConnection]bool
	current           *jumpConnection
	recheck           sync.Mutex
	paused, finishing bool
	reason            string
	closed            bool
	timer             *time.Timer
	request           preparation
}

type jumpConnection struct {
	cancel        context.CancelFunc
	client, guest net.Conn
	access        func(context.Context) int
}

func (c *jumpConnection) close() {
	c.cancel()
	c.client.Close()
	if c.guest != nil {
		c.guest.Close()
	}
}

func newJumpSession(s *server.Server, h *host, ctx context.Context, cfg policy, req preparation, endpoint string) *jumpSession {
	// Keep only the verified identity across browser disconnects. Job
	// shutdown, revocation and a hard deadline own the new lifetime.
	owner := context.WithoutCancel(ctx)
	life, cancel := context.WithCancel(owner)
	return &jumpSession{s: s, host: h, attempt: rand.Text(), endpoint: endpoint, ctx: life, cancel: cancel, checking: make(map[*jumpConnection]bool), controller: owner, cfg: cfg, request: req}
}

func (j *jumpSession) failure(step string) string {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.reason != "" {
		return j.reason
	}
	return step
}

func (j *jumpSession) expire() { j.stopWithReason("jump_expired") }

func (j *jumpSession) stopWithReason(reason string) {
	j.mu.Lock()
	defer j.mu.Unlock()
	if !j.closed {
		j.reason = reason
		j.stopLocked()
	}
}

func (j *jumpSession) stop() { j.stopWithReason("") }

func (j *jumpSession) stopLocked() {
	if j.closed {
		return
	}
	j.closed = true
	j.cancel()
	if j.timer != nil {
		j.timer.Stop()
	}
	if j.listener != nil {
		j.listener.Close()
	}
	j.dropViewers()
}

// Called with mu held. Invalidate slow verifications even if they return
// success after the winner leaves or the controller changes.
func (j *jumpSession) dropViewers() {
	for c := range j.checking {
		delete(j.checking, c)
		c.close()
	}
	if j.current != nil {
		j.current.close()
		j.current = nil
	}
}

func (j *jumpSession) authorized() bool { return j.verify(false) }

// Serialize periodic checks with Done. A lookup outage disconnects all
// streams immediately. Retry the same bindings with access suspended,
// including when the owner has already asked to seal the guest.
func (j *jumpSession) verify(done bool) bool {
	j.recheck.Lock()
	defer j.recheck.Unlock()
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed || j.finishing {
		return false
	}
	owner, c := j.controller, j.current
	if done {
		j.finishing = true
		j.listener.Close()
		j.dropViewers()
	}
	ctx, cancel := context.WithTimeout(owner, 8*time.Second)
	defer cancel()
	defer context.AfterFunc(j.ctx, cancel)()
	for {
		j.mu.Unlock()
		cfg, ok := j.host.policy()
		status := http.StatusForbidden
		if ok && cfg.equal(j.cfg) {
			status = j.s.ConsoleAccess(ctx)
			if status == http.StatusOK && c != nil {
				status = c.access(ctx)
			}
		}
		j.mu.Lock()
		if j.closed {
			return false
		}
		// Shutdown cancels the server before closing its listener. The
		// address watcher can observe that close before job cancellation.
		if j.s.Context().Err() != nil {
			j.reason = "interrupted"
			j.stopLocked()
			return false
		}
		if owner != j.controller {
			return true // freshly authorized handoff
		}
		if status == http.StatusOK && ctx.Err() == nil {
			j.paused = false
			return true
		}
		if status != http.StatusServiceUnavailable || ctx.Err() != nil {
			j.reason = "jump_authorization_unavailable"
			if status == http.StatusForbidden {
				j.reason = "jump_authorization_lost"
			}
			j.stopLocked()
			return false
		}
		j.paused = true
		j.dropViewers()
		j.s.RefreshConsoleAddress()
		j.mu.Unlock()
		select {
		case <-ctx.Done():
		case <-time.After(time.Second):
		}
		j.mu.Lock()
	}
}

func (j *jumpSession) watch() {
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	changed := j.s.ConsoleChanges()
	for {
		select {
		case <-j.ctx.Done():
			return
		case <-tick.C:
		case <-changed:
			changed = j.s.ConsoleChanges()
		}
		if !j.authorized() {
			return
		}
	}
}

func (j *jumpSession) handoff(ctx context.Context, attempt string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed || j.paused || j.finishing || j.listener == nil || attempt != j.attempt || j.s.ConsoleAddress() != j.endpoint || !time.Now().Before(j.expires) {
		return false
	}
	j.controller = context.WithoutCancel(ctx)
	j.dropViewers()
	return true
}

// Consume one connection to prove the private guest path answers RFB
// before publishing readiness. A real viewer gets a new, opaque stream.
func (w *workspace) openJump(ctx context.Context, j *jumpSession) bool {
	path := filepath.Join(w.probe.dir.Name(), jumpSocket)
	if !poll(ctx, 20*time.Second, func(ctx context.Context) bool {
		if !w.owned() || w.vsock == nil {
			return false
		}
		c, err := (&net.Dialer{Timeout: time.Second}).DialContext(ctx, "unix", path)
		if err != nil {
			return false
		}
		defer c.Close()
		c.SetReadDeadline(time.Now().Add(2 * time.Second))
		var header [12]byte
		_, err = io.ReadFull(c, header[:])
		return err == nil && rfbHeader.Match(header[:])
	}) || !w.owned() || !j.authorized() {
		return false
	}
	ap, err := netip.ParseAddrPort(j.endpoint)
	if err != nil || !ap.Addr().Is4() {
		return false
	}
	ln, err := w.listenJump(ctx, netip.AddrPortFrom(ap.Addr(), 15900))
	if err != nil {
		return false
	}
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed || ctx.Err() != nil {
		ln.Close()
		return false
	}
	j.listener = ln
	limit := jumpWindow
	if w.jumpLimit > 0 && w.jumpLimit < limit {
		limit = w.jumpLimit
	}
	j.expires = time.Now().UTC().Add(limit)
	if end, ok := ctx.Deadline(); ok && end.Before(j.expires) {
		j.expires = end
	}
	j.timer = time.AfterFunc(time.Until(j.expires), j.expire)
	go j.serve(ln, path, w.vsock)
	return true
}

func (j *jumpSession) serve(ln net.Listener, path string, pin os.FileInfo) {
	for {
		client, err := ln.Accept()
		if err != nil {
			j.mu.Lock()
			if !j.finishing {
				j.stopLocked()
			}
			j.mu.Unlock()
			return
		}
		j.mu.Lock()
		if j.closed || j.paused || j.finishing || j.current != nil || len(j.checking) >= maxJumpChecks || !time.Now().Before(j.expires) {
			j.mu.Unlock()
			client.Close()
			continue
		}
		owner, cancel := context.WithCancel(j.controller)
		c := &jumpConnection{client: client, cancel: cancel}
		j.checking[c] = true
		j.mu.Unlock()
		go j.forward(owner, c, path, pin)
	}
}

func (j *jumpSession) forward(owner context.Context, c *jumpConnection, path string, pin os.FileInfo) {
	defer func() {
		j.mu.Lock()
		defer j.mu.Unlock()
		delete(j.checking, c)
		c.close()
		if j.current == c {
			j.current = nil
		}
	}()
	auth := j.s.ConsoleViewer(owner, c.client)
	if auth == nil {
		return
	}
	cfg, ok := j.host.policy()
	j.mu.Lock()
	if !j.checking[c] || j.s.ConsoleAddress() != j.endpoint || j.closed || j.paused || j.finishing || j.current != nil || !time.Now().Before(j.expires) {
		j.mu.Unlock()
		return
	}
	if !ok || !cfg.equal(j.cfg) {
		j.reason = "jump_authorization_lost"
		j.stopLocked()
		j.mu.Unlock()
		return
	}
	delete(j.checking, c)
	j.dropViewers()
	c.access = auth
	j.current = c
	j.mu.Unlock()
	matches := func() bool {
		info, err := os.Lstat(path)
		return err == nil && os.SameFile(pin, info) && singleLink(info)
	}
	if !matches() {
		j.stop()
		return
	}
	guest, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(owner, "unix", path)
	if err != nil {
		return
	}
	defer guest.Close()
	if !matches() {
		j.stop()
		return
	}
	j.mu.Lock()
	if j.closed || j.current != c {
		j.mu.Unlock()
		return
	}
	c.guest = guest
	j.mu.Unlock()
	go func() { io.Copy(guest, c.client); guest.Close() }()
	io.Copy(c.client, guest)
}

// Executed in the owner's Terminal after sudo -v and only once the
// service has closed the relay. No unattended password or sudoers rule.
const sealJump = `/bin/launchctl remove org.atelier.jump || true
/usr/bin/sudo -n /bin/launchctl disable system/com.apple.screensharing
/usr/bin/sudo -n /bin/launchctl bootout system/com.apple.screensharing || true
/usr/bin/touch "$dir/sealed"
while [[ ! -e "$dir/shutdown" ]]; do /bin/sleep 1; done
`

// launchd may already have removed a job or still be closing sockets.
// Require a readable job list without the bridge, persistent Screen
// Sharing disablement and no live Screen Sharing socket on either family.
func (w *workspace) sharingOff(ctx context.Context) bool {
	jobs, ok := w.guest(ctx, "/bin/launchctl", "list")
	if !ok || !bridgeRemoved(jobs) {
		return false
	}
	disabled, ok := w.guest(ctx, "/bin/launchctl", "print-disabled", "system")
	if !ok || !sharingDisabled.MatchString(disabled) {
		return false
	}
	// macOS prints nothing, including no header, on an offline guest
	// with zero TCP sockets. Require positive confirmation of completion
	// so missing output or a failed command cannot pass as an empty table.
	table, ok := w.guest(ctx, "/bin/sh", "-c", "/usr/sbin/netstat -an -p tcp 2>&1 && echo netstat-ok")
	return ok && screenPortClosed(table)
}

func bridgeRemoved(jobs string) bool {
	header, rows, ok := strings.Cut(jobs, "\n")
	if !ok || strings.Join(strings.Fields(header), " ") != "PID Status Label" || rows == "" {
		return false
	}
	for line := range strings.SplitSeq(rows, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 3 || fields[2] == "org.atelier.jump" {
			return false
		}
		for _, v := range fields[:2] {
			if _, err := strconv.Atoi(v); err != nil && v != "-" {
				return false
			}
		}
	}
	return true
}

func screenPortClosed(report string) bool {
	if report == "netstat-ok" {
		return true
	}
	table, complete := strings.CutSuffix(report, "\nnetstat-ok")
	if !complete {
		return false
	}
	header := false
	for line := range strings.SplitSeq(table, "\n") {
		fields := strings.Fields(line)
		if len(fields) == 0 {
			continue
		}
		if !header {
			if line == "Active Internet connections (including servers)" {
				continue
			}
			if strings.Join(fields, " ") != "Proto Recv-Q Send-Q Local Address Foreign Address (state)" {
				return false
			}
			header = true
			continue
		}
		if len(fields) < 6 || !strings.HasPrefix(fields[0], "tcp") || !strings.Contains(fields[3], ".") {
			return false
		}
		if strings.HasSuffix(fields[3], ".5900") && fields[5] != "TIME_WAIT" {
			return false
		}
	}
	return header
}

var rfbHeader = regexp.MustCompile(`^RFB [0-9]{3}\.[0-9]{3}\n$`)
var sharingDisabled = regexp.MustCompile(`(?m)^\s*"com\.apple\.screensharing"\s*=>\s*disabled\s*$`)
