package mactest

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	"github.com/jeremytondo/atelier/internal/server"
)

const jumpMode networkMode = "jump-offline"
const jumpSocket = "vsock-15900.sock"
const jumpWindow = 8 * time.Minute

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
	s          *server.Server
	host       *host
	attempt    string
	ctx        context.Context
	cancel     context.CancelFunc
	cfg        policy
	mu         sync.Mutex
	controller context.Context
	listener   net.Listener
	expires    time.Time
	current    *jumpConnection
	closed     bool
	timer      *time.Timer
	request    preparation
}

type jumpConnection struct {
	client, guest net.Conn
	authorized    func(context.Context) bool
}

func (c *jumpConnection) close() {
	c.client.Close()
	if c.guest != nil {
		c.guest.Close()
	}
}

func newJumpSession(s *server.Server, h *host, ctx context.Context, cfg policy, req preparation) *jumpSession {
	// Keep only the verified identity across browser disconnects. Job
	// shutdown, revocation and a hard deadline own the new lifetime.
	owner := context.WithoutCancel(ctx)
	life, cancel := context.WithCancel(owner)
	return &jumpSession{s: s, host: h, attempt: rand.Text(), ctx: life, cancel: cancel, controller: owner, cfg: cfg, request: req}
}

func (j *jumpSession) expired() bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	return !j.expires.IsZero() && !time.Now().Before(j.expires)
}

func (j *jumpSession) stop() {
	j.mu.Lock()
	defer j.mu.Unlock()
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
	if j.current != nil {
		j.current.close()
	}
}

func (j *jumpSession) authorized() bool {
	j.mu.Lock()
	owner, c := j.controller, j.current
	var auth func(context.Context) bool
	if c != nil {
		auth = c.authorized
	}
	j.mu.Unlock()
	cfg, ok := j.host.policy()
	if !ok || !cfg.equal(j.cfg) || j.ctx.Err() != nil {
		return false
	}
	ownerOK := j.s.ConsoleAuthorized(owner)
	viewerOK := auth == nil || auth(j.ctx)
	j.mu.Lock()
	defer j.mu.Unlock()
	return !j.closed && (ownerOK || owner != j.controller) && (viewerOK || c != j.current)
}

func (j *jumpSession) watch() {
	tick := time.NewTicker(3 * time.Second)
	defer tick.Stop()
	for {
		select {
		case <-j.ctx.Done():
			return
		case <-tick.C:
			if !j.authorized() {
				j.stop()
				return
			}
		}
	}
}

func (j *jumpSession) handoff(ctx context.Context, attempt string) bool {
	j.mu.Lock()
	defer j.mu.Unlock()
	if j.closed || j.listener == nil || attempt != j.attempt || !time.Now().Before(j.expires) {
		return false
	}
	j.controller = context.WithoutCancel(ctx)
	if j.current != nil {
		j.current.close()
		j.current = nil
	}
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
	ap, err := netip.ParseAddrPort(j.s.ConsoleAddress())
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
	j.expires = time.Now().UTC().Add(jumpWindow)
	if end, ok := ctx.Deadline(); ok && end.Before(j.expires) {
		j.expires = end
	}
	j.timer = time.AfterFunc(time.Until(j.expires), j.stop)
	go j.serve(ln, path, w.vsock)
	return true
}

func (j *jumpSession) serve(ln net.Listener, path string, pin os.FileInfo) {
	defer j.stop()
	for {
		client, err := ln.Accept()
		if err != nil {
			return
		}
		j.mu.Lock()
		if j.closed || j.current != nil || !time.Now().Before(j.expires) {
			j.mu.Unlock()
			client.Close()
			continue
		}
		// Reserve before WhoIs, so even an in-flight admission is closed by
		// handoff or cancellation. The accept loop never waits on a viewer.
		c := &jumpConnection{client: client}
		j.current = c
		owner := j.controller
		j.mu.Unlock()
		go j.forward(owner, c, path, pin)
	}
}

func (j *jumpSession) forward(owner context.Context, c *jumpConnection, path string, pin os.FileInfo) {
	defer func() {
		j.mu.Lock()
		defer j.mu.Unlock()
		c.close()
		if j.current == c {
			j.current = nil
		}
	}()
	auth := j.s.ConsoleViewer(owner, c.client)
	if cfg, ok := j.host.policy(); !ok || !cfg.equal(j.cfg) {
		j.stop()
		return
	}
	j.mu.Lock()
	if auth == nil || j.closed || j.current != c {
		j.mu.Unlock()
		return
	}
	c.authorized = auth
	j.mu.Unlock()
	matches := func() bool {
		info, err := os.Lstat(path)
		return err == nil && os.SameFile(pin, info) && singleLink(info)
	}
	if !matches() {
		j.stop()
		return
	}
	guest, err := (&net.Dialer{Timeout: 2 * time.Second}).DialContext(j.ctx, "unix", path)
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
const sealJump = `/bin/launchctl remove org.atelier.jump
/usr/bin/sudo -n /bin/launchctl disable system/com.apple.screensharing
/usr/bin/sudo -n /bin/launchctl bootout system/com.apple.screensharing
/usr/bin/touch "$dir/sealed"
while [[ ! -e "$dir/shutdown" ]]; do /bin/sleep 1; done
`

// Require positive evidence of persistent disablement and inspect all
// TCP listeners, including wildcard and IPv6, before accepting a clone.
func (w *workspace) sharingOff(ctx context.Context) bool {
	disabled, ok := w.guest(ctx, "/bin/launchctl", "print-disabled", "system")
	if !ok || !sharingDisabled.MatchString(disabled) {
		return false
	}
	table, ok := w.guest(ctx, "/usr/sbin/netstat", "-an", "-p", "tcp")
	if !ok || !strings.Contains(table, "Local Address") || !strings.Contains(table, "Foreign Address") {
		return false
	}
	for line := range strings.SplitSeq(table, "\n") {
		fields := strings.Fields(line)
		if len(fields) > 0 && strings.HasPrefix(fields[0], "tcp") && (len(fields) < 5 || (strings.HasSuffix(fields[3], ".5900") && fields[len(fields)-1] != "TIME_WAIT")) {
			return false
		}
	}
	return true
}

var rfbHeader = regexp.MustCompile(`^RFB [0-9]{3}\.[0-9]{3}\n$`)
var sharingDisabled = regexp.MustCompile(`(?m)^\s*"com\.apple\.screensharing"\s*=>\s*disabled\s*$`)
