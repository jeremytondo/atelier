// Package mactest validates a local Mac test base in a disposable guest.
package mactest

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"golang.org/x/sys/unix"
)

const validate = "mac_test.validate"
const pull = "mac_test.pull"
const slotBusy = "Mac test slot busy. Check job.list"

type policy struct {
	Console   *consolePolicy   `json:"console,omitempty"`
	Retire    string           `json:"retire_image,omitempty"`
	Candidate *candidatePolicy `json:"preparation,omitempty"`

	AllowStandardNetwork bool                `json:"allow_standard_network,omitempty"`
	Approvals            map[string]approval `json:"approvals,omitempty"`
	SessionImage         string              `json:"session_image,omitempty"`
	Peer                 string              `json:"peer_node_id,omitempty"`
	HostID               string              `json:"host_id"`
	Base                 string              `json:"base,omitempty"`
	Image                string              `json:"image,omitempty"`
}

// A missing base used to disable sessions, including when a pending pull
// made the rest of the policy valid. Derive it only on explicit opt-in.
type policyFile struct {
	policy
	Sessions *bool `json:"sessions,omitempty"`
}

var policySchema = rpc.SchemaFor[policyFile]()

type status struct {
	Recovery string `json:"recovery,omitempty" doc:"Cleanup or private preparation residue requiring local inspection. Check reason for current blockers."`
	HostID   string `json:"host_id"`
	Ready    bool   `json:"ready_to_validate" doc:"Can attempt local validation. Does not establish image provenance, sanitization or guest readiness."`
	Busy     bool   `json:"busy"`
	Reason   string `json:"reason,omitempty"`
}

type params struct {
	Artifact *artifact `json:"artifact,omitempty" doc:"Optional pinned ZIP in ~/atelier-mac-test/apps. Omit for baseline checks only."`
	HostID   string    `json:"host_id" doc:"The live host_id from mac_test.status on this socket."`
}

type pullParams struct {
	HostID   string   `json:"host_id" doc:"The live host_id from mac_test.status on this socket."`
	Artifact artifact `json:"artifact" doc:"Required pinned Developer ID ZIP in ~/atelier-mac-test/apps."`
}

type result struct {
	DeniedCheck           string         `json:"denied_check,omitempty" doc:"Owner probe reported denial for this verified running build on this image."`
	AppChecks             []string       `json:"app_checks,omitempty" doc:"Owner-required checks for this image. Require app_NAME in passed for every listed name before interacting. Absent for clean."`
	Approval              string         `json:"approval,omitempty" doc:"Exact owner-approved name for a preapproved session."`
	Network               networkMode    `json:"network,omitempty" doc:"Effective interactive boot network. Standard uses stock Tart networking. Offline discards guest packets."`
	Permissions           permissionMode `json:"permissions,omitempty" doc:"Selected app permission policy."`
	Session               *session       `json:"session,omitempty"`
	Image                 string         `json:"image,omitempty" doc:"Approved immutable digest selected for this session or pull."`
	InstalledBase         string         `json:"installed_base,omitempty" doc:"New stopped standalone base. Selection remains manual."`
	VerifiedArtifact      *artifact      `json:"verified_artifact,omitempty" doc:"Present after both ZIP hashes, Developer ID signature and bundle identity match, including if Gatekeeper rejects execution."`
	DeveloperIDAssessment string         `json:"developer_id_assessment" doc:"Guest spctl verdict for the verified build. One of not_tested, accepted, rejected or error. Never grants publication approval."`
	Passed                []string       `json:"passed" doc:"Checks completed in order, including on partial failure."`
	Failed                string         `json:"failed,omitempty" doc:"First incomplete check."`
	TartExit              *int           `json:"tart_exit,omitempty" doc:"Exit code of Tart or its session guard before teardown. A signal to the direct child reports -1. A guard reports 255 if Tart was signaled."`
	CleanupError          string         `json:"cleanup_error,omitempty" doc:"Local inspection steps when cleanup could not be verified, even after cancellation."`
	Clean                 bool           `json:"clean" doc:"The owned run process is gone and the private Tart workspace was removed."`
}

