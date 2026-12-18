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
	ctx       context.Context
	wire      io.Writer
	sum, seal hash.Hash
	result    manifest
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

// walk sends source bytes and computes their manifest when given a wire.
// On the receiver, io.Discard reads staged bytes to compute both manifest
// and metadata seal. A nil wire recomputes only the seal before promotion.
func walk(ctx context.Context, parent *os.File, name string, previous os.FileInfo, wire io.Writer) (manifest, [32]byte, error) {
	w := walker{ctx: ctx, wire: wire, sum: sha256.New()}
	if wire == io.Discard || wire == nil {
		w.seal = sha256.New()
	}
	if err := w.visit(parent, name, ".", previous); err != nil {
		return manifest{}, [32]byte{}, err
	}
	copy(w.result.Digest[:], w.sum.Sum(nil))
	var seal [32]byte
	if w.seal != nil {
		copy(seal[:], w.seal.Sum(nil))
	} else if err := binary.Write(wire, binary.BigEndian, header{}); err != nil {
		return manifest{}, seal, streamError(err)
	}
	return w.result, seal, nil
}

func (w *walker) changed() failure {
	if w.seal != nil {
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
		return denied
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !info.IsDir() && !regular(info) {
		return denied
	}
	if previous != nil && !same(info, previous) {
		return w.changed()
	}
	h := header{uint16(len(rel)), info.Size()}
	if info.IsDir() {
		h.Size = -1
	}
	// ctime, unlike mtime, cannot be restored by a writer. Hash
	// identities in traversal order so a final check costs no file reads.
	stat := info.Sys().(*syscall.Stat_t)
	ctime := changeTime(stat)
	var out io.Writer
	if w.seal != nil {
		if binary.Write(w.seal, binary.BigEndian, [4]uint64{uint64(stat.Dev), stat.Ino, uint64(ctime.Sec), uint64(ctime.Nsec)}) != nil {
			return failed
		}
		out = w.seal
		if w.wire != nil {
			out = io.MultiWriter(out, w.sum)
		}
	} else {
		out = io.MultiWriter(w.sum, w.wire)
	}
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
	} else if w.wire != nil {
		digest := sha256.New()
		if _, err := io.CopyN(io.MultiWriter(w.wire, digest), cancelReader{w.ctx, f}, h.Size); err != nil {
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
	if !same(info, after) || ctime != changeTime(after.Sys().(*syscall.Stat_t)) {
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
			return streamError(err)
		}
		err = f.Sync()
		if f.Close() != nil || err != nil {
			return failed
		}
	}
	if parent.Sync() != nil {
		return failed
	}
	return nil
}
