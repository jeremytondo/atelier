// Package transfer copies one approved tree over a direct, single-use connection.
package transfer

import (
	"context"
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

func authorize(home *os.File, rel string, write bool) error {
	config, err := directory(home, ".config/atelier")
	if err != nil {
		return policyUnavailable
	}
	defer config.Close()
	f, err := openEntry(config, "transfers.json")
	if err != nil {
		return policyUnavailable
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !regular(info) || info.Mode().Perm()&0077 != 0 || int(info.Sys().(*syscall.Stat_t).Uid) != os.Geteuid() {
		return policyUnavailable
	}
	data, err := io.ReadAll(io.LimitReader(f, 16385))
	var p policy
	if err != nil || len(data) > 16384 || schema.ValidateParams(data) != nil || json.Unmarshal(data, &p) != nil {
		return policyUnavailable
	}

	for _, list := range [][]string{p.Read, p.Write} {
		for _, root := range list {
			dir, ok := strings.CutPrefix(root, "~/")
			if !ok || !valid(dir) {
				return policyUnavailable
			}
		}
	}
	roots := p.Read
	if write {
		roots = p.Write
	}
	for _, root := range roots {
		if strings.HasPrefix(rel, root[2:]+"/") {
			return nil
		}
	}
	return unapproved
}

func pathFailure(err error) failure {
	if errors.Is(err, unix.ENOENT) {
		return missing
	}
	return denied
}

type target struct {
	home, path, rel             string
	write, overwrite, recursive bool
	parent                      *os.File
	name                        string
	previous                    os.FileInfo
}

func approve(home, path string, write, overwrite, recursive bool) (*target, error) {
	return approveFor(home, path, write, overwrite, recursive, nil)
}

func approveFor(home, path string, write, overwrite, recursive bool, allow func(string) bool) (*target, error) {
	if !filepath.IsAbs(home) || home == "/" {
		return nil, denied
	}
	rel, ok := strings.CutPrefix(path, "~/")
	if !ok {
		rel, ok = strings.CutPrefix(path, home+"/")
	}
	if !ok {
		// The configured home may itself be an alias (e.g. /home for
		// /var/home). Resolve only that trusted prefix, never the request.
		physical, err := filepath.EvalSymlinks(home)
		if err != nil || physical == "/" {
			return nil, denied
		}
		rel, ok = strings.CutPrefix(path, physical+"/")
	}
	if !ok {
		return nil, unapproved
	}
	if !valid(rel) || strings.HasPrefix(strings.ToLower(rel)+"/", ".config/atelier/") {
		return nil, denied
	}
	root, err := os.Open(home)
	if err != nil {
		return nil, denied
	}
	defer root.Close()
	if err := authorize(root, rel, write); err != nil {
		return nil, err
	}
	// Application policy may restrict descendants of an approved root.
	// Even the existence of a parent directory is private until it passes.
	if allow != nil && !allow(rel) {
		return nil, denied
	}
	parent, err := directory(root, filepath.Dir(rel))
	if err != nil {
		return nil, pathFailure(err)
	}
	t := &target{
		home: home, path: path, rel: rel, write: write, overwrite: overwrite, recursive: recursive,
		parent: parent, name: filepath.Base(rel),
	}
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
		return nil, pathFailure(err)
	}
	if write && !overwrite {
		parent.Close()
		return nil, exists
	}
	if !write && t.previous.IsDir() && !recursive {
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

func (t *target) recheck() error {
	next, err := approve(t.home, t.path, t.write, t.overwrite, t.recursive)
	if err != nil {
		return err
	}
	defer next.parent.Close()
	if !t.unchanged(next) {
		if !t.write {
			return sourceChanged
		}
		return denied
	}
	return nil
}

// A private sibling keeps the entire staging tree off the destination
// name. For a replacement the old tree lands here in the same atomic swap.
type stage struct {
	*target
	temp      string
	dir, root *os.File
	verified  os.FileInfo
	preserve  bool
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
	if s.root != nil {
		s.root.Close()
	}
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
	// Deleting entries can invalidate directory offsets. Snapshot the names first.
	names, _ := d.Readdirnames(-1)
	for _, child := range names {
		remove(d, child)
	}
	unix.Unlinkat(int(parent.Fd()), name, unix.AT_REMOVEDIR)
}

// Pin the staged root from readback through promotion and any rollback.
// Its descendants stay inside the private 0700 staging directory.
func (s *stage) verify(ctx context.Context) (manifest, error) {
	root, err := openEntry(s.dir, resultName)
	if err != nil {
		return manifest{}, mismatch
	}
	s.root = root
	info, err := root.Stat()
	if err != nil {
		return manifest{}, mismatch
	}
	result, err := walk(ctx, s.dir, resultName, info, nil)
	if err != nil {
		return manifest{}, err
	}
	if s.dir.Sync() != nil {
		return manifest{}, failed
	}
	s.verified = info
	return result, nil
}

func (s *stage) publish(ctx context.Context) error {
	current, err := s.root.Stat()
	if err != nil || !stable(s.verified, current) || !matches(s.dir, resultName, current) {
		return mismatch
	}
	// Reopen the approved path locally after verification and all network
	// checks in case the pinned parent moved or access changed.
	if err := s.recheck(); err != nil {
		return err
	}
	if ctx.Err() != nil {
		return interrupted
	}
	swap := func() error { return promote(int(s.dir.Fd()), int(s.parent.Fd()), s.name, s.previous != nil) }
	if err := swap(); err != nil {
		return failed
	}
	if s.previous != nil && !matches(s.dir, resultName, s.previous) {
		return s.rollback(s.verified, swap)
	}
	return s.sync()
}

func matches(parent *os.File, name string, expected os.FileInfo) bool {
	f, err := openEntry(parent, name)
	if err != nil {
		return false
	}
	defer f.Close()
	actual, err := f.Stat()
	return err == nil && same(expected, actual)
}

// Exchange cannot condition on an inode. Check both before the rollback
// and after it. If another writer won either race, leave the private
// directory for recovery instead of deleting an unknown object.
func (s *stage) rollback(incoming os.FileInfo, swap func() error) error {
	if !matches(s.parent, s.name, incoming) || swap() != nil || !matches(s.dir, resultName, incoming) {
		s.preserve = true
		return uncertain
	}
	return denied
}

func (s *stage) sync() error {
	if s.parent.Sync() != nil {
		// The exchange may not be durable. Keep the old destination.
		s.preserve = s.previous != nil
		return uncertain
	}
	return nil
}
