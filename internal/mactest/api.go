// Package mactest validates a local Mac test base in a disposable guest.
package mactest

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"sync"
	"syscall"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"golang.org/x/sys/unix"
)

const validate = "mac_test.validate"

type policy struct {
	HostID string `json:"host_id"`
	Base   string `json:"base"`
}

var policySchema = rpc.SchemaFor[policy]()

type status struct {
	HostID string `json:"host_id"`
	Ready  bool   `json:"ready_to_validate" doc:"Can attempt local validation. Does not establish image provenance, sanitization or guest readiness."`
	Busy   bool   `json:"busy"`
	Reason string `json:"reason,omitempty"`
}

type params struct {
	Artifact *artifact `json:"artifact,omitempty" doc:"Optional pinned ZIP in ~/atelier-mac-test/apps. Omit for baseline checks only."`
	HostID   string    `json:"host_id" doc:"The live host_id from mac_test.status on this socket."`
}

type result struct {
	VerifiedArtifact      *artifact `json:"verified_artifact,omitempty" doc:"Present after both ZIP hashes, Developer ID signature and bundle identity match, including if Gatekeeper rejects execution."`
	DeveloperIDAssessment string    `json:"developer_id_assessment" doc:"Guest spctl verdict for the verified build. One of not_tested, accepted, rejected or error. Never grants publication approval."`
	Passed                []string  `json:"passed" doc:"Checks completed in order, including on partial failure."`
	Failed                string    `json:"failed,omitempty" doc:"First incomplete check."`
	TartExit              *int      `json:"tart_exit,omitempty" doc:"Exit code if tart run ended before teardown. A signal is reported as -1."`
	CleanupError          string    `json:"cleanup_error,omitempty" doc:"Local inspection steps when cleanup could not be verified, even after cancellation."`
	Clean                 bool      `json:"clean" doc:"The owned run process is gone and the private Tart workspace was removed."`
}

func (r result) HistoryResult() any { return r }

type statusProbe struct {
	done   chan struct{}
	result status
}

type host struct {
	home, id, tart, workspace string
	supported                 bool
	verify                    func(context.Context, string) bool
	// POSIX record locks are process-wide. Closing even a second status
	// probe's descriptor would release the base lock held during clone.
	admission sync.Mutex // serializes preflights and guards active
	active    bool       // only an admitted job holds the slot
	probeMu   sync.Mutex
	probe     *statusProbe
}

