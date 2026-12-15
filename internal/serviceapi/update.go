package serviceapi

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"time"

	"github.com/jeremytondo/atelier/internal/integrations/mise"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/macapp"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/service"
)

const UpdateMethod = "service.update"

type UpdateParams struct {
	HostID string `json:"host_id" doc:"Expected stable host ID from server.status. A different machine must not accept this update."`
}

// On Mac the job records installation. The app waits for the job to end
// before switching builds, so callers observe activation after job.wait.
type UpdateResult struct {
	Previous    string        `json:"previous" doc:"Core running before the update."`
	Installed   string        `json:"installed" doc:"Core selected by the managed installation."`
	Running     string        `json:"running" doc:"Core running when this job finished."`
	PreviousApp *macapp.Build `json:"previous_app,omitempty"`
	App         *macapp.Build `json:"app,omitempty" doc:"Installed Mac build. Verify activation separately with host.mac_version and server.status."`
}

func (r UpdateResult) HistoryResult() any { return r }

func (s *svc) registerUpdate(reg *rpc.Registry) {
	job.RegisterStart[UpdateResult](reg, rpc.Spec{
		Name:        UpdateMethod,
		Summary:     "Update Atelier on its configured release channel.",
		Description: "Wait for active changes, then upgrade only the mise-managed Atelier app on Mac or global Atelier Core on Linux.",
		Notes: []string{
			"Waits up to 15 minutes for other changes. Once installation begins the job cannot be canceled. New changes must wait for it to finish.",
			"On Linux the replacement service verifies its identity and Core version. On Mac success records installation. The signed app handoff waits for the job to end. Compare host.mac_version and server.status with the installed builds afterwards.",
		},
		Examples: []rpc.Example{{Title: "Update this host", Params: UpdateParams{HostID: "4362a220-5d8e-4b6a-9f0e-0c1d2e3f4a5b"}, Result: job.ExampleStart(UpdateMethod)}},
		Safety:   rpc.Mutating, Capability: s.manager,
	}, s.update)
}

func (s *svc) update(_ context.Context, p UpdateParams) (job.Snapshot, error) {
	if p.HostID == "" || p.HostID != s.hostID {
		return job.Snapshot{}, rpc.NewError(rpc.CodeRefused, "the selected server identity changed. Check server.status")
	}
	m, err := s.lookup(Atelier)
	if err != nil {
		return job.Snapshot{}, err
	}
	return s.jobs.StartExclusive(UpdateMethod, exclusiveKey(Atelier), nil, func(ctx context.Context, o *job.Job) (any, error) {
		wait, stop := context.WithTimeout(ctx, 15*time.Minute)
		defer stop()
		if err := o.WaitForIdle(wait); err != nil {
			return nil, rpc.NewError(rpc.CodeTimeout, "other jobs are still running. No update started")
		}
		ctx, cancel := context.WithTimeout(ctx, 10*time.Minute)
		defer cancel()
		// WaitForIdle already excluded all other changes, including restarts.
		if err := s.canRestart(ctx, m, true); err != nil {
			return nil, err
		}
		path, err := s.probes.Mise()
		if err != nil {
			return nil, rpc.NewError(rpc.CodeNotSupported, "updating Atelier requires a mise-managed installation")
		}
		r := UpdateResult{Previous: s.probes.Build()}
		r.Running = r.Previous
		if s.platform == service.MacOS {
			return s.updateMac(ctx, o, path, r)
		}
		return s.updateCore(ctx, o, m, path, r)
	})
}

// Run only fixed commands from the user's home. Never persist package
// manager output, which may contain unrelated packages or credentials.
func (s *svc) updateMise(ctx context.Context, path string, args ...string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, path, args...)
	cmd.Dir = s.home
	cmd.Env = append(os.Environ(), "MISE_USE_VERSIONS_HOST=0")
	cmd.WaitDelay = time.Second
	out, err := cmd.Output()
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	if err != nil {
		return nil, rpc.Errorf(rpc.CodeUnavailable, "mise failed during the Atelier update (%v). Check the installed version before retrying", err)
	}
	return out, nil
}

func (s *svc) globalCore(ctx context.Context, path string) (mise.Version, error) {
	data, err := s.updateMise(ctx, path, mise.GlobalArgs(s.home)...)
	if err != nil {
		return mise.Version{}, err
	}
	rows, err := mise.ParseGlobal(data, []string{miseTools[Atelier]})
	if err != nil || len(rows) != 1 || rows[0].Current == "" || !release.MatchString(CoreVersion(rows[0].Current)) || CoreVersion(rows[0].Current) != CoreVersion(s.atelierInstalled()) {
		return mise.Version{}, rpc.NewError(rpc.CodeNotSupported, "expected one global mise installation matching atelier.service. Check setup and the unit's global link")
	}
	return rows[0], nil
}

