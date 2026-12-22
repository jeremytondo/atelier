package mactest

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// The history record binds this exact job to the clone's directory and
// member identities. Size and timestamps of disk contents change on boot.
// APFS creation time distinguishes reuse of a released inode.
func fingerprint(id string, entries ...os.FileInfo) string {
	sum := sha256.New()
	fmt.Fprintln(sum, id)
	for _, info := range entries {
		st, ok := info.Sys().(*syscall.Stat_t)
		if !ok || int(st.Uid) != os.Geteuid() {
			return ""
		}
		fmt.Fprintln(sum, st.Dev, st.Ino, created(st), info.Mode())
	}
	return fmt.Sprintf("%x", sum.Sum(nil))
}

func (w *workspace) binding(id string) string {
	var entries []os.FileInfo
	for _, d := range []*os.Root{w.dir, w.vms, w.probe.dir, w.scratch[0], w.scratch[1]} {
		info, err := d.Stat(".")
		if err != nil || !sameDir(d) || info.Mode().Perm() != 0700 {
			return ""
		}
		entries = append(entries, info)
	}
	for _, f := range w.probe.files {
		info, err := f.Stat()
		if err != nil || !regular(info) {
			return ""
		}
		entries = append(entries, info)
	}
	return fingerprint(id, entries...)
}

func (w *workspace) record(j *job.Job, r *result) bool {
	r.Session.Clone = w.binding(j.ID())
	w.recordSocket = func() bool {
		if w.socket != nil {
			r.Session.Socket = fingerprint(j.ID(), w.socket)
			if r.Session.Socket == "" {
				return false
			}
		}
		if w.vsock != nil {
			r.Session.VSock = fingerprint(j.ID(), w.vsock)
			if r.Session.VSock == "" {
				return false
			}
		}
		return j.Checkpoint(*r) == nil
	}
	return r.Session.Clone != "" && j.Checkpoint(*r) == nil
}

func (h *host) recover(ctx context.Context, snap job.Snapshot) job.HistoricalResult {
	var r result
	if json.Unmarshal(snap.Result, &r) != nil || r.Session == nil || snap.HostID != h.id || !h.supported {
		return nil
	}
	r.Failed = "interrupted"
	r.Session.Ready = false
	if last := r.Session.Last; last != nil && last.Outcome == "pending" {
		last.Outcome = "unknown"
	}
	r.Clean = false
	r.CleanupError = "Interrupted session. Inspect ~/.tart/atelier-validation and confirm process and clone ownership locally. Do not replay"
	if r.Session.Clone != "" && h.reclaim(ctx, snap.JobID, r.Session) {
		r.Clean = true
		r.CleanupError = ""
	}
	if snap.Kind == attend {
		if err := h.recordFailure(r.Session.RequestBinding, "interrupted"); err != nil {
			r.Clean = false
			r.CleanupError = strings.TrimSpace(r.CleanupError + " " + err.Message)
		}
		if advice := h.preparationResidue(); advice != "" {
			r.Clean = false
			r.CleanupError = strings.TrimSpace(r.CleanupError + " " + advice)
		}
	}
	return r
}

// Job history never needs the private link or request ID. Only update
// the exact still-pending request, even after cancellation and replacement.
func (r preparation) binding() string {
	return fmt.Sprintf("%x", sha256.Sum256([]byte(attend+":"+r.ID)))
}

// During startup recovery or under admission.
func (h *host) recordFailure(binding, reason string) *rpc.Error {
	if binding == "" {
		return nil // Older history cannot identify a request.
	}
	db, err := h.records()
	if err != nil {
		return err
	}
	for i, r := range db.Requests {
		if r.binding() == binding {
			db.Requests[i].Failure = reason
			return h.saveRecords(db)
		}
	}
	return nil
}

// Only current residue blocks preparation. Historical cleanup warnings
// still belong in the local job result after an operator resolves them.
func (h *host) cleanupAdvice(db records) string {
	var advice string
	if !h.active {
		if !absent(h.workspace) {
			advice = "Inspect ~/.tart/atelier-validation locally. Confirm the guest stopped and preserve unknown files before retrying. "
		}
		if !absent(h.stage) {
			advice += "Inspect ~/.tart/atelier-pull locally before retrying. "
		}
	}
	if h.installing == "" {
		advice += h.preparationResidue()
	}
	return strings.TrimSpace(advice + " " + h.requestResidue(db))
}

// Called during restart or while no preparation is active. A crash can
// leave a stopped snapshot or a pre-upgrade helper home outside the clone.
func (h *host) preparationResidue() string {
	const advice = "Inspect ~/.tart/atelier-console-* and ~/.tart/atelier-preparation-* locally. Confirm any previous preparation has stopped and preserve unknown files"
	entries, err := os.ReadDir(filepath.Dir(h.workspace))
	if err != nil && !os.IsNotExist(err) {
		return advice
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), "atelier-console-") || strings.HasPrefix(entry.Name(), "atelier-preparation-") {
			return advice
		}
	}
	return ""
}

// Wait briefly for the pipe supervisor, then require both its inherited
// lock and the absence of Tart's config write lock. Never infer liveness
// from a PID, a socket pathname, or the mere presence of a directory.
func (h *host) reclaim(ctx context.Context, id string, s *session) bool {
	handedOff := false
	var dirs [4]*os.Root
	for i, name := range []string{"", "vms", "tmp", "cache"} {
		d, err := os.OpenRoot(filepath.Join(h.workspace, name))
		if err != nil {
			return false
		}
		defer func() {
			if !handedOff {
				d.Close()
			}
		}()
		if !sameDir(d) {
			return false
		}
		dirs[i] = d
	}
	path := filepath.Join(h.workspace, "vms/probe")
	dir, err := os.OpenRoot(path)
	if err != nil {
		return false
	}
	defer dir.Close()
	var lock *os.File
	if !poll(ctx, 10*time.Second, func(context.Context) bool { lock = lockProbe(dir); return lock != nil }) {
		if lock != nil {
			lock.Close()
		}
		return false
	}
	defer lock.Close()
	probe := lockBase(path)
	if probe == nil {
		return false
	}
	defer func() {
		if !handedOff {
			probe.close()
		}
	}()
	w := &workspace{host: h, recovering: true, dir: dirs[0], vms: dirs[1], scratch: [2]*os.Root{dirs[2], dirs[3]}, probe: probe, cancel: func() {}}
	if !sameDir(dir) || w.binding(id) != s.Clone {
		return false
	}
	expected := len(vmNames)
	if socket, err := probe.dir.Lstat("control.sock"); err == nil {
		if s.Socket == "" || fingerprint(id, socket) != s.Socket {
			return false
		}
		w.socket = socket
		expected++
	} else if !os.IsNotExist(err) {
		return false
	}
	if socket, err := probe.dir.Lstat(jumpSocket); err == nil {
		if s.VSock == "" || fingerprint(id, socket) != s.VSock {
			return false
		}
		w.jump = true
		w.vsock = socket
		expected++
	} else if !os.IsNotExist(err) {
		return false
	}
	for d, n := range map[*os.Root]int{w.dir: 3, w.vms: 1, probe.dir: expected} {
		entries, err := fs.ReadDir(d.FS(), ".")
		if err != nil || len(entries) != n {
			return false
		}
	}
	if ctx.Err() != nil || !w.owned() {
		return false
	}
	handedOff = true
	return w.cleanup()
}
