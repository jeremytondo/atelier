package mactest

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

const attend = "mac_test.attend"
const attendedMode networkMode = "attended-offline"
const attendedLimit = 15 * time.Minute

// The owner independently pins every executable input for this one request.
// No RPC may write that policy or supply an installer.
type candidatePolicy struct {
	Requirements
	ID        string   `json:"request_id"`
	Clean     string   `json:"clean_image"`
	Artifact  artifact `json:"artifact"`
	Installer string   `json:"installer_sha256"`
}

func (p candidatePolicy) valid() bool {
	return p.Image != "clean" && p.validate() == nil && p.ID != "" && registryImage(p.Clean) && p.Artifact.valid() && digest.MatchString(p.Installer)
}
func (r preparation) trusted(p *candidatePolicy) bool {
	return p != nil && p.ID == r.ID && p.Image == r.Image && slices.Equal(p.Permissions, r.Permissions) && p.Clean == r.Clean && r.Artifact != nil && *r.Artifact == p.Artifact
}

type attendance struct {
	removed string
	*staging
	cfg       policy
	request   preparation
	installer []byte
	viewer    *viewer
}

func (h *host) registerAttendance(s *server.Server) {
	s.Jobs().Restrict(attend, func(ctx context.Context, _ json.RawMessage) bool { return server.PersonalNode(ctx) == "@self" })
	s.Jobs().RegisterRecovery(attend, h.recover)
	ex := job.ExampleStart(attend)
	job.RegisterStart[result](s.Registry(), rpc.Spec{Name: attend, Examples: []rpc.Example{{Title: "Open the offline guest locally", Params: requestRef{ex.HostID, "REQUEST_ID"}, Result: ex}}, Safety: rpc.Mutating, Capability: "mac_test", LocalOnly: true, Summary: "Owner only. Open a local offline Tart window, then verify a fresh headless clone and install a stopped candidate.", Description: "Requires explicit preparation pins in mac-test.json and the reviewed installer. The owner types Done in guest Terminal. No remote access. Inspect job.wait for the digest before manually activating in approvals. After interruption check job.list and cleanup before retrying."}, func(ctx context.Context, p requestRef) (job.Snapshot, error) {
		return h.startAttendance(ctx, s.Jobs(), p, nil)
	})
	rpc.Register(s.Registry(), rpc.Spec{Name: "mac_test.remove_image", Examples: []rpc.Example{{Title: "Retire a local candidate", Params: removal{ex.HostID, localPrefix + strings.Repeat("0", 64)}}}, Summary: "Remove one stopped local candidate explicitly retired in private policy.", Safety: rpc.Mutating, LocalOnly: true, Capability: "mac_test", RequireRevision: true}, h.removeImage)
}

