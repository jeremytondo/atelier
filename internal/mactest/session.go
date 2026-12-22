package mactest

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

const run = "mac_test.start"
const legacyRun = "mac_test.run"

func sessionKind(kind string) bool { return kind == run || kind == legacyRun }

type runParams struct {
	modeParams
	Network        networkMode `json:"network,omitempty" doc:"Omitting network requests standard. Standard requires owner opt-in and can reach the internet, LAN and private services as the Mac’s Tailscale node without a guest login. Other Atelier machines may grant the guest owner access, including service restarts and permitted file transfers. Choose offline before launching unfamiliar software."`
	HostID         string      `json:"host_id" doc:"Pin the live host selected by mac_test.select."`
	Image          string      `json:"image" doc:"Pin the selected host's exact approved image digest reference."`
	Artifact       artifact    `json:"artifact"`
	TimeoutSeconds int         `json:"timeout_seconds,omitempty" doc:"Whole session budget in seconds (1–600, default 600), followed by bounded teardown."`
}

type session struct {
	RequestBinding string        `json:"request_binding,omitempty"`
	VSock          string        `json:"vsock_binding,omitempty"`
	Clone          string        `json:"clone_binding,omitempty"`
	Socket         string        `json:"socket_binding,omitempty"`
	Owner          string        `json:"owner" doc:"Opaque initiating principal binding."`
	Expires        time.Time     `json:"expires_at"`
	PID            int           `json:"pid,omitempty" doc:"Verified guest app PID at launch."`
	Start          string        `json:"process_start_identity_decimal,omitempty" doc:"Peekaboo process generation at launch. Recheck before input."`
	Ready          bool          `json:"ready" doc:"The session is accepting a command, capture or stop at next_sequence."`
	Evidence       string        `json:"evidence,omitempty"`
	Screenshots    []string      `json:"screenshots,omitempty"`
	Log            string        `json:"log,omitempty"`
	Next           int           `json:"next_sequence,omitempty" doc:"Use this exact value once with exec, capture or stop while ready."`
	Last           *actionStatus `json:"last,omitempty" doc:"Most recent admitted request. Pending at interruption means unknown. Never repeat input."`
	Commands       []string      `json:"commands,omitempty" doc:"Private command receipts for mac_test.read."`
	Expired        bool          `json:"expired,omitempty"`
}

type actionStatus struct {
	Sequence int    `json:"sequence"`
	Outcome  string `json:"outcome"`
	File     string `json:"file,omitempty"`
}

func owner(ctx context.Context) string {
	node := server.PersonalNode(ctx)
	if node == "" {
		return ""
	}
	// Keep the original domain so owners can retrieve pre-upgrade evidence.
	return fmt.Sprintf("%x", sha256.Sum256([]byte(legacyRun+":"+node)))
}
func canAccess(ctx context.Context, raw json.RawMessage) bool {
	var r result
	return json.Unmarshal(raw, &r) == nil && r.Session != nil && r.Session.Owner != "" && r.Session.Owner == owner(ctx)
}

func (h *host) registerSessions(s *server.Server) {
	// Older private records must remain restricted and recoverable after upgrade.
	for _, kind := range []string{run, legacyRun} {
		s.Jobs().Restrict(kind, canAccess)
		s.Jobs().RegisterRecovery(kind, h.recover)
	}
	h.registerInteractive(s)
	s.RestrictTransfers(func(ctx context.Context, rel, peer string, receive, recursive bool) bool {
		return h.allowCopy(ctx, s.Jobs(), rel, peer, receive, recursive)
	})
	example := job.ExampleStart(run)
	job.RegisterStart[result](s.Registry(), rpc.Spec{
		Name: run, Safety: rpc.Mutating, Capability: "mac_test", Summary: "Start a private Mac guest. Standard networking requires owner opt-in. App grants default to clean.",
		Description: "Use mac_test.ready to check permissions and pin the matching image. Omitting network requests standard. When allow_standard_network is false, request offline explicitly or the start is refused before job creation. For unfamiliar apps request clean and offline before boot. Preapproved requires an exact approval name, matching team and bundle and all owner-configured guest app checks. Inspect choices on mac_test.ready and app_checks in the result. The job_id is the session ID. Stage a trusted pinned ZIP with atelier cp before starting. Reconnect with job.get until result.session.ready, then use mac_test.exec, mac_test.capture, mac_test.read and mac_test.stop. Check job.wait for cleanup even after job.cancel. After a lost reply inspect job.list on the same host. Never replay a launch or input. See atelier skill show mac-test.",
		Examples:    []rpc.Example{{Title: "Inspect a verified app offline", Params: runParams{Network: offline, HostID: example.HostID, Image: imagePrefix + strings.Repeat("0", 64), Artifact: artifact{Basename: "Example.zip", SHA256: strings.Repeat("0", 64), AppName: "Example.app", TeamID: "12345ABCDE", BundleID: "com.example.Example", Version: "1.0", Build: "1"}}, Result: example}},
	}, func(ctx context.Context, p runParams) (job.Snapshot, error) { return h.startSession(ctx, s.Jobs(), p) })
}