func (r result) HistoryResult() any { return r }

type statusProbe struct {
	done   chan struct{}
	result status
}

type host struct {
	jumpLimit                        time.Duration
	jump                             *jumpSession
	listenJump                       jumpListener
	disconnect                       context.CancelFunc
	consoleIdle                      time.Duration
	verifyHelper                     func(context.Context, string) bool
	installing                       string
	guard                            bool
	home, id, tart, workspace, stage string
	capacity                         func(string) bool
	sandbox                          func(context.Context, string) []string
	transport                        http.RoundTripper
	supported                        bool
	verify                           func(context.Context, string) bool
	cloneFile                        func(*os.File, *os.Root, string) (*os.File, error)
	// POSIX record locks are process-wide. Closing even a second status
	// probe's descriptor would release the base lock held during clone.
	admission sync.Mutex // serializes preflights and guards active and live
	live      *liveSession
	active    bool // only an admitted job holds the slot
	probeMu   sync.Mutex
	probe     *statusProbe
}

// Register exposes local readiness on all platforms so ineligible hosts can explain why.
func Register(s *server.Server) {
	home, _ := os.UserHomeDir()
	h := &host{
		listenJump: listenJump, verifyHelper: verifyConsoleHelper, guard: true, home: home, supported: runtime.GOOS == "darwin" && runtime.GOARCH == "arm64" && filepath.IsAbs(home),
		verify: verifyTart, cloneFile: cloneFile, capacity: pullCapacity, sandbox: pullSandbox,
		transport: &http.Transport{DisableKeepAlives: true},
	}
	h.register(s)
}

func (h *host) register(s *server.Server) {
	h.id = s.HostID()
	h.tart = tartPath(h.home)
	h.workspace = filepath.Join(h.home, ".tart", "atelier-validation")
	h.stage = filepath.Join(h.home, ".tart", "atelier-pull")
	// Discovery reports platform support. Status explains the private
	// opt-in and live tool, base and slot checks without running a VM.
	s.AddCapability("mac_test", func(context.Context) bool { return h.supported })
	h.registerSelection(s)
	h.registerProject(s)
	h.registerRequests(s)
	h.registerAttendance(s)
	h.registerConsole(s)
	h.registerSessions(s)
	example := job.ExampleStart(validate)
	rpc.Register(s.Registry(), rpc.Spec{
		Name:      "mac_test.status",
		Summary:   "Check this Mac's private opt-in, signed Tart installation and stopped local base.",
		Safety:    rpc.ReadOnly,
		LocalOnly: true,
		Examples:  []rpc.Example{{Title: "Available for validation", Params: struct{}{}, Result: status{HostID: example.HostID, Ready: true}}},
	}, func(ctx context.Context, _ struct{}) (status, error) {
		st, err := h.status(ctx)
		if err == nil && !st.Busy {
			for _, snap := range s.Jobs().List("") {
				if (!sessionKind(snap.Kind) && snap.Kind != attend) || !snap.Done() {
					continue
				}
				var summary struct{ Clean bool }
				if json.Unmarshal(snap.Result, &summary) != nil || !summary.Clean {
					st.Recovery = "Last recorded session did not confirm cleanup. Check current status and inspect ~/.tart/atelier-validation if present. Ask the initiating coordinator to check its job. Preserve uncertain entries"
				}
				break
			}
		}
		if err == nil && !st.Busy {
			h.admission.Lock()
			if h.installing == "" {
				st.Recovery = strings.TrimSpace(st.Recovery + " " + h.preparationResidue())
				if db, e := h.records(); e == nil {
					st.Recovery = strings.TrimSpace(st.Recovery + " " + h.requestResidue(db))
				}
			}
			h.admission.Unlock()
		}
		return st, err
	})
	job.RegisterStart[result](s.Registry(), rpc.Spec{
		Name:        validate,
		Capability:  "mac_test",
		Summary:     "Validate a fresh offline clone of this Mac's opted-in local base, then remove it.",
		Safety:      rpc.Mutating,
		LocalOnly:   true,
		Description: "Requires the owner to opt in on this Mac with a private ~/.config/atelier/mac-test.json containing host_id. Select a stopped standalone VM in ~/.tart/vms with base, or set sessions to true and supply an approved session_image to enable sessions and validate that installed VM. With an artifact, verify its SHA-256 here and in the guest, then check its Developer ID signature, build identity and Gatekeeper execution assessment in the guest without launching the app. Without an artifact, the Gatekeeper check only confirms assessments are enabled. Neither mode approves image publication.",
		Notes:       []string{"Use job.wait for checks and cleanup. After a lost reply inspect job.list on this host. Never replay an uncertain start. An interrupted workspace blocks another run until inspected locally."},
		Examples:    []rpc.Example{{Title: "Validate this host", Params: params{HostID: example.HostID}, Result: example}},
	}, func(ctx context.Context, p params) (job.Snapshot, error) {
		return h.start(ctx, s, validate, p)
	})
	example = job.ExampleStart(pull)
	job.RegisterStart[result](s.Registry(), rpc.Spec{
		Name: pull, Capability: "mac_test", Safety: rpc.Mutating, LocalOnly: true,
		Summary:     "Pull this host's approved private digest and validate a disposable offline clone before retaining a new base.",
		Description: "Requires image in the private mac-test.json policy and a pinned artifact. Uses only the saved service login for the fixed GHCR repository. Never changes base selection. Inspect job.list on this socket after an uncertain reply. Do not replay.",
		Examples:    []rpc.Example{{Title: "Pull and validate", Params: pullParams{HostID: example.HostID, Artifact: artifact{Basename: "Example.zip", SHA256: strings.Repeat("0", 64), AppName: "Example.app", TeamID: "12345ABCDE", BundleID: "com.example.Example", Version: "1.0", Build: "1"}}, Result: example}},
	}, func(ctx context.Context, p pullParams) (job.Snapshot, error) {
		return h.start(ctx, s, pull, params{HostID: p.HostID, Artifact: &p.Artifact})
	})
}

