// Package transfer copies one approved tree over a direct, single-use connection.
package transfer

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"unicode/utf8"

	"golang.org/x/sys/unix"

	"github.com/jeremytondo/atelier/internal/rpc"
)

const stagingPrefix = ".atelier-transfer-"

type policy struct {
	Read  []string `json:"read,omitempty"`
	Write []string `json:"write,omitempty"`
}

var schema = rpc.SchemaFor[policy]()

func valid(name string) bool {
	if !fs.ValidPath(name) || name == "." || !utf8.ValidString(name) || strings.ContainsRune(name, 0) || len(name) > 4096 || strings.Count(name, "/") > 128 {
		return false
	}
	for part := range strings.SplitSeq(name, "/") {
		if strings.HasPrefix(strings.ToLower(part), stagingPrefix) {
			return false
		}
	}
	return true
}

// All names passed to openat are single components. Keep the directory
// descriptor through staging and publication, even across parent renames.
func open(parent *os.File, name string, flags int) (*os.File, error) {
	fd, err := openAt(int(parent.Fd()), name, flags|unix.O_NOFOLLOW|unix.O_NONBLOCK|unix.O_CLOEXEC)
	if err != nil {
		return nil, err
	}
	return os.NewFile(uintptr(fd), name), nil
}

// Reject devices and FIFOs before opening. Revalidate the opened
// object as well, so a concurrent link substitution cannot supply bytes.
func openEntry(parent *os.File, name string) (*os.File, error) {
	var st unix.Stat_t
	if err := unix.Fstatat(int(parent.Fd()), name, &st, unix.AT_SYMLINK_NOFOLLOW); err != nil {
		return nil, err
	}
	if st.Mode&unix.S_IFMT != unix.S_IFDIR && (st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1) {
		return nil, denied
	}
	return open(parent, name, unix.O_RDONLY|unix.O_NOCTTY)
}

func directory(root *os.File, path string) (*os.File, error) {
	d, err := open(root, ".", unix.O_DIRECTORY)
	if err != nil {
		return nil, err
	}
	for part := range strings.SplitSeq(path, "/") {
		next, err := open(d, part, unix.O_DIRECTORY)
		d.Close()
		if err != nil {
			return nil, err
		}
		d = next
	}
	return d, nil
}

func regular(info os.FileInfo) bool {
	return info.Mode().IsRegular() && info.Sys().(*syscall.Stat_t).Nlink == 1
}

func allowed(home *os.File, rel string, write bool) bool {
	config, err := directory(home, ".config/atelier")
	if err != nil {
		return false
	}
	defer config.Close()
	f, err := openEntry(config, "transfers.json")
	if err != nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !regular(info) || info.Mode().Perm()&0077 != 0 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(f, 16385))
	var p policy
	if err != nil || len(data) > 16384 || schema.ValidateParams(data) != nil || json.Unmarshal(data, &p) != nil {
		return false
	}

	for _, list := range [][]string{p.Read, p.Write} {
		for _, root := range list {
			dir, ok := strings.CutPrefix(root, "~/")
			if !ok || !valid(dir) {
				return false
			}
		}
	}
	roots := p.Read
	if write {
		roots = p.Write
	}
	for _, root := range roots {
		if strings.HasPrefix(rel, root[2:]+"/") {
			return true
		}
	}
	return false
}

type target struct {
	parent   *os.File
	name     string
	previous os.FileInfo
}

func approve(home, path string, write, overwrite, recursive bool) (*target, error) {
	if !filepath.IsAbs(home) || home == "/" {
		return nil, denied
	}
	rel, ok := strings.CutPrefix(path, "~/")
	if !ok {
		rel, ok = strings.CutPrefix(path, home+"/")
	}
	if !ok || !valid(rel) || strings.HasPrefix(strings.ToLower(rel)+"/", ".config/atelier/") {
		return nil, denied
	}
	root, err := os.Open(home)
	if err != nil {
		return nil, denied
	}
	defer root.Close()
	if !allowed(root, rel, write) {
		return nil, denied
	}
	parent, err := directory(root, filepath.Dir(rel))
	if err != nil {
		return nil, denied
	}
	t := &target{parent: parent, name: filepath.Base(rel)}
	f, err := openEntry(parent, t.name)
	if write && errors.Is(err, unix.ENOENT) {
		return t, nil
	}
	if err == nil {
		defer f.Close()
		t.previous, err = f.Stat()
	}
	if err != nil || (!regular(t.previous) && !t.previous.IsDir()) {
		parent.Close()
		return nil, denied
	}
	if write && !overwrite {
		parent.Close()
		return nil, exists
	}
	if t.previous.IsDir() && !recursive {
		parent.Close()
		return nil, needRecursive
	}
	return t, nil
}

func same(a, b os.FileInfo) bool {
	if a == nil || b == nil {
		return a == b
	}
	return os.SameFile(a, b) && a.Mode() == b.Mode() && a.Size() == b.Size() && a.ModTime() == b.ModTime()
}

func (t *target) unchanged(other *target) bool {
	a, e := t.parent.Stat()
	b, f := other.parent.Stat()
	return e == nil && f == nil && os.SameFile(a, b) && same(t.previous, other.previous)
}

// A private sibling keeps the entire staging tree off the destination
// name. For a replacement the old tree lands here in the same atomic swap.
type stage struct {
	*target
	temp     string
	dir      *os.File
	preserve bool
}

const resultName = "result"

func (t *target) stage() (*stage, error) {
	temp := stagingPrefix + rand.Text()
	if unix.Mkdirat(int(t.parent.Fd()), temp, 0700) != nil {
		return nil, failed
	}
	dir, err := open(t.parent, temp, unix.O_DIRECTORY)
	if err != nil {
		unix.Unlinkat(int(t.parent.Fd()), temp, unix.AT_REMOVEDIR)
		return nil, failed
	}
	return &stage{target: t, temp: temp, dir: dir}, nil
}

func (s *stage) cleanup() {
	defer s.dir.Close()
	if s.preserve {
		return
	}
	remove(s.dir, resultName)
	unix.Unlinkat(int(s.parent.Fd()), s.temp, unix.AT_REMOVEDIR)
}

func remove(parent *os.File, name string) {
	if unix.Unlinkat(int(parent.Fd()), name, 0) == nil {
		return
	}
	d, err := open(parent, name, unix.O_DIRECTORY)
	if err != nil {
		return
	}
	defer d.Close()
	for {
		names, err := d.Readdirnames(128)
		for _, child := range names {
			remove(d, child)
		}
		if err != nil {
			break
		}
	}
	unix.Unlinkat(int(parent.Fd()), name, unix.AT_REMOVEDIR)
}

func (s *stage) publish() error {
	if err := promote(int(s.dir.Fd()), int(s.parent.Fd()), s.name, s.previous != nil); err != nil {
		return failed
	}
	// Exchange cannot condition on an inode. Never delete an object
	// substituted between the final check and the atomic swap.
	if s.previous != nil {
		old, err := openEntry(s.dir, resultName)
		if err == nil {
			info, statErr := old.Stat()
			old.Close()
			if statErr == nil && same(s.previous, info) {
				return s.sync()
			}
		}
		if promote(int(s.dir.Fd()), int(s.parent.Fd()), s.name, true) != nil {
			s.preserve = true
			return uncertain
		}
		return denied
	}
	return s.sync()
}

func (s *stage) sync() error {
	if s.parent.Sync() != nil {
		return uncertain
	}
	return nil
}