// Block recursive ancestor copies. On export both the coordinator and the
// actual data receiver must be the job's initiating personal node.
func (h *host) allowCopy(ctx context.Context, e *job.Engine, rel, peer string, receive, recursive bool) bool {
	parts := strings.Split(rel, "/")
	if strings.EqualFold(parts[0], ".tart") {
		return false
	}
	if !strings.EqualFold(parts[0], "atelier-mac-test") {
		return true
	}
	if len(parts) < 3 {
		return false
	}
	node := server.PersonalNode(ctx)
	if strings.EqualFold(parts[1], "apps") {
		if node == "@self" {
			return true
		}
		p, ok := h.policy()
		return ok && node != "" && node == peer && node == p.Peer && receive && !recursive && len(parts) == 3 && zipName.MatchString(parts[2])
	}
	if !strings.EqualFold(parts[1], "evidence") {
		return true
	}
	if !recursive || len(parts) != 3 {
		return false
	}
	if receive {
		return node == "@self" && strings.HasPrefix(parts[2], "received-")
	}
	if node == "" || node != peer || job.ValidateID(parts[2]) != nil {
		return false
	}
	snap, err := e.Get(parts[2], false)
	return err == nil && sessionKind(snap.Kind) && snap.Done() && canAccess(ctx, snap.Result)
}

func (h *host) startSession(ctx context.Context, e *job.Engine, p runParams) (job.Snapshot, error) {
	if p.HostID == "" || p.HostID != h.id || owner(ctx) == "" {
		return job.Snapshot{}, rpc.NewError(rpc.CodeRefused, "verify this host and caller before starting")
	}
	if err := p.validate(); err != nil {
		return job.Snapshot{}, err
	}
	if !validImage(p.Image) || !p.Artifact.valid() || p.TimeoutSeconds < 0 || p.TimeoutSeconds > 600 {
		return job.Snapshot{}, rpc.NewError(rpc.CodeBadRequest, "check the image, artifact and timeout against mac_test.start")
	}
	h.admission.Lock()
	defer h.admission.Unlock()
	if p.Network == "" {
		p.Network = standard
	}
	cfg, failure := h.sessionPolicy(ctx)
	if failure != nil {
		return job.Snapshot{}, failure
	}
	if p.Network == standard && !cfg.AllowStandardNetwork {
		return job.Snapshot{}, rpc.NewError(rpc.CodeRefused, `standard networking can use the Mac’s Tailscale identity. Request "network":"offline" explicitly or ask the Mac owner to set "allow_standard_network":true in private ~/.config/atelier/mac-test.json while idle`)
	}
	ready, base, manifest := h.sessionBase(ctx, p.modeParams, cfg, false)
	if base == nil {
		return job.Snapshot{}, rpc.NewError(rpc.CodeUnavailable, ready.Reason)
	}
	if p.mode() == preapproved && (p.Artifact.TeamID != ready.TeamID || p.Artifact.BundleID != ready.BundleID) {
		base.close()
		return job.Snapshot{}, rpc.NewError(rpc.CodeRefused, "artifact team_id or bundle_id does not match the owner-approved app. Inspect mac_test.ready")
	}
	if p.Image != ready.Image {
		base.close()
		return job.Snapshot{}, rpc.NewError(rpc.CodeRefused, "selected image changed. Inspect mac_test.ready")
	}
	if check := ready.Denials[p.Artifact.SHA256]; check != "" {
		base.close()
		return job.Snapshot{}, rpc.Errorf(rpc.CodeRefused, "prior denial for this ZIP at %s. %s", check, denialRecovery)
	}
	if p.TimeoutSeconds == 0 {
		p.TimeoutSeconds = 600
	}
	initial := result{AppChecks: cfg.Approvals[p.name()].Checks, Approval: p.name(), Network: p.Network, Permissions: p.mode(), Session: &session{Owner: owner(ctx), Expires: time.Now().UTC().Add(time.Duration(p.TimeoutSeconds) * time.Second)}, Image: p.Image, DeveloperIDAssessment: "not_tested", Passed: []string{}}
	snap, err := e.StartRecorded(run, initial, func(ctx context.Context, j *job.Job) (any, error) {
		defer func() { h.admission.Lock(); base.close(); h.active = false; h.admission.Unlock() }()
		r, err := h.runSession(ctx, j, p, initial, base, manifest)
		denied := r.DeniedCheck != "" && r.Failed == "app_"+r.DeniedCheck
		recovered := len(ready.Denials) > 0 && err == nil && r.Clean && r.Failed == ""
		if p.mode() == preapproved && (denied || recovered) && r.VerifiedArtifact != nil && !r.Session.Expired {
			if e := h.recordChecks(ctx, r); e != nil {
				return r, e
			}
		}
		return r, err
	})
	if err != nil {
		base.close()
	} else {
		h.active = true
	}
	return snap, err
}

