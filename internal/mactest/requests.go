package mactest

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
)

// Requests never confer authority. Only the private owner policy selects
// inputs for installation or binds a name to a verified digest.
type prepareParams struct {
	Requirements
	HostID   string    `json:"host_id"`
	AppName  string    `json:"app_name"`
	TeamID   string    `json:"team_id"`
	BundleID string    `json:"bundle_id"`
	Artifact *artifact `json:"artifact,omitempty" doc:"Staged signed build. Omit until available. The owner must independently approve it."`
}
type requestRef struct {
	HostID string `json:"host_id"`
	ID     string `json:"request_id"`
}
type preparation struct {
	prepareParams
	ID       string `json:"request_id"`
	Clean    string `json:"clean_image"`
	Failure  string `json:"last_failure,omitempty"`
	Previous string `json:"previous_image,omitempty"`
}
type pending struct {
	preparation
	State string `json:"state"`
	Next  string `json:"next_step"`
}
type inventory struct {
	Recovery  string              `json:"recovery,omitempty"`
	HostID    string              `json:"host_id"`
	Images    map[string]approval `json:"images" doc:"Configured digests. Use preflight to check availability."`
	Local     []string            `json:"local_images" doc:"Installed local candidate digests including unselected versions."`
	Active    bool                `json:"busy"`
	Operation string              `json:"operation,omitempty"`
	Pending   []pending           `json:"pending"`
}
type records struct {
	Active   map[string]activation `json:"activations,omitempty"`
	HostID   string                `json:"host_id"`
	Requests []preparation         `json:"requests"`
	Stale    map[string]string     `json:"stale,omitempty"`
}

const recordFile = "mac-test-requests.json"

func (p prepareParams) valid() bool {
	a := p.Artifact
	return p.HostID != "" && p.Image != "clean" && p.validate() == nil && appName.MatchString(p.AppName) && teamID.MatchString(p.TeamID) && bundleID.MatchString(p.BundleID) && len(p.BundleID) <= 200 &&
		(a == nil || a.valid() && a.AppName == p.AppName && a.TeamID == p.TeamID && a.BundleID == p.BundleID)
}

func (p preparation) matches(q prepareParams) bool {
	return p.Image == q.Image && p.AppName == q.AppName && p.TeamID == q.TeamID && p.BundleID == q.BundleID && slices.Equal(p.Permissions, q.Permissions)
}

// Called under admission. Publish whole snapshots so interruption cannot
// truncate the previous request or resurrect a canceled one.
func (h *host) records() (records, *rpc.Error) {
	bad := rpc.NewError(rpc.CodeUnavailable, "inspect the owner's private mac-test-requests.json before retrying")
	f := openHomeFile(h.home, ".config", "atelier", recordFile)
	if f == nil {
		if absent(filepath.Join(h.home, ".config/atelier", recordFile)) {
			return records{HostID: h.id}, nil
		}
		return records{}, bad
	}
	defer f.Close()
	info, e := f.Stat()
	if e != nil || !regular(info) || info.Mode().Perm() != 0600 || info.Size() > 1<<20 {
		return records{}, bad
	}
	var db records
	b, e := io.ReadAll(io.LimitReader(f, 1<<20+1))
	if e != nil || json.Unmarshal(b, &db) != nil || db.HostID != h.id {
		return records{}, bad
	}
	for _, r := range db.Requests {
		if !r.valid() || r.HostID != h.id || !localName.MatchString(r.ID) || !registryImage(r.Clean) || r.Previous != "" && !validImage(r.Previous) {
			return records{}, bad
		}
	}
	for name, a := range db.Active {
		if !a.Rule.valid(name) || !localImage(a.Image) {
			return records{}, bad
		}
	}
	for image, check := range db.Stale {
		if !validImage(image) || !strings.HasPrefix(check, "app_") || !shortName.MatchString(strings.TrimPrefix(check, "app_")) {
			return records{}, bad
		}
	}
	return db, nil
}

