package mactest

import (
	"os"
	"path/filepath"

	"github.com/jeremytondo/atelier/internal/rpc"
)

const requestDir = "atelier-requests"
const restoreZIP = "inspect the private request ZIP in ~/.tart/atelier-requests. Restage the identical signed ZIP and repeat mac_test.prepare with the same pins to restore a missing copy"

// A pending request may outlive many uploads of the same basename. Keep
// its verified copy outside the transfer tree and never replace it.
func (h *host) pinZIP(r preparation) *rpc.Error {
	if r.Artifact == nil {
		return nil
	}
	parent := filepath.Dir(h.workspace)
	path := filepath.Join(parent, requestDir)
	bad := rpc.NewError(rpc.CodeUnavailable, restoreZIP)
	if !ownedDir(parent) {
		return bad
	}
	if err := os.Mkdir(path, 0700); err != nil && !os.IsExist(err) {
		return bad
	}
	if st := ownedDirStat(path); st == nil || st.Mode&0777 != 0700 {
		return bad
	}
	dir, err := os.OpenRoot(path)
	if err != nil {
		return bad
	}
	defer dir.Close()
	name := r.ID + ".zip"
	if _, err := dir.Lstat(name); !os.IsNotExist(err) {
		if h.requestZIP(r) == nil {
			return bad
		}
		return nil
	}
	data := r.Artifact.read(h.home)
	if data == nil {
		return rpc.NewError(rpc.CodeRefused, "check staged ZIP and SHA-256")
	}
	f, err := dir.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0400)
	if err != nil {
		return bad
	}
	defer f.Close()
	d, err := dir.Open(".")
	if err == nil {
		defer d.Close()
		if _, err = f.Write(data); err == nil && f.Sync() == nil && d.Sync() == nil && sameDir(dir) && sameMember(dir, name, f) {
			return nil
		}
	}
	if sameDir(dir) && sameMember(dir, name, f) {
		dir.Remove(name)
	}
	return bad
}

func (h *host) requestZIP(r preparation) []byte {
	if r.Artifact == nil {
		return nil
	}
	f := openHomeFile(h.home, ".tart", requestDir, r.ID+".zip")
	if f == nil {
		return nil
	}
	defer f.Close()
	if info, err := f.Stat(); err != nil || info.Mode().Perm() != 0400 {
		return nil
	}
	return r.Artifact.verifiedBytes(f)
}

// Only unlink the verified request's own file after its durable removal
// from the index. Preserve unexpected replacements for owner inspection.
func (h *host) discardZIP(r preparation) bool {
	if r.Artifact == nil {
		return true
	}
	name := r.ID + ".zip"
	path := filepath.Join(h.home, ".tart", requestDir)
	f := openHomeFile(h.home, ".tart", requestDir, name)
	if f == nil {
		return absent(filepath.Join(path, name))
	}
	defer f.Close()
	dir, err := os.OpenRoot(path)
	if err != nil {
		return false
	}
	defer dir.Close()
	return r.Artifact.verifiedBytes(f) != nil && sameDir(dir) && sameMember(dir, name, f) && dir.Remove(name) == nil
}
