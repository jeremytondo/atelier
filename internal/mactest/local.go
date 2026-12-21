package mactest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/jeremytondo/atelier/internal/rpc"
)

const localPrefix = "local:sha256:"
const localVM = "atelier-local-"

type localManifest struct {
	Requirements
	Clean    string               `json:"clean_image"`
	TeamID   string               `json:"team_id"`
	BundleID string               `json:"bundle_id"`
	Members  [len(vmNames)]string `json:"sha256"`
}

func (m *localManifest) matches(cfg policy, name string) bool {
	a := cfg.Approvals[name]
	return m != nil && m.Image == name && m.Clean == cfg.SessionImage && m.TeamID == a.TeamID && m.BundleID == a.BundleID && slices.Equal(m.Permissions, a.Checks)
}

func memberHashes(ctx context.Context, vm *vmFiles) ([len(vmNames)]string, bool) {
	var sums [len(vmNames)]string
	buf := make([]byte, 1<<20)
	for i, f := range vm.files {
		info, e := f.Stat()
		if e != nil || info.Size() == 0 {
			return sums, false
		}
		vm.frozen[i] = info
		hash := sha256.New()
		for off := int64(0); off < info.Size(); {
			if ctx.Err() != nil {
				return sums, false
			}
			size := min(int64(len(buf)), info.Size()-off)
			if _, err := io.ReadFull(io.NewSectionReader(f, off, size), buf[:size]); err != nil {
				return sums, false
			}
			hash.Write(buf[:size])
			off += size
		}
		sums[i] = hex.EncodeToString(hash.Sum(nil))
	}
	return sums, vm.bound()
}

// Only unselected, stopped, locally generated images explicitly retired
// in owner policy are removable. Never traverse an unexpected entry.
type removal struct {
	HostID string `json:"host_id"`
	Image  string `json:"image"`
}

func (h *host) removeImage(ctx context.Context, p removal) (removal, error) {
	h.admission.Lock()
	defer h.admission.Unlock()
	refuse := func() (removal, error) {
		return removal{}, rpc.NewError(rpc.CodeRefused, "pin an unused local digest in retire_image while idle. Check policy, pending requests, manifest and stopped VM before retrying")
	}
	cfg, e := h.sessionPolicy(ctx)
	if e != nil || h.active || p.HostID != h.id || !localImage(p.Image) || cfg.Retire != p.Image {
		return refuse()
	}
	for _, a := range cfg.Approvals {
		if a.Image == p.Image {
			return refuse()
		}
	}
	db, e := h.records()
	if e != nil {
		return removal{}, e
	}
	for _, r := range db.Requests {
		if r.Previous == p.Image {
			return refuse()
		}
	}
	parent := filepath.Dir(h.workspace)
	if !ownedDir(parent) || !ownedDir(filepath.Join(parent, "vms")) {
		return refuse()
	}
	root, err := os.OpenRoot(parent)
	if err != nil {
		return refuse()
	}
	defer root.Close()
	name := destination(p.Image)
	f, err := openMember(root, name+".json")
	if err != nil {
		return refuse()
	}
	defer f.Close()
	manifest := offlineManifest(root, p.Image)
	if manifest == nil {
		return refuse()
	}
	vm := lockBase(filepath.Join(parent, "vms", name))
	if vm == nil {
		return refuse()
	}
	defer vm.close()
	entries, err := os.ReadDir(vm.dir.Name())
	if err != nil || len(entries) != len(vmNames) || !manifest.matches(ctx, vm) {
		return refuse()
	}
	// Remove the directory from Tart's namespace before deleting members.
	// If interrupted preserve the unambiguous, private retirement directory.
	vms, err := root.Open("vms")
	if err != nil {
		return refuse()
	}
	defer vms.Close()
	dir, err := root.Open(".")
	if err != nil {
		return refuse()
	}
	defer dir.Close()
	retired := ".retired-" + name
	current, ok := h.policy()
	if !ok || !cfg.equal(current) || ctx.Err() != nil || !sameDir(root) || !vm.bound() || !sameMember(root, name+".json", f) || renameExclusive(int(vms.Fd()), name, int(dir.Fd()), retired) != nil {
		return refuse()
	}
	uncertain := rpc.NewError(rpc.CodeUnavailable, "retirement interrupted. Inspect ~/.tart/.retired-atelier-local-* and matching manifest. Preserve unknown files")
	same := func() bool {
		old, err := vm.dir.Stat(".")
		now, e := root.Lstat(retired)
		return err == nil && e == nil && os.SameFile(old, now) && sameDir(root)
	}
	for _, i := range []int{2, 1, 0} {
		if !same() || !sameMember(vm.dir, vmNames[i], vm.files[i]) || vm.dir.Remove(vmNames[i]) != nil {
			return removal{}, uncertain
		}
	}
	if !same() || root.Remove(retired) != nil || !sameMember(root, name+".json", f) || root.Remove(name+".json") != nil {
		return removal{}, uncertain
	}
	for name, a := range db.Active {
		if a.Image == p.Image {
			delete(db.Active, name)
		}
	}
	delete(db.Denials, p.Image)
	if e := h.saveRecords(db); e != nil {
		return removal{}, e
	}
	return p, nil
}