func (s *svc) updateCore(ctx context.Context, o *job.Job, m managed, path string, r UpdateResult) (any, error) {
	if s.unitBinary(s.atelierUnit) != filepath.Join(s.home, ".local/share/mise/installs/github-jeremytondo-atelier/global/atelier") {
		return nil, rpc.NewError(rpc.CodeNotSupported, "atelier.service must use mise's global/atelier link. Run setup locally to migrate older units")
	}
	before, err := s.globalCore(ctx, path)
	if err != nil {
		return nil, err
	}
	// Bind the restart to the version allowed by this host's global request.
	// An unchanged installation may need to activate a previous upgrade.
	tools := []string{before.Name}
	data, err := s.updateMise(ctx, path, mise.GlobalOutdatedArgs(s.home, false, tools)...)
	if err != nil {
		return nil, err
	}
	updates, err := mise.ParseOutdated(data)
	if err != nil || !bytes.HasPrefix(bytes.TrimSpace(data), []byte("{")) || len(updates) > 1 {
		return nil, rpc.NewError(rpc.CodeUnavailable, "could not determine the allowed Core update")
	}
	r.Installed = before.Current
	if len(updates) == 1 {
		update := updates[0]
		if update.Name != before.Name || update.Requested != before.Requested || update.Current != before.Current || !release.MatchString(CoreVersion(update.Latest)) {
			return nil, rpc.NewError(rpc.CodeUnavailable, "global Core request or installation changed. Check tools status")
		}
		if !o.TrySetUncancelable() {
			return nil, context.Canceled
		}
		o.Logf("Upgrading Atelier Core from %s to %s.", before.Current, update.Latest)
		_, installErr := s.updateMise(ctx, path, mise.UpgradeArgs(s.home, false, tools)...)
		after, err := s.globalCore(ctx, path)
		if err != nil {
			return nil, rpc.NewError(rpc.CodeUnavailable, "could not verify the global Core installation after upgrade")
		}
		r.Installed = after.Current
		if installErr != nil {
			return r, installErr
		}
		if after.Requested != before.Requested || CoreVersion(after.Current) != CoreVersion(update.Latest) {
			return r, rpc.NewError(rpc.CodeUnavailable, "installed Core does not match the allowed upgrade. Restart withheld")
		}
	}
	if CoreVersion(r.Running) == CoreVersion(r.Installed) {
		return r, nil
	}
	if err := o.Checkpoint(r); err != nil {
		return r, err
	}
	return s.restartSelf(ctx, o, m, job.Verification{PreviousVersion: r.Previous, ExpectedVersion: r.Installed})
}

func (s *svc) verifyUpdate(ctx context.Context, v *job.Verification) (job.State, job.HistoricalResult, string) {
	state, _, why := s.verifyRestart(ctx, v)
	if state != job.Succeeded {
		return state, nil, why
	}
	r := UpdateResult{Previous: v.PreviousVersion, Installed: s.atelierInstalled(), Running: s.probes.Build()}
	if v.ExpectedVersion == "" || r.Installed == "" || r.Running == "" {
		return job.Unknown, r, "could not verify the updated Core version"
	}
	if CoreVersion(r.Installed) != CoreVersion(v.ExpectedVersion) || CoreVersion(r.Running) != CoreVersion(v.ExpectedVersion) {
		return job.Failed, r, "the replacement service does not match the requested Core installation"
	}
	return job.Succeeded, r, ""
}

const macCask = "jeremytondo/tap/atelier"

func (s *svc) macInstallation(ctx context.Context, path string) (string, *macapp.Build, error) {
	unsupported := rpc.NewError(rpc.CodeNotSupported, "expected one installed Atelier stable or dev cask managed by mise. Check mise bootstrap packages status")
	if s.macReport == nil {
		return "", nil, unsupported
	}
	data, err := s.updateMise(ctx, path, "--cd", s.home, "bootstrap", "packages", "status", "--json")
	if err != nil {
		return "", nil, err
	}
	var status struct {
		Casks struct {
			Available bool
			Packages  []struct {
				Package string
				State   string
				Desired string `json:"desired_state"`
				Manager string `json:"managed_by"`
				Version string `json:"installed_version"`
				Request string `json:"requested_version"`
			}
		} `json:"brew-cask"`
	}
	if json.Unmarshal(data, &status) != nil || !status.Casks.Available {
		return "", nil, unsupported
	}
	var name, version string
	for _, pkg := range status.Casks.Packages {
		if pkg.Package != macCask && pkg.Package != macCask+"@dev" {
			continue
		}
		if name != "" || pkg.Manager != "mise" || pkg.Desired != "present" || pkg.State != "installed" || pkg.Request != "latest" {
			return "", nil, unsupported
		}
		name, version = pkg.Package, pkg.Version
	}
	if name == "" {
		return "", nil, unsupported
	}
	report, err := s.macReport(ctx)
	if err != nil {
		return "", nil, err
	}
	b := report.Versions.Installed
	if b == nil || b.Build == "" || b.Version == "" || version != b.Version+","+b.Build || !packagedCore.MatchString(b.Core) || b.Core != s.atelierInstalled() {
		return "", nil, rpc.NewError(rpc.CodeUnavailable, "the signed Atelier bundle, bundled Core and mise cask could not be matched")
	}
	return name, b, nil
}

func (s *svc) updateMac(ctx context.Context, o *job.Job, path string, r UpdateResult) (any, error) {
	name, before, err := s.macInstallation(ctx, path)
	if err != nil {
		return nil, err
	}
	if !o.TrySetUncancelable() {
		return nil, context.Canceled
	}
	o.Logf("Upgrading %s from %s.", name, before)
	_, installErr := s.updateMise(ctx, path, "--cd", s.home, "bootstrap", "packages", "upgrade", "--yes", "brew-cask:"+name)
	selected, after, err := s.macInstallation(ctx, path)
	if err != nil {
		return nil, err
	}
	if selected != name {
		return nil, rpc.NewError(rpc.CodeUnavailable, "the configured Atelier channel changed during installation")
	}
	r.PreviousApp, r.App, r.Installed = before, after, after.Core
	s.refreshVersions()
	return r, installErr
}
