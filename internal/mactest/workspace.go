package mactest

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
	"syscall"
)

// Tart 2.43.0 VMDirectory.clone copies only these files for a stopped,
// standalone Mac. Keep descriptors so an unlinked inode cannot be reused.
var vmNames = [...]string{"config.json", "nvram.bin", "disk.img"}

type vmFiles struct {
	dir   *os.Root
	files [len(vmNames)]*os.File
	// A verified candidate must stay unchanged while its probe runs.
	frozen [len(vmNames)]os.FileInfo
}

func (v *vmFiles) close() {
	for _, f := range v.files {
		if f != nil {
			f.Close()
		}
	}
	v.dir.Close()
}

func openMember(dir *os.Root, name string) (*os.File, error) {
	before, err := dir.Lstat(name)
	if err != nil || !regular(before) {
		return nil, os.ErrInvalid
	}
	f, err := dir.OpenFile(name, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	pinned, err := f.Stat()
	if err != nil || !os.SameFile(before, pinned) || !regular(pinned) {
		f.Close()
		return nil, os.ErrInvalid
	}
	return f, nil
}

func sameDir(dir *os.Root) bool {
	pinned, err := dir.Stat(".")
	current, e := os.Lstat(dir.Name())
	return err == nil && e == nil && current.IsDir() && os.SameFile(pinned, current)
}

// A missing descriptor means the clone has not created this member yet.
// Never adopt an entry just because it has the expected name or layout.
func (v *vmFiles) bound() bool {
	if !sameDir(v.dir) {
		return false
	}
	for _, name := range []string{"state.vzvmsave", "manifest.json", "overlay.asif"} {
		if _, err := v.dir.Lstat(name); !os.IsNotExist(err) {
			return false
		}
	}
	for i, f := range v.files {
		current, err := v.dir.Lstat(vmNames[i])
		if f == nil {
			if !os.IsNotExist(err) {
				return false
			}
			continue
		}
		pinned, e := f.Stat()
		if err != nil || e != nil || !regular(current) || !os.SameFile(pinned, current) {
			return false
		}
		// An in-place edit can restore size and mtime without changing
		// the inode. Check the status change time of every frozen member.
		if before := v.frozen[i]; before != nil {
			if before.Mode() != current.Mode() || before.Size() != current.Size() || !before.ModTime().Equal(current.ModTime()) ||
				changeTime(before.Sys().(*syscall.Stat_t)) != changeTime(current.Sys().(*syscall.Stat_t)) {
				return false
			}
		}
	}
	return true
}

// Tart takes paths. Check all bindings on each dispatch and on return.
// Once lost, ownership cannot be restored by putting an old name back.
type workspace struct {
	jump, verifySharingOff bool
	vsock                  os.FileInfo
	viewer                 *viewer
	consoleHome            *os.Root
	recovering             bool
	recordSocket           func() bool
	supervised             bool
	attended               bool
	app                    string
	*host
	dir, vms    *os.Root
	scratch     [2]*os.Root
	base, probe *vmFiles
	runCtx      context.Context
	socket      os.FileInfo
	lost        bool
	cancel      context.CancelFunc
}

// Tart creates control.sock during boot and can leave it on exit. Only
// remove a socket observed during this run, never a later replacement.
func (w *workspace) socketBound() bool {
	return w.boundSocket("control.sock", &w.socket) && (!w.jump || w.boundSocket(jumpSocket, &w.vsock))
}
func (w *workspace) boundSocket(name string, pin *os.FileInfo) bool {
	info, err := w.probe.dir.Lstat(name)
	if os.IsNotExist(err) {
		return true
	}
	if err != nil || info.Mode()&os.ModeSocket == 0 || !singleLink(info) {
		return false
	}
	if *pin == nil && w.runCtx != nil {
		if w.runCtx.Err() != nil {
			// A canceled probe can return during shutdown. Cleanup checks
			// the pre-interrupt identity once the run has been reaped.
			return true
		}
		*pin = info
		if w.recordSocket != nil && !w.recordSocket() {
			return false
		}
	}
	return *pin != nil && os.SameFile(*pin, info)
}

func (w *workspace) owned() bool {
	if w.lost {
		return false
	}
	ok := sameDir(w.dir) && sameDir(w.vms) && (w.recovering || w.base.bound()) && w.probe.bound() && w.socketBound()
	// Tart garbage-collects tmp on command startup. This validation
	// never stages anything there, so leave unexpected entries alone.
	for _, d := range w.scratch {
		if d == nil || !sameDir(d) {
			ok = false
			break
		}
		if entries, err := fs.ReadDir(d.FS(), "."); err != nil || len(entries) != 0 {
			ok = false
			break
		}
	}
	if !ok {
		w.lost = true
		w.cancel()
		return false
	}
	return true
}

func (w *workspace) clone(ctx context.Context) bool {
	for i, name := range []string{"tmp", "cache"} {
		if !sameDir(w.dir) || w.dir.Mkdir(name, 0700) != nil {
			return false
		}
		d, err := w.dir.OpenRoot(name)
		if err != nil {
			return false
		}
		w.scratch[i] = d
	}
	if !sameDir(w.vms) || w.vms.Mkdir("probe", 0700) != nil {
		return false
	}
	dir, err := w.vms.OpenRoot("probe")
	if err != nil {
		return false
	}
	w.probe = &vmFiles{dir: dir}
	for i, name := range vmNames {
		if ctx.Err() != nil || !w.owned() {
			return false
		}
		f, err := w.cloneFile(w.base.files[i], dir, name)
		if err == nil {
			w.probe.files[i] = f
		}
		if !w.owned() || err != nil || f == nil {
			return false
		}
	}
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil || len(entries) != len(vmNames) {
		w.lost = true
		return false
	}
	return true
}

func (w *workspace) cleanup() bool {
	defer w.dir.Close()
	for _, d := range w.scratch {
		if d != nil {
			defer d.Close()
		}
	}
	if w.vms != nil {
		defer w.vms.Close()
	}
	if w.probe != nil {
		defer w.probe.close()
		if !w.removeProbe() {
			return false
		}
	}
	if w.vms != nil && (!sameDir(w.vms) || w.dir.Remove("vms") != nil) {
		return false
	}
	for _, d := range w.scratch {
		if d != nil && (!sameDir(d) || w.dir.Remove(filepath.Base(d.Name())) != nil) {
			return false
		}
	}
	// Cancellation can precede creation of vms. Only remove the same,
	// empty directory that this job reserved, never a replacement.
	return sameDir(w.dir) && os.Remove(w.workspace) == nil && absent(w.workspace)
}

// Remove only pinned members. Unexpected files block nonrecursive
// directory removal and remain available for operator inspection.
func (w *workspace) removeProbe() bool {
	if !w.owned() {
		return false
	}
	if w.vsock != nil {
		if err := w.probe.dir.Remove(jumpSocket); err != nil && !os.IsNotExist(err) {
			return false
		}
		w.vsock = nil
	}
	if w.socket != nil {
		if err := w.probe.dir.Remove("control.sock"); err != nil && !os.IsNotExist(err) {
			return false
		}
		w.socket = nil
	}
	for i, f := range w.probe.files {
		if f == nil {
			continue
		}
		if !w.owned() || w.probe.dir.Remove(vmNames[i]) != nil {
			return false
		}
		f.Close()
		w.probe.files[i] = nil
	}
	return w.owned() && w.vms.Remove("probe") == nil
}