func (h *host) start(ctx context.Context, s *server.Server, kind string, p params) (job.Snapshot, error) {
	if h.id == "" || p.HostID != h.id {
		return job.Snapshot{}, rpc.NewError(rpc.CodeRefused, "host_id does not match this server").WithField("host_id")
	}
	if p.Artifact != nil && !p.Artifact.valid() {
		return job.Snapshot{}, rpc.NewError(rpc.CodeBadRequest, "invalid artifact pin. Check the ZIP and app basenames, SHA-256, Developer ID team, bundle ID, version and build").WithField("artifact")
	}
	h.admission.Lock()
	defer h.admission.Unlock()
	if h.active {
		return job.Snapshot{}, rpc.NewError(rpc.CodeUnavailable, slotBusy)
	}
	// Transfer the slot and the locked, approved source to the worker only
	// after job admission. No workspace exists before durable acceptance.
	var base *vmFiles
	var approved policy
	var failure *rpc.Error
	if kind == pull {
		approved, failure = h.pullPreflight(ctx)
	} else {
		base, failure = h.preflight(ctx)
	}
	if failure != nil {
		return job.Snapshot{}, failure
	}
	snap, startErr := s.Jobs().Start(kind, func(ctx context.Context, j *job.Job) (any, error) {
		defer func() {
			h.admission.Lock()
			if base != nil {
				base.close()
			}
			h.active = false
			h.admission.Unlock()
		}()
		if kind == pull {
			return h.pull(ctx, j, approved, p.Artifact)
		}
		return h.run(ctx, j, base, p.Artifact)
	})
	h.active = startErr == nil
	if startErr != nil && base != nil {
		base.close()
	}
	return snap, startErr
}