// A denial identifies one verified ZIP on one digest. A different build
// can clear only the checks it actually passed on that same image.
func (h *host) recordChecks(ctx context.Context, r result) *rpc.Error {
	h.admission.Lock()
	defer h.admission.Unlock()
	if ctx.Err() != nil {
		return nil
	}
	db, e := h.records()
	if e != nil {
		return e
	}
	if r.DeniedCheck != "" {
		if db.Denials == nil {
			db.Denials = make(map[string]map[string]string)
		}
		if db.Denials[r.Image] == nil {
			db.Denials[r.Image] = make(map[string]string)
		}
		db.Denials[r.Image][r.VerifiedArtifact.SHA256] = r.Failed
	} else {
		for hash, check := range db.Denials[r.Image] {
			if slices.Contains(r.Passed, check) {
				delete(db.Denials[r.Image], hash)
			}
		}
		if len(db.Denials[r.Image]) == 0 {
			delete(db.Denials, r.Image)
		}
	}
	return h.saveRecords(db)
}

func (h *host) runSession(ctx context.Context, j *job.Job, p runParams, initial result, base *vmFiles, m *imageManifest) (r result, err error) {
	ctx, cancel := context.WithDeadline(ctx, initial.Session.Expires)
	defer cancel()
	r = initial
	r.Clean = true
	evidence := h.newEvidence(j.ID())
	defer func() {
		if r.Session.Expired && r.CleanupError == "" {
			err = rpc.NewError(rpc.CodeUnavailable, "session expired")
		}
		if evidence != nil {
			defer evidence.Close()
			if !saveJSON(evidence, "result.json", r) && err == nil {
				r.Failed = "export_result"
				err = rpc.NewError(rpc.CodeUnavailable, "could not export the cleanup result")
			}
		}
	}()
	if evidence == nil {
		r.Failed = "evidence"
		return r, rpc.NewError(rpc.CodeUnavailable, "cannot reserve fresh private evidence directory")
	}
	r.Session.Evidence = "~/atelier-mac-test/evidence/" + filepath.Base(evidence.Name())
	check := r.check(j, ctx)
	var data []byte
	if !check("artifact_sha256", func() bool { data = p.Artifact.read(h.home); return data != nil }) {
		return r, rpc.NewError(rpc.CodeRefused, "check the staged ZIP and SHA-256")
	}
	if !check("offline_image", func() bool {
		return m.verifyStopped(ctx, base)
	}) {
		return r, rpc.NewError(rpc.CodeRefused, "offline base does not match the pinned manifest or the check was interrupted")
	}
	plan := &plan{evidence: evidence}
	return h.validateClone(ctx, j, base, &p.Artifact, data, r, plan)
}
