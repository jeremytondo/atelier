package mactest

import (
	"context"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"time"
)

// Keep descriptors for everything we create. Never recursively remove a
// cache: a failed pull can leave partially downloaded or unexpected files.
type staging struct {
	manifest []byte
	*host
	dir       *os.Root
	dirs      []*os.Root
	lock      *os.File
	candidate *vmFiles
	installed bool
	reaped    bool
	retained  bool
	lost      bool
}

const cacheRepo = "cache/OCIs/ghcr.io/" + repository
const cacheLock = "cache/content/.gc.lock"

func (s *staging) init() bool {
	for _, name := range []string{"client", "client/tmp", "tmp", "cache", "cache/content", "cache/content/sha256", "cache/OCIs", "cache/OCIs/ghcr.io", filepath.Dir(cacheRepo), cacheRepo, "vms"} {
		if !s.bound() || s.dir.Mkdir(name, 0700) != nil {
			return false
		}
		d, err := s.dir.OpenRoot(name)
		if err != nil {
			return false
		}
		s.dirs = append(s.dirs, d)
	}
	f, err := s.dir.OpenFile(cacheLock, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return false
	}
	s.lock = f
	return s.bound()
}

func sameMember(dir *os.Root, name string, file *os.File) bool {
	info, err := dir.Lstat(name)
	held, e := file.Stat()
	return err == nil && e == nil && regular(info) && os.SameFile(info, held)
}

func (s *staging) bound() bool {
	if s.lost || !sameDir(s.dir) || s.lock != nil && !sameMember(s.dir, cacheLock, s.lock) {
		s.lost = true
		return false
	}
	for _, d := range s.dirs {
		if !sameDir(d) {
			s.lost = true
			return false
		}
	}
	return true
}

func (s *staging) download(ctx context.Context, p policy, sandbox []string) bool {
	login, token := s.savedLogin(ctx)
	if token == "" || !s.bound() {
		return false
	}
	current, ok := s.policy()
	if !ok || !current.equal(p) {
		return false
	}
	verifyCtx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	if !s.verify(verifyCtx, s.tart) || verifyCtx.Err() != nil || !s.bound() {
		return false
	}
	cmd := exec.CommandContext(ctx, sandbox[0], append(sandbox[1:], s.tart, "pull", p.Image)...)
	cmd.Dir = s.dir.Name()
	cmd.WaitDelay = 3 * time.Second
	// Keep Foundation's home and temporary files separate from Tart's
	// own tmp directory, which Tart garbage-collects on startup.
	client := filepath.Join(cmd.Dir, "client")
	cmd.Env = []string{systemPath, "TART_HOME=" + cmd.Dir, "TART_NO_AUTO_PRUNE=1",
		"HOME=" + client, "CFFIXED_USER_HOME=" + client, "TMPDIR=" + filepath.Join(client, "tmp"),
		"TART_REGISTRY_HOSTNAME=ghcr.io", "TART_REGISTRY_USERNAME=" + login, "TART_REGISTRY_PASSWORD=" + token}
	// Root.swift cancels the pull on SIGINT. CommandContext's WaitDelay
	// bounds that cleanup before killing and reaping this exact child.
	cmd.Cancel = func() error { return cmd.Process.Signal(os.Interrupt) }
	err := cmd.Run()
	s.reaped = cmd.ProcessState != nil && s.bound()
	return err == nil && ctx.Err() == nil && s.reaped
}

// Clone the three members directly from the flat OCI record, as for a
// local probe. A second "tart clone REF" can silently start another pull.
func (s *staging) materialize(ctx context.Context, image string) bool {
	path := cacheRepo + "/sha256:" + strings.TrimPrefix(image, imagePrefix)
	if !s.bound() || !ownedDir(filepath.Join(s.dir.Name(), path)) {
		return false
	}
	d, err := s.dir.OpenRoot(path)
	if err != nil {
		return false
	}
	defer d.Close()
	files := map[string]*os.File{}
	defer func() {
		for _, f := range files {
			f.Close()
		}
	}()
	for _, name := range []string{"manifest.json", ".explicitly-pulled", "config.json", "nvram.bin", "disk.img"} {
		f, err := openMember(d, name)
		if err != nil {
			return false
		}
		files[name] = f
	}
	st, err := files[".explicitly-pulled"].Stat()
	if err != nil || st.Size() != 0 {
		return false
	}
	manifest := readManifest(files["manifest.json"], image)
	entries, err := fs.ReadDir(d.FS(), ".")
	if manifest == nil || err != nil || len(entries) != len(files) || !sameDir(d) || !s.bound() || s.dir.Mkdir("candidate", 0700) != nil {
		return false
	}
	dir, err := s.dir.OpenRoot("candidate")
	if err != nil {
		return false
	}
	vm := &vmFiles{dir: dir}
	s.candidate = vm
	for i, name := range vmNames {
		if ctx.Err() != nil || !s.bound() || !sameDir(d) || !sameMember(d, name, files[name]) || !vm.bound() {
			return false
		}
		f, err := s.cloneFile(files[name], dir, name)
		if err != nil || f == nil {
			return false
		}
		vm.files[i] = f
		st, e := f.Stat()
		orig, e2 := files[name].Stat()
		vm.frozen[i] = st
		if e != nil || e2 != nil || os.SameFile(st, orig) || !vm.bound() {
			return false
		}
	}
	if !lockConfig(vm.files[0]) || !manifest.matches(ctx, vm) || !vm.bound() {
		return false
	}
	s.manifest = manifest.raw
	// Only a fully verified record can be attributed to this pull.
	for name, f := range files {
		if !s.bound() || !sameDir(d) || !sameMember(d, name, f) || d.Remove(name) != nil {
			return false
		}
	}
	return s.bound() && sameDir(d) && s.dir.Remove(path) == nil
}