// A shared probe has its own bounded preflight. Each caller can leave
// independently without turning another caller's result into a failure.
func (h *host) status(ctx context.Context) (status, error) {
	h.probeMu.Lock()
	if h.probe == nil {
		h.probe = &statusProbe{done: make(chan struct{})}
		go h.checkStatus(h.probe)
	}
	probe := h.probe
	h.probeMu.Unlock()
	select {
	case <-ctx.Done():
		return status{}, ctx.Err()
	case <-probe.done:
		return probe.result, nil
	}
}

func (h *host) checkStatus(probe *statusProbe) {
	h.admission.Lock()
	defer h.admission.Unlock()
	st := status{HostID: h.id}
	if h.active {
		st.Busy = true
		st.Reason = slotBusy
	} else if base, failure := h.preflight(context.Background()); failure != nil {
		st.Reason = failure.Message
	} else {
		base.close()
		st.Ready = true
	}
	h.probeMu.Lock()
	h.probe = nil
	probe.result = st
	close(probe.done)
	h.probeMu.Unlock()
}

var localName = regexp.MustCompile(`^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$`)

func singleLink(info os.FileInfo) bool {
	st, ok := info.Sys().(*syscall.Stat_t)
	return ok && st.Nlink == 1 && int(st.Uid) == os.Geteuid()
}

func regular(info os.FileInfo) bool { return info.Mode().IsRegular() && singleLink(info) }

const privateRead = unix.O_RDONLY | unix.O_CLOEXEC | unix.O_NOFOLLOW | unix.O_NONBLOCK

// Resolve each directory without following links. Neither parent may
// be writable by another user.
func openHomeDir(home, parent, child string) (*os.File, error) {
	dir, err := unix.Open(home, privateRead|unix.O_DIRECTORY, 0)
	if err != nil {
		return nil, err
	}
	for _, name := range []string{parent, child} {
		next, err := unix.Openat(dir, name, privateRead|unix.O_DIRECTORY, 0)
		unix.Close(dir)
		if err != nil {
			return nil, err
		}
		var st unix.Stat_t
		if unix.Fstat(next, &st) != nil || int(st.Uid) != os.Geteuid() || st.Mode&0022 != 0 {
			unix.Close(next)
			return nil, unix.EPERM
		}
		dir = next
	}
	return os.NewFile(uintptr(dir), child), nil
}

func openHomeFile(home, parent, child, filename string) *os.File {
	root, err := openHomeDir(home, parent, child)
	if err != nil {
		return nil
	}
	defer root.Close()
	dir := int(root.Fd())
	var st unix.Stat_t
	if unix.Fstatat(dir, filename, &st, unix.AT_SYMLINK_NOFOLLOW) != nil || st.Mode&unix.S_IFMT != unix.S_IFREG || st.Nlink != 1 {
		return nil
	}
	fd, err := unix.Openat(dir, filename, privateRead|unix.O_NOCTTY, 0)
	if err != nil {
		return nil
	}
	return os.NewFile(uintptr(fd), filename)
}

