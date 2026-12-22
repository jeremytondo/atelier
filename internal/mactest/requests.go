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
type prepareCall struct {
	prepareParams
	Expected *string `json:"expected_request_id,omitempty" doc:"Required when attaching, restoring or retrying an existing request. Never retry without this ID if refused."`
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
	Denials   map[string]map[string]string `json:"denials,omitempty" doc:"Blocked checks by image digest and verified artifact SHA-256. A different signed build must pass all live checks."`
	Recovery  string                       `json:"recovery,omitempty"`
	HostID    string                       `json:"host_id"`
	Images    map[string]approval          `json:"images" doc:"Configured digests. Use preflight to check availability."`
	Local     []string                     `json:"local_images" doc:"Installed local candidate digests including unselected versions."`
	Active    bool                         `json:"busy"`
	Operation string                       `json:"operation,omitempty"`
	Pending   []pending                    `json:"pending"`
}
type records struct {
	Active   map[string]activation        `json:"activations,omitempty"`
	HostID   string                       `json:"host_id"`
	Requests []preparation                `json:"requests"`
	Denials  map[string]map[string]string `json:"denials,omitempty"`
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

// Writers hold admission. Publish whole snapshots so interruption cannot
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
	if len(db.Requests) > 32 {
		return records{}, bad
	}
	for i, r := range db.Requests {
		for _, prior := range db.Requests[:i] {
			if prior.Image == r.Image || prior.ID == r.ID {
				return records{}, bad
			}
		}
		if !r.valid() || r.HostID != h.id || !localName.MatchString(r.ID) || !registryImage(r.Clean) || r.Previous != "" && !validImage(r.Previous) {
			return records{}, bad
		}
	}
	seen := make(map[string]bool)
	for name, a := range db.Active {
		if !a.Rule.valid(name) || !localImage(a.Image) || seen[a.Image] {
			return records{}, bad
		}
		seen[a.Image] = true
	}
	for image, denied := range db.Denials {
		if !validImage(image) || len(denied) == 0 {
			return records{}, bad
		}
		for hash, check := range denied {
			if !digest.MatchString(hash) || !strings.HasPrefix(check, "app_") || !shortName.MatchString(strings.TrimPrefix(check, "app_")) {
				return records{}, bad
			}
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

func (db records) previousImage(cfg policy, name string) string {
	if image := cfg.Approvals[name].Image; image != "" {
		return image
	}
	// A changed project rule hides the old approval but retains its digest.
	if cfg.Console != nil {
		if _, configured := cfg.Console.Projects[name]; configured {
			return db.Active[name].Image
		}
	}
	return ""
}

func (r preparation) changedBinding(cfg policy, db records) (string, string) {
	if r.Clean != cfg.SessionImage {
		return "base_changed", "clean base changed. Confirm the new selection with the owner before canceling and replacing this request"
	}
	if r.Previous != db.previousImage(cfg, r.Image) {
		return "approval_changed", "previous approval changed. Confirm the intended selection with the owner before restoring it or replacing the request"
	}
	return "", ""
}

func (h *host) describeRequest(r preparation, cfg policy, db records) pending {
	p := pending{preparation: r}
	if h.installing == r.ID {
		if h.jump != nil && h.disconnect != nil {
			p.State, p.Next = "attending", "check mac_test.console privately for verified Jump readiness and expiry"
			return p
		}
		p.State, p.Next = "validating", "wait for the local validation job and inspect its cleanup result"
		return p
	}
	if p.State, p.Next = r.changedBinding(cfg, db); p.State != "" {
		return p
	}
	switch {
	case r.Artifact == nil:
		p.State, p.Next = "needs_build", "stage a signed ZIP and repeat mac_test.prepare with expected_request_id and artifact"
	case r.permitted(cfg):
		p.State, p.Next = "console_eligible", "verify the private ZIP, installer, access setup and listener with mac_test.console before notifying the owner"
		if r.Failure != "" {
			p.State, p.Next = "retry", "inspect prior cleanup and last_failure, then reopen the private link for a fresh attempt"
			if r.Failure == "interrupted" {
				p.Next = "preparation interrupted. Check local job history and inventory recovery before starting this request again"
			}
		}
	case r.Failure != "" && r.trusted(cfg.Candidate):
		p.State, p.Next = "retry", "inspect local job history and cleanup. Correct the reported failure and retry mac_test.attend on a fresh clone"
	case cfg.Console != nil && cfg.Console.Jump == nil && !r.trusted(cfg.Candidate):
		p.State, p.Next = "needs_owner", setupJump
	case !r.trusted(cfg.Candidate):
		p.State, p.Next = "needs_owner", "owner must pin reviewed preparation inputs in mac-test.json before approval"
	default:
		p.State, p.Next = "awaiting_owner", "owner can run mac_test.attend locally. Inspect job.list after interruption before retrying"
	}
	return p
}

func (h *host) prepareRequest(ctx context.Context, call prepareCall) (pending, error) {
	q := call.prepareParams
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
	refuse := func(reason string) (pending, error) {
		return pending{}, rpc.NewError(rpc.CodeRefused, reason+". Inspect mac_test.inventory. Do not retry unpinned")
	}
	if call.Expected != nil && *call.Expected == "" {
		return refuse("supply the original expected_request_id")
	}
	for i, r := range db.Requests {
		if r.Image != q.Image {
			continue
		}
		if call.Expected == nil && q.Artifact != nil {
			return refuse("existing request requires expected_request_id to attach or restore a ZIP")
		}
		if call.Expected != nil && *call.Expected != r.ID {
			return refuse("different request for this name. Check for cancellation or replacement")
		}
		if !r.matches(q) {
			return refuse("app identity or ordered checks differ. Verify the original metadata")
		}
		if _, reason := r.changedBinding(cfg, db); reason != "" {
			return refuse(reason)
		}
		if q.Artifact != nil && r.Artifact != nil && *r.Artifact != *q.Artifact {
			return refuse("artifact differs. Restore only the original signed ZIP and pins")
		}
		if q.Artifact != nil {
			r.Artifact = q.Artifact
			if e := h.pinZIP(r); e != nil {
				return pending{}, e
			}
			if db.Requests[i].Artifact != nil {
				return h.describeRequest(r, cfg, db), nil
			}
			db.Requests[i] = r
			if e := h.saveRecords(db); e != nil {
				return pending{}, e
			}
		}
		return h.describeRequest(r, cfg, db), nil
	}
	if call.Expected != nil {
		return refuse("request no longer pending for this name. Check activation or cancellation")
	}
	if len(db.Requests) >= 32 {
		return pending{}, rpc.NewError(rpc.CodeUnavailable, "cancel unused requests before adding more")
	}
	r := preparation{prepareParams: q, ID: rand.Text(), Clean: cfg.SessionImage, Previous: db.previousImage(cfg, q.Image)}
	if e := h.pinZIP(r); e != nil {
		return pending{}, e
	}
	db.Requests = append(db.Requests, r)
	if e := h.saveRecords(db); e != nil {
		return pending{}, e
	}
	return h.describeRequest(r, cfg, db), nil
}

func (h *host) registerRequests(s *server.Server) {
	example := prepareParams{Requirements: Requirements{"atelier", []string{"accessibility"}}, HostID: "HOST_ID", AppName: "Atelier.app", TeamID: "337D6CNU4E", BundleID: "com.elevenideas.Atelier"}
	attach := prepareCall{prepareParams: example, Expected: new("REQUEST_ID")}
	attach.Artifact = &artifact{Basename: "Atelier.zip", SHA256: strings.Repeat("0", 64), AppName: example.AppName, TeamID: example.TeamID, BundleID: example.BundleID, Version: "1.0", Build: "1"}
	rpc.Register(s.Registry(), rpc.Spec{Name: "mac_test.prepare", Examples: []rpc.Example{
		{Title: "Request before building", Params: example},
		{Title: "Attach or restore the same signed ZIP", Params: attach},
	}, Summary: "Find or create one persistent approval request. Never boots a VM or changes owner policy.", Safety: rpc.Mutating, Capability: "mac_test", RequireRevision: true}, h.prepareRequest)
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
		out := inventory{HostID: h.id, Denials: db.Denials, Images: map[string]approval{"clean": {Image: cfg.SessionImage}}, Active: h.active, Pending: []pending{}, Local: []string{}}
		out.Recovery = h.cleanupAdvice(db)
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
			out.Pending = append(out.Pending, h.describeRequest(r, cfg, db))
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
				if !h.discardZIP(r) {
					return requestRef{}, rpc.NewError(rpc.CodeUnavailable, "request canceled. Inspect unexpected ZIP residue in ~/.tart/atelier-requests")
				}
				return p, nil
			}
		}
		return requestRef{}, rpc.NewError(rpc.CodeNotFound, "check this host and the pending request ID")
	})
}