func (s *staging) clearCache() bool {
	if !s.bound() {
		return false
	}
	if s.lock != nil {
		if s.dir.Remove(cacheLock) != nil {
			return false
		}
		s.lock.Close()
		s.lock = nil
	}
	for len(s.dirs) > 0 {
		i := len(s.dirs) - 1
		dir := s.dirs[i]
		name, err := filepath.Rel(s.dir.Name(), dir.Name())
		if err != nil || !s.bound() || s.dir.Remove(name) != nil {
			return false
		}
		dir.Close()
		s.dirs = s.dirs[:i]
	}
	return true
}

func (s *staging) ready() bool {
	if !s.bound() || !s.candidate.bound() {
		return false
	}
	members, err := fs.ReadDir(s.candidate.dir.FS(), ".")
	entries, e := fs.ReadDir(s.dir.FS(), ".")
	return err == nil && e == nil && len(members) == len(vmNames) && len(entries) == 1
}

func (s *staging) install(dest *os.Root, name string) bool {
	from, err := s.dir.Open(".")
	if err != nil {
		return false
	}
	defer from.Close()
	to, err := dest.Open(".")
	if err != nil {
		return false
	}
	defer to.Close()
	if !s.ready() || !sameDir(dest) || renameExclusive(int(from.Fd()), "candidate", int(to.Fd()), name) != nil {
		return false
	}
	s.installed = true
	held, err := s.candidate.dir.Stat(".")
	now, e := dest.Lstat(name)
	return err == nil && e == nil && sameDir(dest) && os.SameFile(held, now)
}

// A reaped download may leave unknown files under tmp, cache or the
// client home. Keep those directories intact, separate from a live or
// abandoned workspace. Only one such residue is allowed. Never move a
// candidate, VM directory, unexpected top-level entry or lost binding.
func (s *staging) retainDownload() bool {
	if !s.reaped || !s.bound() || !absent(s.workspace) {
		return false
	}
	entries, err := fs.ReadDir(s.dir.FS(), ".")
	if err != nil || len(entries) == 0 {
		return false
	}
	for _, entry := range entries {
		name := entry.Name()
		if name != "tmp" && name != "cache" && name != "client" {
			return false
		}
		path := filepath.Join(s.stage, name)
		if !slices.ContainsFunc(s.dirs, func(d *os.Root) bool { return d.Name() == path }) {
			return false
		}
	}
	root := filepath.Dir(s.stage)
	parent, err := os.Open(root)
	if err != nil {
		return false
	}
	defer parent.Close()
	fd := int(parent.Fd())
	held, err := s.dir.Stat(".")
	if err != nil || held.Mode().Perm() != 0700 || !ownedDir(s.stage) || !ownedDir(root) || !s.bound() ||
		renameExclusive(fd, filepath.Base(s.stage), fd, residue) != nil {
		return false
	}
	now, err := os.Lstat(filepath.Join(root, residue))
	return err == nil && os.SameFile(held, now) && absent(s.stage)
}

func (s *staging) cleanup() bool {
	defer s.dir.Close()
	if s.candidate != nil {
		defer s.candidate.close()
	}
	defer func() {
		if s.lock != nil {
			s.lock.Close()
		}
		for _, d := range s.dirs {
			d.Close()
		}
	}()
	if vm := s.candidate; vm != nil && !s.installed {
		for i, f := range vm.files {
			if f == nil {
				continue
			}
			if !s.bound() || !vm.bound() || vm.dir.Remove(vmNames[i]) != nil {
				return false
			}
			f.Close()
			vm.files[i] = nil
		}
		if !s.bound() || !vm.bound() || s.dir.Remove("candidate") != nil {
			return false
		}
	}
	if !s.clearCache() {
		s.retained = s.retainDownload()
		return false
	}
	return sameDir(s.dir) && os.Remove(s.dir.Name()) == nil && absent(s.dir.Name())
}

// Publish at installation only. A crash during writing can leave a
// private staging file, never a partial digest-named manifest. Never
// replace a previous file, even if it is invalid.
func (s *staging) publishManifest(parent *os.Root, p policy) bool {
	name := destination(p.Image) + ".json"
	if _, err := parent.Lstat(name); !os.IsNotExist(err) {
		return err == nil && offlineManifest(parent, p.Image) != nil
	}
	from, err := s.dir.Open(".")
	if err != nil {
		return false
	}
	defer from.Close()
	to, err := parent.Open(".")
	if err != nil {
		return false
	}
	defer to.Close()
	const temp = "manifest.tmp"
	f, err := s.dir.OpenFile(temp, os.O_CREATE|os.O_EXCL|os.O_RDWR, 0600)
	if err != nil {
		return false
	}
	defer f.Close()
	defer func() {
		if sameMember(s.dir, temp, f) {
			s.dir.Remove(temp)
		}
	}()
	if _, err = f.Write(s.manifest); err != nil || f.Sync() != nil {
		return false
	}
	if _, err = f.Seek(0, 0); err != nil || readManifest(f, p.Image) == nil {
		return false
	}
	return s.bound() && sameDir(parent) && ownedDir(parent.Name()) && sameMember(s.dir, temp, f) &&
		renameExclusive(int(from.Fd()), temp, int(to.Fd()), name) == nil && to.Sync() == nil &&
		sameMember(parent, name, f) && offlineManifest(parent, p.Image) != nil
}