// Register exposes local readiness on all platforms so ineligible hosts can explain why.
func Register(s *server.Server) {
	home, _ := os.UserHomeDir()
	h := &host{home: home, supported: runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" && filepath.IsAbs(home), verify: verifyTart}
	h.register(s)
}

func (h *host) register(s *server.Server) {
	h.id = s.HostID()
	h.tart = filepath.Join(h.home, ".local/share/mise/installs/tart", version, "tart.app/Contents/MacOS/tart")
	h.workspace = filepath.Join(h.home, ".tart", "atelier-validation")
	// Discovery reports platform support. Status explains the private
	// opt-in and live tool, base and slot checks without running a VM.
	s.AddCapability("mac_test", func(context.Context) bool { return h.supported })
	example := job.ExampleStart(validate)
	rpc.Register(s.Registry(), rpc.Spec{
		Name:      "mac_test.status",
		Summary:   "Check this Mac's private opt-in, signed Tart installation and stopped local base.",
		Safety:    rpc.ReadOnly,
		LocalOnly: true,
		Examples:  []rpc.Example{{Title: "Available for validation", Params: struct{}{}, Result: status{HostID: example.HostID, Ready: true}}},
	}, func(ctx context.Context, _ struct{}) (status, error) {
		return h.status(ctx)
	})
	job.RegisterStart[result](s.Registry(), rpc.Spec{
		Name:        validate,
		Capability:  "mac_test",
		Summary:     "Validate a fresh offline clone of this Mac's opted-in local base, then remove it.",
		Safety:      rpc.Mutating,
		LocalOnly:   true,
		Description: "Requires a private ~/.config/atelier/mac-test.json containing host_id and base (a stopped standalone VM in ~/.tart/vms). Only the owner may enable this on each Mac. With an artifact, verify its SHA-256 here and in the guest, then check its Developer ID signature, build identity and Gatekeeper execution assessment in the guest without launching the app. Omission checks Gatekeeper settings only. Neither mode approves image publication.",
		Notes:       []string{"Use job.wait for checks and cleanup. After a lost reply inspect job.list on this host. Never replay an uncertain start. An interrupted workspace blocks another run until inspected locally."},
		Examples:    []rpc.Example{{Title: "Validate this host", Params: params{HostID: example.HostID}, Result: example}},
	}, func(ctx context.Context, p params) (job.Snapshot, error) {
		if h.id == "" || p.HostID != h.id {
			return job.Snapshot{}, rpc.NewError(rpc.CodeRefused, "host_id does not match this server").WithField("host_id")
		}
		if p.Artifact != nil && !p.Artifact.valid() {
			return job.Snapshot{}, rpc.NewError(rpc.CodeBadRequest, "invalid artifact pin. Check the ZIP and app basenames, SHA-256, Developer ID team, bundle ID, version and build").WithField("artifact")
		}
		h.admission.Lock()
		defer h.admission.Unlock()
		if h.active {
			return job.Snapshot{}, rpc.NewError(rpc.CodeUnavailable, "validation slot busy. Check job.list")
		}
		// Transfer the slot and the locked, approved source to the worker only
		// after job admission. No workspace exists before durable acceptance.
		base, lock, err := h.preflight(ctx)
		if err != nil {
			return job.Snapshot{}, err
		}
		snap, startErr := s.Jobs().Start(validate, func(ctx context.Context, j *job.Job) (any, error) {
			defer func() {
				h.admission.Lock()
				lock.Close()
				h.active = false
				h.admission.Unlock()
			}()
			return h.run(ctx, j, base, p.Artifact)
		})
		h.active = startErr == nil
		if startErr != nil {
			lock.Close()
		}
		return snap, startErr
	})
}

func (h *host) status(ctx context.Context) (st status, err error) {
	// Share a concurrent preflight without caching readiness across requests.
	h.probeMu.Lock()
	if probe := h.probe; probe != nil {
		h.probeMu.Unlock()
		select {
		case <-probe.done:
			return probe.result, nil
		case <-ctx.Done():
			return status{}, ctx.Err()
		}
	}
	probe := &statusProbe{done: make(chan struct{})}
	h.probe = probe
	h.probeMu.Unlock()
	st.HostID = h.id
	h.admission.Lock()
	defer func() {
		h.probeMu.Lock()
		probe.result = st
		h.probe = nil
		close(probe.done)
		h.probeMu.Unlock()
		h.admission.Unlock()
	}()
	if h.active {
		st.Busy = true
		st.Reason = "validation in progress"
		return st, nil
	}
	_, lock, failure := h.preflight(ctx)
	if failure != nil {
		st.Reason = failure.Message
	} else {
		lock.Close()
		st.Ready = true
	}
	return st, nil
}

var localName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func regular(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && info.Mode().IsRegular() && st.Nlink == 1 && int(st.Uid) == os.Geteuid()
}

func (h *host) policy() (policy, bool) {
	var p policy
	f, err := os.OpenFile(filepath.Join(h.home, ".config/atelier/mac-test.json"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return p, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !regular(info) || info.Mode().Perm()&0077 != 0 || h.id == "" {
		return p, false
	}
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	ok := err == nil && len(data) <= 4096 && policySchema.ValidateParams(data) == nil && json.Unmarshal(data, &p) == nil && p.HostID == h.id && localName.MatchString(p.Base)
	return p, ok
}

func (h *host) preflight(ctx context.Context) (string, *os.File, *rpc.Error) {
	if !h.supported {
		return "", nil, rpc.NewError(rpc.CodeNotSupported, "requires an Apple silicon Mac")
	}
	p, ok := h.policy()
	if !ok {
		return "", nil, rpc.NewError(rpc.CodeRefused, "opt in with a private, owner-only ~/.config/atelier/mac-test.json for this host_id and a local base")
	}
	if !absent(h.workspace) {
		return "", nil, rpc.NewError(rpc.CodeUnavailable, "previous validation workspace remains at ~/.tart/atelier-validation. Check job.list and confirm the owned Tart process has stopped before manual cleanup")
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	if !h.verify(ctx, h.tart) || ctx.Err() != nil {
		return "", nil, rpc.NewError(rpc.CodeUnavailable, "check virtualization support and signed Tart at ~/.local/share/mise/installs/tart/"+version+"/tart.app")
	}
	base := filepath.Join(h.home, ".tart/vms", p.Base)
	lock := lockBase(base)
	if lock == nil {
		return "", nil, rpc.NewError(rpc.CodeUnavailable, "check that the configured standalone macOS base exists and is stopped, not suspended")
	}
	return base, lock, nil
}

func absent(path string) bool {
	_, err := os.Lstat(path)
	return os.IsNotExist(err)
}

// Tart 2.43.0 holds an fcntl write lock on config.json while running.
// A read lock excludes starts and deletes but permits Tart's clone reader.
func lockBase(base string) *os.File {
	if st, err := os.Lstat(base); err != nil || !st.IsDir() {
		return nil
	}
	f, err := os.OpenFile(filepath.Join(base, "config.json"), os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	st, err := f.Stat()
	if err != nil || !regular(st) || unix.FcntlFlock(f.Fd(), unix.F_SETLK, &unix.Flock_t{Type: unix.F_RDLCK}) != nil {
		f.Close()
		return nil
	}
	var cfg struct{ OS string }
	data, err := io.ReadAll(io.LimitReader(f, 65537))
	if err != nil || len(data) > 65536 || json.Unmarshal(data, &cfg) != nil || cfg.OS != "darwin" {
		f.Close()
		return nil
	}
	for _, name := range []string{"state.vzvmsave", "manifest.json", "overlay.asif"} {
		if !absent(filepath.Join(base, name)) {
			f.Close()
			return nil
		}
	}
	for _, name := range []string{"nvram.bin", "disk.img"} {
		if st, err := os.Lstat(filepath.Join(base, name)); err != nil || !regular(st) {
			f.Close()
			return nil
		}
	}
	return f
}