func (h *host) startAttendance(ctx context.Context, e *job.Engine, p requestRef, v *viewer) (job.Snapshot, error) {
	h.admission.Lock()
	defer h.admission.Unlock()
	var cfg policy
	if v != nil {
		current, ok := h.policy()
		if !ok || !current.equal(v.policy) || ctx.Err() != nil || !current.Console.valid() || !slices.Contains(current.Console.Nodes, server.PersonalNode(ctx)) {
			return job.Snapshot{}, rpc.NewError(rpc.CodeRefused, "owner console policy changed")
		}
		cfg = current
	} else {
		var failure *rpc.Error
		cfg, failure = h.sessionPolicy(ctx)
		if failure != nil {
			return job.Snapshot{}, failure
		}
	}
	db, failure := h.records()
	if failure != nil {
		return job.Snapshot{}, failure
	}
	i := slices.IndexFunc(db.Requests, func(r preparation) bool { return r.ID == p.ID })
	if p.HostID != h.id || i < 0 {
		return job.Snapshot{}, rpc.NewError(rpc.CodeRefused, "check the host and pending request in mac_test.inventory")
	}
	r := db.Requests[i]
	if _, reason := r.changedBinding(cfg, db); reason != "" {
		return job.Snapshot{}, rpc.NewError(rpc.CodeRefused, reason)
	}
	if v != nil && v.jump != nil && (r.Artifact == nil || *r.Artifact != *v.jump.request.Artifact || !r.matches(v.jump.request.prepareParams)) {
		return job.Snapshot{}, rpc.NewError(rpc.CodeRefused, "owner request changed")
	}
	if v == nil && !r.trusted(cfg.Candidate) || v != nil && !r.permitted(cfg) {
		return job.Snapshot{}, rpc.NewError(rpc.CodeRefused, "check the request, owner-approved preparation inputs and clean base")
	}
	if v != nil && v.jump != nil && !h.active {
		if advice := h.cleanupAdvice(db); advice != "" {
			return job.Snapshot{}, rpc.NewError(rpc.CodeUnavailable, advice)
		}
	}
	ready, base, m := h.sessionBase(ctx, modeParams{}, cfg, false)
	if base == nil {
		return job.Snapshot{}, rpc.NewError(rpc.CodeUnavailable, ready.Reason)
	}
	initial := result{Network: offline, Session: &session{RequestBinding: r.binding(), Owner: owner(ctx), Expires: time.Now().UTC().Add(30 * time.Minute)}, Approval: r.Image, AppChecks: r.Permissions, DeveloperIDAssessment: "not_tested", Clean: true, Passed: []string{}}
	a := attendance{staging: &staging{host: h}, cfg: cfg, request: r, viewer: v}
	snap, err := e.StartRecorded(attend, initial, func(jobCtx context.Context, j *job.Job) (any, error) {
		defer func() {
			h.admission.Lock()
			defer h.admission.Unlock()
			base.close()
			h.active = false
			h.installing = ""
			h.disconnect = nil
			h.jump = nil
		}()
		ctx, cancel := context.WithDeadline(jobCtx, initial.Session.Expires)
		defer cancel()
		if v != nil {
			defer v.end()
			v.done = context.AfterFunc(v.ctx, cancel)
			defer v.done()
			if v.jump != nil {
				defer context.AfterFunc(ctx, v.jump.stop)()
				go v.jump.watch()
			}
		}
		out, err := a.run(ctx, j, initial, base, m)
		if err != nil {
			// Keep the interrupted step in the job result, but distinguish
			// losing the viewer from exhausting the guest readiness timeout.
			disconnected := v != nil && !v.ready.Load() && v.ctx.Err() != nil && ctx.Err() == context.Canceled && out.Clean
			failure := out.Failed
			if v != nil && v.jump != nil && jobCtx.Err() != nil {
				failure = "interrupted"
			} else if disconnected && v.jump == nil {
				failure = "console_disconnected_during_startup"
			} else if failure == "" {
				failure = "interrupted_or_unconfirmed"
			}
			h.admission.Lock()
			if v != nil && v.jump != nil && h.disconnect != nil {
				failure = v.jump.failure(failure)
			}
			e := h.recordFailure(initial.Session.RequestBinding, failure)
			h.admission.Unlock()
			if e != nil {
				return out, e
			}
		}
		return out, err
	})
	if err != nil {
		base.close()
	} else {
		h.active = true
		h.installing = p.ID
		if v != nil {
			h.disconnect = v.end
			h.jump = v.jump
		}
	}
	return snap, err
}

func (a *attendance) readInstaller(pin string) bool {
	f := openHomeFile(a.home, ".config", "atelier", "mac-test-"+a.request.Image+".sh")
	if f == nil {
		return false
	}
	defer f.Close()
	info, err := f.Stat()
	if err != nil || !regular(info) || info.Mode().Perm()&0077 != 0 || info.Size() < 1 || info.Size() > 256<<10 {
		return false
	}
	data, err := io.ReadAll(io.LimitReader(f, 256<<10+1))
	hash := sha256.Sum256(data)
	if err != nil || hex.EncodeToString(hash[:]) != pin {
		return false
	}
	a.installer = data
	return true
}

func (a *attendance) current(ctx context.Context) bool {
	cfg, ok := a.policy()
	if !ok || !cfg.equal(a.cfg) {
		if a.viewer != nil && a.viewer.jump != nil {
			a.viewer.jump.stopWithReason("jump_authorization_lost")
		}
		return false
	}
	return ctx.Err() == nil
}