func (h *host) saveRecords(db records) *rpc.Error {
	errWrite := rpc.NewError(rpc.CodeUnavailable, "could not confirm private request storage. Check mac_test.inventory before retrying")
	dir, err := os.Open(filepath.Join(h.home, ".config/atelier"))
	if err != nil {
		return errWrite
	}
	defer dir.Close()
	f, err := os.CreateTemp(dir.Name(), ".mac-test-requests-*")
	if err != nil {
		return errWrite
	}
	defer os.Remove(f.Name())
	defer f.Close()
	b, err := json.Marshal(db)
	if err != nil || len(b) > 1<<20 {
		return errWrite
	}
	if _, err = f.Write(b); err != nil || f.Sync() != nil || os.Rename(f.Name(), filepath.Join(dir.Name(), recordFile)) != nil || dir.Sync() != nil {
		return errWrite
	}
	return nil
}

func (h *host) describeRequest(r preparation, cfg policy) pending {
	p := pending{preparation: r}
	switch {
	case h.installing == r.ID:
		p.State, p.Next = "validating", "wait for the local validation job and inspect its cleanup result"
	case r.Clean != cfg.SessionImage:
		p.State, p.Next = "base_changed", "cancel and request against the new clean base"
	case r.Artifact == nil:
		p.State, p.Next = "needs_build", "stage a signed ZIP and repeat mac_test.prepare with artifact"
	case r.permitted(cfg):
		p.State, p.Next = "awaiting_owner", "call mac_test.console privately for the owner link"
		if r.Failure != "" {
			p.State, p.Next = "retry", "inspect prior cleanup and last_failure, then reopen the private link for a fresh attempt"
		}
	case r.Failure != "" && r.trusted(cfg.Candidate):
		p.State, p.Next = "retry", "inspect local job history and cleanup. Correct the reported failure and retry mac_test.attend on a fresh clone"
	case cfg.Candidate == nil || !r.trusted(cfg.Candidate):
		p.State, p.Next = "needs_owner", "owner must pin reviewed preparation inputs in mac-test.json before console access"
	default:
		p.State, p.Next = "awaiting_owner", "owner can run mac_test.attend locally. Inspect job.list after interruption before retrying"
	}
	return p
}

func (h *host) prepareRequest(ctx context.Context, q prepareParams) (pending, error) {
	h.admission.Lock()
	defer h.admission.Unlock()
	cfg, failure := h.sessionPolicy(ctx)
	if failure != nil {
		return pending{}, failure
	}
	if !q.valid() || q.HostID != h.id {
		return pending{}, rpc.NewError(rpc.CodeBadRequest, "pin this host_id, a named image, ordered checks and matching app identity and build")
	}
	db, failure := h.records()
	if failure != nil {
		return pending{}, failure
	}
	for i, r := range db.Requests {
		if r.Image != q.Image {
			continue
		}
		if !r.matches(q) || q.Artifact != nil && r.Artifact != nil && *r.Artifact != *q.Artifact {
			return pending{}, rpc.NewError(rpc.CodeRefused, "conflicting request. Inspect mac_test.inventory and cancel the prior request before replacing it")
		}
		if r.Artifact == nil && q.Artifact != nil {
			if q.Artifact.read(h.home) == nil {
				return pending{}, rpc.NewError(rpc.CodeRefused, "check staged ZIP and SHA-256")
			}
			r.Artifact = q.Artifact
			db.Requests[i] = r
			if e := h.saveRecords(db); e != nil {
				return pending{}, e
			}
		}
		return h.describeRequest(r, cfg), nil
	}
	if len(db.Requests) >= 32 {
		return pending{}, rpc.NewError(rpc.CodeUnavailable, "cancel unused requests before adding more")
	}
	if q.Artifact != nil && q.Artifact.read(h.home) == nil {
		return pending{}, rpc.NewError(rpc.CodeRefused, "check staged ZIP and SHA-256")
	}
	r := preparation{prepareParams: q, ID: rand.Text(), Clean: cfg.SessionImage, Previous: cfg.Approvals[q.Image].Image}
	db.Requests = append(db.Requests, r)
	if e := h.saveRecords(db); e != nil {
		return pending{}, e
	}
	return h.describeRequest(r, cfg), nil
}

