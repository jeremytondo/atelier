package mactest

import (
	"bytes"
	"crypto/rand"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/jeremytondo/atelier/internal/rpc"
	"golang.org/x/sys/unix"
)

const requestDir = "atelier-requests"
const restoreZIP = "inspect the private request ZIP in ~/.tart/atelier-requests. Restage the identical signed ZIP and repeat mac_test.prepare with expected_request_id and identical pins to restore a missing copy"

// Called under admission so a staged write cannot look abandoned.
// Inspect names and metadata only. Residue is advice for the local owner,
// never part of an unrelated job's cleanup result.
func (h *host) requestResidue(db records) string {
	const advice = "Inspect ~/.tart/atelier-requests locally for unexpected ZIPs, interrupted writes or unsafe permissions. Preserve unknown files"
	dir, err := openHomeDir(h.home, ".tart", requestDir)
	if os.IsNotExist(err) {
		return ""
	}
	if err != nil {
		return advice
	}
	defer dir.Close()
	if st, err := dir.Stat(); err != nil || st.Mode().Perm() != 0700 {
		return advice
	}
	pinned := make(map[string]bool)
	for _, r := range db.Requests {
		if r.Artifact != nil {
			pinned[r.ID+".zip"] = true
		}
	}
	for {
		names, err := dir.Readdirnames(64)
		if err == io.EOF {
			return ""
		}
		if err != nil {
			return advice
		}
		for _, name := range names {
			if strings.HasPrefix(name, ".request-") {
				return advice
			}
			if !strings.HasSuffix(name, ".zip") {
				continue
			}
			var st unix.Stat_t
			if !pinned[name] || unix.Fstatat(int(dir.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW) != nil ||
				st.Mode&unix.S_IFMT != unix.S_IFREG || st.Mode&0777 != 0400 || int(st.Uid) != os.Geteuid() || st.Nlink != 1 {
				return advice
			}
		}
	}
}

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
	if !publishZIP(dir, name, bytes.NewReader(data)) {
		return bad
	}
	return nil
}

func publishZIP(dir *os.Root, name string, data io.Reader) bool {
	d, err := dir.Open(".")
	if err != nil {
		return false
	}
	defer d.Close()
	temp := ".request-" + rand.Text()
	f, err := dir.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0400)
	if err != nil {
		return false
	}
	defer f.Close()
	defer func() {
		if sameDir(dir) && sameMember(dir, temp, f) {
			dir.Remove(temp)
		}
	}()
	_, err = io.Copy(f, data)
	fd := int(d.Fd())
	return err == nil && f.Sync() == nil && sameDir(dir) && sameMember(dir, temp, f) &&
		renameExclusive(fd, temp, fd, name) == nil && d.Sync() == nil &&
		sameDir(dir) && sameMember(dir, name, f)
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