func (a *attendance) run(ctx context.Context, j *job.Job, r0 result, base *vmFiles, m *imageManifest) (r result, err error) {
	r = r0
	pin := a.request.Artifact
	data := a.requestZIP(a.request)
	var installer string
	if a.viewer != nil {
		installer = a.cfg.Console.Projects[a.request.Image].Installer
	} else {
		installer = a.cfg.Candidate.Installer
	}
	if data == nil {
		r.Failed = "request_zip"
		return r, rpc.NewError(rpc.CodeRefused, restoreZIP)
	}
	if !a.readInstaller(installer) {
		r.Failed = "check_pinned_inputs"
		return r, rpc.NewError(rpc.CodeRefused, "check the private reviewed installer against owner pins")
	}
	j.Progress("verify_clean_base", nil)
	if !m.verifyStopped(ctx, base) || !a.current(ctx) {
		r.Failed = "verify_clean_base"
		return r, rpc.NewError(rpc.CodeRefused, "check the clean manifest and owner policy")
	}
	defer func() {
		if a.dir != nil && !a.cleanup() {
			r.Clean = false
			r.CleanupError = "inspect ~/.tart/atelier-preparation-* and job result before retrying. Preserve ambiguous candidates"
			err = rpc.NewError(rpc.CodeUnavailable, r.CleanupError)
		}
	}()
	jump := a.viewer != nil && a.viewer.jump != nil
	if jump {
		j.Progress("verify_jump_seed", nil)
		p := a.cfg.Console.Jump
		if p.Clean != a.request.Clean || !a.seedAvailable() {
			r.Failed = "verify_jump_seed"
			return r, rpc.NewError(rpc.CodeRefused, "check private Jump seed and clean binding")
		}
		seed := lockBase(a.seedPath())
		if seed == nil {
			r.Failed = "verify_jump_seed"
			return r, rpc.NewError(rpc.CodeRefused, "check stopped Jump seed")
		}
		defer seed.close()
		hashes, ok := memberHashes(ctx, seed)
		if !ok || hashes != ([3]string{p.Config, p.NVRAM, p.Disk}) || !a.current(ctx) {
			r.Failed = "verify_jump_seed"
			return r, rpc.NewError(rpc.CodeRefused, "verify Jump seed hashes and clean binding")
		}
		base = seed
	}
	r, err = a.validateClone(ctx, j, base, pin, data, r, &plan{attend: a})
	if err != nil {
		return r, err
	}
	j.Progress("hash_stopped_candidate", nil)
	hashes, ok := memberHashes(ctx, a.candidate)
	if !ok || !a.ready() || !a.current(ctx) {
		return r, rpc.NewError(rpc.CodeUnavailable, "check stopped candidate and policy")
	}
	local := localManifest{a.request.Requirements, a.request.Clean, pin.TeamID, pin.BundleID, hashes}
	a.manifest, err = json.Marshal(struct {
		Local localManifest `json:"local"`
	}{local})
	if err != nil {
		return r, err
	}
	sum := sha256.Sum256(a.manifest)
	r.Image = localPrefix + hex.EncodeToString(sum[:])
	r.Session.Clone, r.Session.Socket, r.Session.VSock = "", "", ""
	r.VerifiedArtifact = nil
	r.DeveloperIDAssessment = "not_tested"
	r, err = a.validateClone(ctx, j, a.candidate, pin, data, r, &plan{verifyRemoval: &a.removed, verifySharingOff: jump})
	if err != nil {
		return r, err
	}
	parent, err := os.OpenRoot(filepath.Dir(a.stage))
	if err != nil {
		return r, err
	}
	defer parent.Close()
	dest, err := parent.OpenRoot("vms")
	if err != nil {
		return r, err
	}
	defer dest.Close()
	a.admission.Lock()
	defer a.admission.Unlock()
	db, failure := a.records()
	if failure != nil {
		return r, failure
	}
	i := slices.IndexFunc(db.Requests, func(q preparation) bool {
		return q.ID == a.request.ID && q.Artifact != nil && *q.Artifact == *a.request.Artifact && q.matches(a.request.prepareParams) && q.Clean == a.request.Clean && q.Previous == a.request.Previous
	})
	_, changed := a.request.changedBinding(a.cfg, db)
	if i < 0 || changed != "" || !a.current(ctx) || !a.ready() || !sameDir(parent) || !sameDir(dest) || !ownedDir(dest.Name()) || !j.TrySetUncancelable() || !a.publishManifest(parent, policy{Image: r.Image}) || !a.install(dest, destination(r.Image)) {
		return r, rpc.NewError(rpc.CodeUnavailable, "installation unconfirmed. Check policy and inspect candidate destination before retrying")
	}
	r.InstalledBase = destination(r.Image)
	if a.viewer != nil {
		if db.Active == nil {
			db.Active = make(map[string]activation)
		}
		db.Active[a.request.Image] = activation{a.cfg.Console.Projects[a.request.Image], r.Image}
	}
	db.Requests = slices.Delete(db.Requests, i, i+1)
	if e := a.saveRecords(db); e != nil {
		return r, e
	}
	if !a.discardZIP(a.request) {
		r.Clean = false
		r.CleanupError = "image installed. Inspect unexpected ZIP residue in ~/.tart/atelier-requests"
		return r, rpc.NewError(rpc.CodeUnavailable, r.CleanupError)
	}
	return r, nil
}

