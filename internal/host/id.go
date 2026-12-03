package host

import (
	"crypto/rand"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
)

// NewUUID returns a random (version 4) UUID.
func NewUUID() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}

var uuidPattern = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$`)

// DefaultIDPath is where the host_id lives: $XDG_STATE_HOME/atelier/host_id,
// by default ~/.local/state/atelier/host_id, on Linux, and
// ~/Library/Application Support/Atelier/host_id on macOS.
func DefaultIDPath() (string, error) {
	home, err := os.UserHomeDir()
	if err != nil {
		return "", err
	}
	if runtime.GOOS == "darwin" {
		return filepath.Join(home, "Library", "Application Support", "Atelier", "host_id"), nil
	}
	state := os.Getenv("XDG_STATE_HOME")
	if !filepath.IsAbs(state) {
		state = filepath.Join(home, ".local", "state")
	}
	return filepath.Join(state, "atelier", "host_id"), nil
}

// LoadOrCreateID returns the host_id stored at path, creating one the first
// time. It fails rather than replace a file that doesn't hold a UUID, as a
// new host_id would make the machine look like a different one, and refuses
// anything but a regular file, such as a symlink.
func LoadOrCreateID(path string) (string, error) {
	id, err := readID(path)
	if !errors.Is(err, fs.ErrNotExist) {
		return id, err
	}
	id, err = createID(path)
	if errors.Is(err, fs.ErrExist) {
		// Another process created it first, so its ID wins.
		return readID(path)
	}
	return id, err
}

func readID(path string) (string, error) {
	info, err := os.Lstat(path)
	if err != nil {
		return "", err
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%s isn't a regular file; remove it to make a new host ID", path)
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return "", err
	}
	id := strings.TrimSpace(string(data))
	if !uuidPattern.MatchString(id) {
		return "", fmt.Errorf("%s doesn't hold a host ID; remove it to make a new one", path)
	}
	return id, nil
}

// createID writes a new host_id to path, failing with fs.ErrExist if
// something is already there.
func createID(path string) (string, error) {
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return "", err
	}
	id := NewUUID()
	tmp, err := os.CreateTemp(filepath.Dir(path), ".host_id-*")
	if err != nil {
		return "", err
	}
	defer os.Remove(tmp.Name())
	if _, err := tmp.WriteString(id + "\n"); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Sync(); err != nil {
		tmp.Close()
		return "", err
	}
	if err := tmp.Close(); err != nil {
		return "", err
	}
	// A link fails if something is already at path.
	if err := os.Link(tmp.Name(), path); err != nil {
		return "", err
	}
	// Make the new name as durable as the file's contents.
	if err := syncDir(filepath.Dir(path)); err != nil {
		return "", err
	}
	return id, nil
}

func syncDir(dir string) error {
	d, err := os.Open(dir)
	if err != nil {
		return err
	}
	defer d.Close()
	return d.Sync()
}