func (h *host) registerRequests(s *server.Server) {
	rpc.Register(s.Registry(), rpc.Spec{Name: "mac_test.prepare", Examples: []rpc.Example{{Title: "Request before building", Params: prepareParams{Requirements: Requirements{"atelier", []string{"accessibility"}}, HostID: "HOST_ID", AppName: "Atelier.app", TeamID: "337D6CNU4E", BundleID: "com.elevenideas.Atelier"}}}, Summary: "Find or create one persistent approval request. Never boots a VM or changes owner policy.", Safety: rpc.Mutating, Capability: "mac_test", RequireRevision: true}, h.prepareRequest)
	rpc.Register(s.Registry(), rpc.Spec{Name: "mac_test.inventory", RequireRevision: true, Examples: []rpc.Example{{Title: "Inspect pending requests", Params: struct{}{}}}, Summary: "List configured images, local candidates, slot use and pending requests on this Mac.", Safety: rpc.ReadOnly, Capability: "mac_test"}, func(ctx context.Context, _ struct{}) (inventory, error) {
		h.admission.Lock()
		defer h.admission.Unlock()
		cfg, e := h.sessionPolicy(ctx)
		if e != nil {
			return inventory{}, e
		}
		db, e := h.records()
		if e != nil {
			return inventory{}, e
		}
		out := inventory{HostID: h.id, Images: map[string]approval{"clean": {Image: cfg.SessionImage}}, Active: h.active, Pending: []pending{}, Local: []string{}}
		if h.installing == "" {
			out.Recovery = h.preparationResidue()
		}
		for name, a := range cfg.Approvals {
			out.Images[name] = a
		}
		if h.active {
			for _, j := range s.Jobs().List("") {
				if !j.Done() && strings.HasPrefix(j.Kind, "mac_test.") {
					out.Operation = j.Kind
					break
				}
			}
		}
		for _, r := range db.Requests {
			out.Pending = append(out.Pending, h.describeRequest(r, cfg))
		}
		root := filepath.Dir(h.workspace)
		if ownedDir(root) && ownedDir(filepath.Join(root, "vms")) {
			entries, err := os.ReadDir(filepath.Join(root, "vms"))
			if err != nil {
				return inventory{}, rpc.NewError(rpc.CodeUnavailable, "cannot list local Tart VMs")
			}
			for _, entry := range entries {
				if hash, ok := strings.CutPrefix(entry.Name(), localVM); ok && entry.IsDir() && digest.MatchString(hash) && h.manifest(localPrefix+hash) != nil {
					out.Local = append(out.Local, localPrefix+hash)
				}
			}
		}
		return out, nil
	})
	rpc.Register(s.Registry(), rpc.Spec{Name: "mac_test.cancel_preparation", Examples: []rpc.Example{{Title: "Withdraw a request", Params: requestRef{"HOST_ID", "REQUEST_ID"}}}, Summary: "Cancel a pending request without removing an image or changing policy.", Safety: rpc.Mutating, Capability: "mac_test", RequireRevision: true}, func(ctx context.Context, p requestRef) (requestRef, error) {
		h.admission.Lock()
		defer h.admission.Unlock()
		if _, e := h.sessionPolicy(ctx); e != nil {
			return requestRef{}, e
		}
		db, e := h.records()
		if e != nil {
			return requestRef{}, e
		}
		for i, r := range db.Requests {
			if p.HostID == h.id && p.ID == r.ID {
				if h.installing == p.ID && h.disconnect == nil {
					return requestRef{}, rpc.NewError(rpc.CodeUnavailable, "owner must cancel the installation job and confirm cleanup first")
				}
				db.Requests = slices.Delete(db.Requests, i, i+1)
				if e := h.saveRecords(db); e != nil {
					return requestRef{}, e
				}
				if h.installing == p.ID {
					h.disconnect()
				}
				return p, nil
			}
		}
		return requestRef{}, rpc.NewError(rpc.CodeNotFound, "check this host and the pending request ID")
	})
}