// Snapshot only an owned, stopped standalone VM after the guest signaled
// completion and the supervised run exited normally. Never boot it again.
func (a *attendance) retain(ctx context.Context, vm *vmFiles) bool {
	if !a.current(ctx) || !vm.bound() || !lockConfig(vm.files[0]) {
		return false
	}
	// A crash while hashing or validating an already stopped candidate
	// must not monopolize the pull path or prevent use of the working base.
	path, err := os.MkdirTemp(filepath.Dir(a.stage), "atelier-preparation-")
	if err != nil {
		return false
	}
	dir, err := os.OpenRoot(path)
	if err != nil {
		return false
	}
	a.dir = dir
	if !a.bound() || dir.Mkdir("candidate", 0700) != nil {
		return false
	}
	target, err := dir.OpenRoot("candidate")
	if err != nil {
		return false
	}
	a.candidate = &vmFiles{dir: target}
	for i, name := range vmNames {
		if ctx.Err() != nil || !vm.bound() || !a.bound() || !a.candidate.bound() {
			return false
		}
		f, err := a.cloneFile(vm.files[i], target, name)
		if err != nil {
			return false
		}
		a.candidate.files[i] = f
	}
	return vm.bound() && lockConfig(a.candidate.files[0]) && a.ready()
}

// Runs inside the offline guest's foreground Terminal. Only the owner
// interacts with sudo or Settings. Neither stdin nor output is bridged.
func ownerScript(name string, checks []string, jump bool) string {
	pane := "Privacy"
	instructions := `echo "Approve the requested permissions for $app in Privacy & Security."`
	if slices.Contains(checks, "accessibility") {
		pane += "_Accessibility"
		instructions += `
echo "In Accessibility, check the entry for $app."
echo "If missing, click +, select $app and click Open."
echo "Turn on access for the app itself. Leave tart-guest-agent unchanged."`
	}
	seal := ""
	if jump {
		seal = sealJump
	}
	return `#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
dir=$PWD
app='/Applications/` + name + `'
echo 'Review the offline guest. Enter disposable guest credentials only here.'
/bin/bash ./install.sh
/usr/bin/open 'x-apple.systempreferences:com.apple.preference.security?` + pane + `' || true
` + instructions + `
echo 'Do not launch the app. Close Settings and return to this Terminal window.'
while true; do
    read -r -p 'Type Done to remove preparation files, shut down and validate: ' answer
    [[ "$answer" = Done ]] && break
done
/usr/bin/sudo -v
/bin/mv "$app" "$dir/unpacked/"
cd /
/usr/bin/touch "$dir/done"
while [[ ! -e "$dir/confirmed" ]]; do /bin/sleep 1; done
` + seal + `/bin/rm -rf "$dir"
/bin/sync
/usr/bin/sudo -n /sbin/shutdown -h now
`
}