func (h *host) policy() (policy, bool) {
	var p policy
	f := openHomeFile(h.home, ".config", "atelier", "mac-test.json")
	if f == nil {
		return p, false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !regular(info) || info.Mode().Perm()&0077 != 0 || h.id == "" {
		return p, false
	}
	data, err := io.ReadAll(io.LimitReader(f, 4097))
	var file policyFile
	if err != nil || len(data) > 4096 || policySchema.ValidateParams(data) != nil || json.Unmarshal(data, &file) != nil {
		return policy{}, false
	}
	p = file.policy
	if p.HostID != h.id || p.Peer != "" && !localName.MatchString(p.Peer) || p.Image != "" && !registryImage(p.Image) {
		return policy{}, false
	}
	switch {
	case file.Sessions != nil:
		if !*file.Sessions || p.Base != "" || !registryImage(p.SessionImage) {
			return policy{}, false
		}
		p.Base = destination(p.SessionImage)
	case p.SessionImage != "":
		// Preserve only the exact pairing accepted by earlier servers.
		if !registryImage(p.SessionImage) || p.Base != destination(p.SessionImage) {
			return policy{}, false
		}
	case p.Base != "":
		if !localName.MatchString(p.Base) {
			return policy{}, false
		}
	case p.Image == "":
		return policy{}, false
	}
	if p.Console != nil && file.Sessions == nil || p.Retire != "" && !localImage(p.Retire) {
		return policy{}, false
	}
	if p.Candidate != nil && (!p.Candidate.valid() || p.SessionImage == "") {
		return policy{}, false
	}
	if (p.AllowStandardNetwork && p.SessionImage == "") || !h.resolveActivations(&p) || !p.validApprovals() {
		return policy{}, false
	}
	return p, true
}

func (h *host) prepare(ctx context.Context) (policy, *rpc.Error) {
	if !h.supported {
		return policy{}, rpc.NewError(rpc.CodeNotSupported, "requires an Apple silicon Mac")
	}
	p, ok := h.policy()
	if !ok {
		return policy{}, rpc.NewError(rpc.CodeRefused, "opt in with a private, owner-only ~/.config/atelier/mac-test.json for this host_id and a local base, approved pull image or explicit session selection")
	}
	if !absent(h.stage) {
		return policy{}, rpc.NewError(rpc.CodeUnavailable, "pull workspace remains at ~/.tart/atelier-pull. Check job.list and inspect locally before cleanup")
	}
	if !absent(h.workspace) {
		return policy{}, rpc.NewError(rpc.CodeUnavailable, "workspace remains at ~/.tart/atelier-validation. Inspect locally and confirm the owned Tart process has stopped before manual cleanup")
	}
	ctx, cancel := context.WithTimeout(ctx, 6*time.Second)
	defer cancel()
	if !h.verify(ctx, h.tart) || ctx.Err() != nil {
		return policy{}, rpc.NewError(rpc.CodeUnavailable, "check virtualization support and signed Tart at ~/.local/share/mise/installs/tart/"+version+"/tart.app")
	}
	return p, nil
}

func (h *host) preflight(ctx context.Context) (*vmFiles, *rpc.Error) {
	p, err := h.prepare(ctx)
	if err != nil {
		return nil, err
	}
	if p.Base == "" {
		return nil, rpc.NewError(rpc.CodeUnavailable, "no local base selected. Use mac_test.pull and select a validated base in the private policy")
	}
	base := lockBase(filepath.Join(h.home, ".tart/vms", p.Base))
	if base == nil {
		return nil, rpc.NewError(rpc.CodeUnavailable, "check that the configured standalone macOS base exists and is stopped, not suspended")
	}
	return base, nil
}

func absent(path string) bool {
	_, err := os.Lstat(path)
	return os.IsNotExist(err)
}

// Tart 2.43.0 takes a POSIX write lock on config.json while running.
// Keep the same descriptor for the lock, OS check and APFS clone.
func lockBase(path string) *vmFiles {
	if st, err := os.Lstat(path); err != nil || !st.IsDir() {
		return nil
	}
	dir, err := os.OpenRoot(path)
	if err != nil {
		return nil
	}
	base := &vmFiles{dir: dir}
	for i, name := range vmNames {
		f, err := openMember(dir, name)
		if err != nil {
			base.close()
			return nil
		}
		base.files[i] = f
		if name == "config.json" && !lockConfig(f) {
			base.close()
			return nil
		}
	}
	if !base.bound() {
		base.close()
		return nil
	}
	return base
}

func lockConfig(f *os.File) bool {
	if unix.FcntlFlock(f.Fd(), unix.F_SETLK, &unix.Flock_t{Type: unix.F_RDLCK}) != nil {
		return false
	}
	var cfg struct{ OS string }
	data, err := io.ReadAll(io.NewSectionReader(f, 0, 65537))
	return err == nil && len(data) <= 65536 && json.Unmarshal(data, &cfg) == nil && cfg.OS == "darwin"
}
