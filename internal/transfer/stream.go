package transfer

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"hash"
	"io"
	"os"
	"path/filepath"
	"slices"
	"syscall"

	"golang.org/x/sys/unix"
)

// Each record has a length-prefixed relative name, an int64 size (-1
// for a directory) and exactly size bytes. "." is the root. A zero name
// length completes the stream. There are no links, modes or special files.
type header struct {
	Length uint16
	Size   int64
}

type Result struct {
	Files int64 `json:"files"`
	Bytes int64 `json:"bytes"`
}

func (r Result) HistoryResult() any { return r }

type manifest struct {
	Result
	Digest [32]byte
}

// Hash the canonical, sorted sequence of (header, path, SHA-256 of
// contents). The coordinator can authenticate even a large tree using
// constant space. The receiver runs the same walk on the staged files.
type walker struct {
	ctx    context.Context
	wire   io.Writer
	sum    hash.Hash
	result manifest
}

// Retain local authorization failures returned by bulkConn.guard. All
// other I/O failures cross the control channel as an interruption.
func streamError(err error) failure {
	var reason failure
	if errors.As(err, &reason) {
		return reason
	}
	return interrupted
}

// A nil wire verifies staged contents on disk. Both walks hash the same
// headers, names and file digests, but only the sender writes the stream.
func walk(ctx context.Context, parent *os.File, name string, previous os.FileInfo, wire io.Writer) (manifest, error) {
	w := walker{ctx: ctx, wire: wire, sum: sha256.New()}
	if err := w.visit(parent, name, ".", previous); err != nil {
		return manifest{}, err
	}
	if wire != nil {
		if err := binary.Write(wire, binary.BigEndian, header{}); err != nil {
			return manifest{}, streamError(err)
		}
	}
	copy(w.result.Digest[:], w.sum.Sum(nil))
	return w.result, nil
}

func stable(a, b os.FileInfo) bool {
	return same(a, b) && changeTime(a.Sys().(*syscall.Stat_t)) == changeTime(b.Sys().(*syscall.Stat_t))
}

func (w *walker) output(h hash.Hash) io.Writer {
	if w.wire == nil {
		return h
	}
	return io.MultiWriter(w.wire, h)
}

func (w *walker) changed() failure {
	if w.wire == nil {
		return mismatch
	}
	return sourceChanged
}

func (w *walker) visit(parent *os.File, name, rel string, previous os.FileInfo) error {
	if w.ctx.Err() != nil {
		return interrupted
	}
	if rel != "." && !valid(rel) {
		return denied
	}
	f, err := openEntry(parent, name)
	if err != nil {
		return pathFailure(err)
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.IsDir() && !regular(info) {
		return denied
	}
	if previous != nil && !stable(info, previous) {
		return w.changed()
	}
	h := header{uint16(len(rel)), info.Size()}
	if info.IsDir() {
		h.Size = -1
	}
	out := w.output(w.sum)
	if err := binary.Write(out, binary.BigEndian, h); err != nil {
		return streamError(err)
	}
	if _, err := io.WriteString(out, rel); err != nil {
		return streamError(err)
	}
	if info.IsDir() {
		children, err := f.Readdirnames(-1)
		if err != nil {
			return denied
		}
		slices.Sort(children)
		for _, child := range children {
			if err := w.visit(f, child, filepath.Join(rel, child), nil); err != nil {
				return err
			}
		}
		// Sync each staged directory once, after its children, including
		// empty directories that never received a file.
		if w.wire == nil && f.Sync() != nil {
			return failed
		}
	} else {
		digest := sha256.New()
		if _, err := io.CopyN(w.output(digest), cancelReader{w.ctx, f}, h.Size); err != nil {
			if err == io.EOF {
				if current, statErr := f.Stat(); statErr == nil && !same(info, current) {
					return w.changed()
				}
			}
			return streamError(err)
		}
		w.sum.Write(digest.Sum(nil))
		w.result.Files++
		w.result.Bytes += h.Size
	}
	after, err := f.Stat()
	if err != nil {
		return denied
	}
	if !stable(info, after) {
		return w.changed()
	}
	return nil
}

type cancelReader struct {
	ctx context.Context
	io.Reader
}

func (r cancelReader) Read(p []byte) (int, error) {
	if err := r.ctx.Err(); err != nil {
		return 0, err
	}
	return r.Reader.Read(p)
}

func (s *stage) receive(r *counter, recursive bool) error {
	for first := true; ; first = false {
		var h header
		if err := binary.Read(r.Reader, binary.BigEndian, &h); err != nil {
			return streamError(err)
		}
		if h.Length == 0 && !first && h.Size == 0 {
			return nil
		}
		if h.Length == 0 || h.Length > 4096 || h.Size < -1 {
			return denied
		}
		buf := make([]byte, h.Length)
		if _, err := io.ReadFull(r.Reader, buf); err != nil {
			return streamError(err)
		}
		rel := string(buf)
		if first && rel != "." || !first && !valid(rel) {
			return denied
		}
		if h.Size == -1 && !recursive {
			return needRecursive
		}
		if first && s.previous != nil && s.previous.IsDir() != (h.Size == -1) {
			return wrongType
		}
		path := filepath.Join(resultName, rel)
		if err := s.write(r, path, h.Size); err != nil {
			return err
		}
	}
}

func (s *stage) write(r io.Reader, path string, size int64) error {
	parent, err := directory(s.dir, filepath.Dir(path))
	if err != nil {
		return failed
	}
	defer parent.Close()
	name := filepath.Base(path)
	if size == -1 {
		if unix.Mkdirat(int(parent.Fd()), name, 0700) != nil {
			return failed
		}
	} else {
		f, err := open(parent, name, unix.O_WRONLY|unix.O_CREAT|unix.O_EXCL)
		if err != nil {
			return failed
		}
		if _, err := io.CopyN(f, r, size); err != nil {
			f.Close()
			var disk *os.PathError
			if errors.As(err, &disk) || errors.Is(err, io.ErrShortWrite) {
				return failed
			}
			return streamError(err)
		}
		err = f.Sync()
		if f.Close() != nil || err != nil {
			return failed
		}
	}
	return nil
}