// Serialize Done with cancel_preparation. From here only the local owner
// can cancel the detached validation job and confirm its cleanup.
func (a *attendance) detach() bool {
	a.admission.Lock()
	defer a.admission.Unlock()
	v := a.viewer
	if a.installing != a.request.ID || a.disconnect == nil || v.ctx.Err() != nil || !v.done() {
		return false
	}
	a.disconnect = nil
	v.end()
	return true
}

func (a *attendance) present(ctx context.Context, w *workspace, pin *artifact, check func(string, func() bool) bool) bool {
	dir := filepath.Dir(filepath.Dir(w.app))
	a.removed = dir
	dest := "/Applications/" + pin.AppName
	jump := a.viewer != nil && a.viewer.jump != nil
	script := ownerScript(pin.AppName, a.request.Permissions, jump)
	stage := func(name string, data []byte) bool {
		path := dir + "/" + name
		_, code := w.execute(ctx, data, "exec", "-i", "probe", "/bin/dd", "of="+path)
		if code != 0 {
			return false
		}
		sum := sha256.Sum256(data)
		out, ok := w.guest(ctx, "/usr/bin/shasum", "-a", "256", path)
		return ok && out == hex.EncodeToString(sum[:])+"  "+path
	}
	if !check("stage_reviewed_inputs", func() bool {
		if !a.current(ctx) || !w.missing(ctx, dest) || !stage("install.sh", a.installer) || !stage("Approve.command", []byte(script)) {
			return false
		}
		if jump {
			bridge := a.bridge(a.cfg.Console.Jump)
			if bridge == nil || !stage("bridge", bridge) {
				return false
			}
			if _, ok := w.guest(ctx, "/bin/chmod", "700", dir+"/bridge"); !ok {
				return false
			}
		}
		if _, ok := w.guest(ctx, "/bin/mv", "-n", w.app, dest); !ok || !w.missing(ctx, w.app) {
			return false
		}
		if _, ok := w.guest(ctx, "/bin/chmod", "700", dir+"/Approve.command"); !ok {
			return false
		}
		_, ok := w.guest(ctx, "/usr/bin/open", dir+"/Approve.command")
		return ok
	}) {
		return false
	}
	if jump {
		if !check("jump_screen_sharing", func() bool {
			_, ok := w.guest(ctx, "/bin/launchctl", "submit", "-l", "org.atelier.jump", "--", dir+"/bridge")
			return ok && w.openJump(ctx, a.viewer.jump)
		}) {
			return false
		}
		defer a.viewer.jump.stop()
	}
	if a.viewer != nil {
		if !check("owner_authorization", a.viewer.reauthorize) {
			return false
		}
		a.viewer.last.Store(time.Now().UnixNano())
		a.viewer.ready.Store(true)
	}
	if !check("waiting_for_owner_in_guest", func() bool {
		if !poll(ctx, 8*time.Minute, func(ctx context.Context) bool {
			if !a.current(ctx) {
				w.cancel()
				return false
			}
			_, ok := w.guest(ctx, "/bin/test", "-f", dir+"/done")
			return ok
		}) || !w.missing(ctx, dest) || !a.current(ctx) {
			return false
		}
		if a.viewer != nil {
			verify := a.viewer.reauthorize
			if jump {
				verify = func() bool { return a.viewer.jump.verify(true) }
			}
			// The owner may have revoked access during the final lookup.
			if !verify() || !a.current(ctx) || !a.detach() {
				return false
			}
		}
		_, ok := w.guest(ctx, "/usr/bin/touch", dir+"/confirmed")
		return ok
	}) {
		return false
	}
	if !jump {
		return true
	}
	return check("disable_screen_sharing", func() bool {
		if !poll(ctx, 30*time.Second, func(ctx context.Context) bool {
			_, ok := w.guest(ctx, "/bin/test", "-f", dir+"/sealed")
			return ok && w.sharingOff(ctx)
		}) {
			return false
		}
		_, ok := w.guest(ctx, "/usr/bin/touch", dir+"/shutdown")
		return ok
	})
}
