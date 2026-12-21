package mactest

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
)

const residue = "atelier-pull-residue"

func destination(image string) string {
	if localImage(image) {
		return localVM + strings.TrimPrefix(image, localPrefix)
	}
	return "atelier-27-" + strings.TrimPrefix(image, imagePrefix)
}

func (h *host) pullPreflight(ctx context.Context) (policy, *rpc.Error) {
	p, err := h.prepare(ctx)
	if err != nil {
		return policy{}, err
	}
	if p.Image == "" {
		return policy{}, rpc.NewError(rpc.CodeRefused, "set image to the approved private GHCR digest in this host's mac-test.json")
	}
	for _, a := range p.Approvals {
		if a.Image == p.Image {
			return policy{}, rpc.NewError(rpc.CodeRefused, "digest already selected for a named approval. Pull and validate before adding the approval")
		}
	}
	root := filepath.Dir(h.stage)
	vms := filepath.Join(root, "vms")
	stageParent, vmParent := ownedDirStat(root), ownedDirStat(vms)
	switch {
	case stageParent == nil || vmParent == nil || stageParent.Dev != vmParent.Dev:
		return policy{}, rpc.NewError(rpc.CodeRefused, "prepare real owner-controlled ~/.tart and ~/.tart/vms directories on the same APFS volume")
	case !absent(filepath.Join(root, residue)):
		return policy{}, rpc.NewError(rpc.CodeUnavailable, "inspect ~/.tart/atelier-pull-residue locally before another pull. An existing base can still be validated offline")
	case strings.EqualFold(p.Base, destination(p.Image)) || !absent(filepath.Join(vms, destination(p.Image))):
		return policy{}, rpc.NewError(rpc.CodeRefused, "digest destination already selected or occupied. Inspect locally without overwriting it")
	case h.capacity == nil || !h.capacity(root):
		return policy{}, rpc.NewError(rpc.CodeUnavailable, "pull requires 60 GiB free on the Tart volume, 16 GiB RAM and four logical CPUs")
	case h.ghBinary() == "":
		return policy{}, rpc.NewError(rpc.CodeUnavailable, "check the owner's mise gh installation under ~/.local/share/mise/installs/gh/latest")
	}
	return p, nil
}

// Only the pull subprocess receives credentials. The existing validation
// lifecycle owns the guest and has completed teardown before installation.
func (h *host) pull(ctx context.Context, j *job.Job, p policy, pin *artifact) (r result, err error) {
	ctx, cancel := context.WithTimeout(ctx, 90*time.Minute)
	defer cancel()
	r = result{Image: p.Image, Passed: []string{}, DeveloperIDAssessment: "not_tested", Clean: true}
	check := r.check(j, ctx)
	var data []byte
	if !check("artifact_sha256", func() bool { data = pin.read(h.home); return data != nil }) {
		return r, rpc.NewError(rpc.CodeRefused, "check the pinned ZIP in ~/atelier-mac-test/apps")
	}
	parent, e := os.OpenRoot(filepath.Dir(h.stage))
	if e != nil {
		r.Failed = "destination"
		return r, rpc.NewError(rpc.CodeUnavailable, "check the private Tart directory")
	}
	defer parent.Close()
	dest, e := parent.OpenRoot("vms")
	if e != nil {
		r.Failed = "destination"
		return r, rpc.NewError(rpc.CodeUnavailable, "check the private VM directory")
	}
	defer dest.Close()
	if !sameDir(parent) || !sameDir(dest) || !absent(filepath.Join(filepath.Dir(h.stage), residue)) || os.Mkdir(h.stage, 0700) != nil {
		return r.reservationFailure(h.stage)
	}
	dir, e := os.OpenRoot(h.stage)
	if e != nil {
		return r.reservationFailure(h.stage)
	}
	s := staging{host: h, dir: dir}
	defer func() {
		uncertain := s.installed && r.InstalledBase == ""
		if !s.cleanup() || uncertain {
			r.Clean = false
			r.CleanupError = "Inspect ~/.tart/atelier-pull and ~/.tart/atelier-validation for unfinished or replaced files. Confirm the job's processes stopped before removing only proven job files"
			if uncertain {
				r.CleanupError = "Installation uncertain after rename. Preserve and inspect ~/.tart/vms/" + destination(p.Image) + " and ~/.tart/atelier-pull before selecting a base or retrying"
			} else if s.retained {
				r.CleanupError = "Pull stopped. Inspect ~/.tart/atelier-pull-residue privately and remove only proven download files before another pull. An existing base can still be validated offline"
			}
			if err == nil {
				err = rpc.NewError(rpc.CodeUnavailable, r.CleanupError)
			}
		}
	}()
	if !check("prepare_pull", s.init) {
		return r, rpc.NewError(rpc.CodeUnavailable, "check private pull workspace ownership and capacity")
	}
	var sandbox []string
	if !check("pull_confinement", func() bool {
		if h.sandbox == nil {
			return false
		}
		sandbox = h.sandbox(ctx, h.stage)
		return len(sandbox) > 0 && s.bound()
	}) {
		return r, rpc.NewError(rpc.CodeUnavailable, "check macOS sandbox-exec and the service user's private staging, writable TemporaryItems and cache directories")
	}
	if !check("ghcr_challenge", func() bool { return h.challenge(ctx, p.Image) }) {
		return r, rpc.NewError(rpc.CodeUnavailable, "expected a private GHCR pull challenge for the approved repository. Check connectivity and package visibility")
	}
	if !check("pull_digest", func() bool { return s.download(ctx, p, sandbox) }) {
		return r, rpc.NewError(rpc.CodeUnavailable, "check the saved github.com login, unlocked keychain, read:packages grant, package permissions, approved digest and sandbox support")
	}
	if !check("verify_image", func() bool { return s.materialize(ctx, p.Image) && s.clearCache() && s.ready() }) {
		return r, rpc.NewError(rpc.CodeUnavailable, "could not verify the pinned standalone Tart image. Check APFS, the manifest and the private staging area")
	}
	if !check("verify_candidate", func() bool {
		current, ok := h.policy()
		verifyCtx, stop := context.WithTimeout(ctx, 6*time.Second)
		defer stop()
		return ok && current.equal(p) && sameDir(dest) && h.verify(verifyCtx, h.tart) && verifyCtx.Err() == nil && s.ready()
	}) {
		return r, rpc.NewError(rpc.CodeUnavailable, "policy, tool or staging changed before validation")
	}
	r, err = h.validateClone(ctx, j, s.candidate, pin, data, r, nil)
	if err != nil {
		return r, err
	}
	if !check("install_base", func() bool {
		current, ok := h.policy()
		return r.Clean && r.DeveloperIDAssessment == "accepted" && r.VerifiedArtifact != nil && ok && current.equal(p) && s.ready() && ctx.Err() == nil && sameDir(parent) && sameDir(dest) && absent(filepath.Join(dest.Name(), destination(p.Image))) &&
			j.TrySetUncancelable() && s.publishManifest(parent, p) && s.install(dest, destination(p.Image))
	}) {
		return r, rpc.NewError(rpc.CodeUnavailable, "could not install the validated base. Check the policy, destination and job status before retrying")
	}
	r.InstalledBase = destination(p.Image)
	return r, nil
}
