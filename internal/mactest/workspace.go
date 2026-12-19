package mactest

import (
	"context"
	"io/fs"
	"os"
	"path/filepath"
)

// Keep open handles to the directories this job owns. Tart takes paths,
// so check their bindings on each dispatch and on return. Once lost,
// ownership cannot be restored by putting an old name back.
type workspace struct {
	*host
	dir, vms, probe *os.Root
	source          os.FileInfo
	base            string
	lost            bool
	cancel          context.CancelFunc
}

func sameDir(dir *os.Root) bool {
	pinned, err := dir.Stat(".")
	current, e := os.Lstat(dir.Name())
	return err == nil && e == nil && current.IsDir() && os.SameFile(pinned, current)
}

func (w *workspace) owned() bool {
	if w.lost {
		return false
	}
	ok := sameDir(w.dir) && sameDir(w.vms) && (w.probe == nil || sameDir(w.probe))
	link, err := w.vms.Lstat("source")
	if w.source != nil {
		target, e := w.vms.Readlink("source")
		ok = ok && err == nil && os.SameFile(w.source, link) && e == nil && target == w.base
	} else {
		ok = ok && os.IsNotExist(err)
	}
	if !ok {
		w.lost = true
		w.cancel()
	}
	return ok
}

func (w *workspace) clone(ctx context.Context, base string) bool {
	if !w.owned() || w.vms.Symlink(base, "source") != nil {
		return false
	}
	source, err := w.vms.Lstat("source")
	if err != nil || source.Mode()&os.ModeSymlink == 0 {
		return false
	}
	w.source, w.base = source, base
	if _, err := w.vms.Lstat("probe"); !os.IsNotExist(err) {
		return false
	}
	_, ok := w.call(ctx, "clone", "source", "probe")
	if !w.owned() || w.vms.Remove("source") != nil {
		return false
	}
	w.source = nil

	// A failed clone can still have published a complete VM. Only pin a
	// standalone directory in the original vms directory, never a symlink.
	info, err := w.vms.Lstat("probe")
	if err != nil || !info.IsDir() {
		return false
	}
	probe, err := w.vms.OpenRoot("probe")
	if err != nil {
		return false
	}
	w.probe = probe
	pinned, err := probe.Stat(".")
	if err != nil || !os.SameFile(info, pinned) || !w.owned() {
		w.lost = true
		return false
	}
	// Tart 2.43.0 copies exactly these three files from a stopped base.
	entries, err := fs.ReadDir(probe.FS(), ".")
	if err != nil || len(entries) != 3 {
		w.lost = true
		return false
	}
	for _, name := range []string{"config.json", "disk.img", "nvram.bin"} {
		file, err := probe.Lstat(name)
		src, srcErr := os.Lstat(filepath.Join(base, name))
		if err != nil || srcErr != nil || !regular(file) || !regular(src) || os.SameFile(src, file) {
			w.lost = true
			return false
		}
	}
	return ok
}

// Clear children relative to a pinned directory. Never recursively remove
// the workspace, vms or probe by a path that could name a replacement.
func clearChildren(dir *os.Root) bool {
	entries, err := fs.ReadDir(dir.FS(), ".")
	if err != nil {
		return false
	}
	for _, entry := range entries {
		if entry.Name() == "vms" || dir.RemoveAll(entry.Name()) != nil {
			return false
		}
	}
	return true
}

func (w *workspace) cleanup() bool {
	defer w.dir.Close()
	if w.vms == nil {
		return false
	}
	defer w.vms.Close()
	if w.probe != nil {
		defer w.probe.Close()
	}
	if !w.owned() {
		return false
	}
	if w.probe != nil && (!clearChildren(w.probe) || !w.owned() || w.vms.Remove("probe") != nil) {
		return false
	}
	return sameDir(w.vms) && w.dir.Remove("vms") == nil && clearChildren(w.dir) && sameDir(w.dir) && os.Remove(w.workspace) == nil && absent(w.workspace)
}
