package mactest

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"image/png"
	"io"
	"os"
	"path/filepath"
	"strconv"
)

type plan struct {
	verifySharingOff bool
	verifyRemoval    *string
	attend           *attendance
	evidence         *os.Root
}

func (h *host) newEvidence(id string) *os.Root {
	if !h.privateExchange() {
		return nil
	}
	root, err := os.OpenRoot(filepath.Join(h.home, "atelier-mac-test/evidence"))
	if err != nil {
		return nil
	}
	defer root.Close()
	if !sameDir(root) || root.Mkdir(id, 0700) != nil {
		return nil
	}
	dir, err := root.OpenRoot(id)
	if err != nil {
		return nil
	}
	if !sameDir(dir) || !sameDir(root) {
		dir.Close()
		return nil
	}
	return dir
}

func save(dir *os.Root, name string, write func(io.Writer) error) bool {
	if !sameDir(dir) {
		return false
	}
	f, err := dir.OpenFile(name, os.O_WRONLY|os.O_CREATE|os.O_EXCL, 0600)
	if err != nil {
		return false
	}
	defer f.Close()
	return write(f) == nil && f.Sync() == nil && sameMember(dir, name, f) && sameDir(dir)
}
func saveJSON(dir *os.Root, name string, data any) bool {
	return save(dir, name, func(w io.Writer) error { return json.NewEncoder(w).Encode(data) })
}

// Capture only the disposable desktop. Bound guest bytes and pixels, verify
// chunk transport, then encode pixels alone (no guest PNG metadata).
func (p *plan) capture(ctx context.Context, w *workspace, s *session, launching *application) bool {
	file := "/private/tmp/atelier-" + rand.Text() + ".png"
	if !w.captureScreen(ctx, file) {
		return false
	}
	out, ok := w.guest(ctx, "/usr/bin/stat", "-f", "%z", file)
	size, err := strconv.Atoi(out)
	if !ok || err != nil || size <= 0 || size > 8<<20 {
		return false
	}
	const block = 1 << 20
	var data bytes.Buffer
	for off := 0; off < size; off += block {
		b, code := w.execute(ctx, nil, "exec", "probe", "/bin/dd", "if="+file, "bs=1048576", "skip="+strconv.Itoa(off/block), "count=1")
		if code != 0 || len(b) != min(block, size-off) {
			return false
		}
		data.WriteString(b)
	}
	sum, ok := w.guest(ctx, "/usr/bin/shasum", "-a", "256", file)
	if !ok || sum != fmt.Sprintf("%x  %s", sha256.Sum256(data.Bytes()), file) {
		return false
	}
	cfg, err := png.DecodeConfig(bytes.NewReader(data.Bytes()))
	if err != nil || cfg.Width != 1440 || cfg.Height != 900 {
		return false
	}
	img, err := png.Decode(&data)
	// An initial frame from a replaced app must never become evidence.
	if err != nil || launching != nil && !launching.running(ctx, false) || ctx.Err() != nil {
		return false
	}
	name := fmt.Sprintf("guest-%02d.png", len(s.Screenshots)+1)
	if !save(p.evidence, name, func(out io.Writer) error { return png.Encode(out, img) }) {
		return false
	}
	s.Screenshots = append(s.Screenshots, name)
	return true
}

// Startup failures may leave a consent prompt visible. Export only the
// check names. Captures belong to a verified launch or an explicit action.
func (p *plan) export(w *workspace, r *result, id string) bool {
	log := struct {
		JobID  string   `json:"job_id"`
		HostID string   `json:"host_id"`
		Passed []string `json:"passed"`
		Failed string   `json:"failed,omitempty"`
	}{id, w.id, r.Passed, r.Failed}
	if !saveJSON(p.evidence, "checks.json", log) {
		return false
	}
	r.Session.Log = "checks.json"
	return true
}
