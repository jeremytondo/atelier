package mactest

import (
	"context"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"

	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/pelletier/go-toml/v2"
	"golang.org/x/sys/unix"
)

type Requirements struct {
	Image       string   `json:"image" doc:"clean or a named image. Never a digest."`
	Permissions []string `json:"permissions,omitempty" doc:"Exact ordered app checks for a named image. Omit for clean."`
}

func invalid(field, action string) *rpc.Error {
	return rpc.Errorf(rpc.CodeBadRequest, "atelier.toml mac_test.%s: %s", field, action).WithField("mac_test." + field)
}

func (q Requirements) validate() *rpc.Error {
	if q.Image == "clean" {
		if len(q.Permissions) > 0 {
			return invalid("permissions", "omit for clean or choose a named image")
		}
		return nil
	}
	if !validApprovalName(q.Image) {
		return invalid("image", "use clean or a short lowercase name starting with a letter (up to 32 letters, digits or hyphens). Avoid reserved mode names")
	}
	if !validChecks(q.Permissions) {
		return invalid("permissions", "list 1–8 distinct short lowercase check names for this image")
	}
	return nil
}

// Resolve reads only the specified checkout. Never follow a repository link
// to a file outside it or include untrusted TOML contents in diagnostics.
func Resolve(root string) (*Requirements, error) {
	path := filepath.Join(root, "atelier.toml")
	st, err := os.Lstat(path)
	if os.IsNotExist(err) {
		if d, e := os.Stat(root); e != nil || !d.IsDir() {
			return nil, rpc.NewError(rpc.CodeBadRequest, "specify the repository root")
		}
		return nil, nil
	}
	const limit = 1 << 20
	if err != nil || !st.Mode().IsRegular() || st.Size() > limit {
		return nil, rpc.NewError(rpc.CodeBadRequest, "use a readable regular atelier.toml up to 1 MiB")
	}
	f, err := os.OpenFile(path, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil || len(data) > limit {
		return nil, rpc.NewError(rpc.CodeBadRequest, "check atelier.toml size and readability")
	}
	var doc map[string]any
	if err := toml.Unmarshal(data, &doc); err != nil {
		var syntax *toml.DecodeError
		if errors.As(err, &syntax) {
			line, col := syntax.Position()
			return nil, rpc.Errorf(rpc.CodeBadRequest, "fix atelier.toml syntax at line %d, column %d", line, col)
		}
		return nil, rpc.NewError(rpc.CodeBadRequest, "fix atelier.toml syntax")
	}
	raw, ok := doc["mac_test"]
	if !ok {
		return nil, nil
	}
	table, ok := raw.(map[string]any)
	if !ok {
		return nil, rpc.NewError(rpc.CodeBadRequest, "use a [mac_test] table in atelier.toml")
	}
	var q Requirements
	for k, v := range table {
		switch k {
		case "image":
			q.Image, _ = v.(string)
		case "permissions":
			list, ok := v.([]any)
			if !ok {
				return nil, invalid(k, "use an array of check names")
			}
			for _, item := range list {
				name, _ := item.(string)
				q.Permissions = append(q.Permissions, name)
			}
		default:
			if !localName.MatchString(k) || len(k) > 40 {
				k = "unknown"
			}
			return nil, invalid(k, "remove this field. Only image and permissions are supported")
		}
	}
	if e := q.validate(); e != nil {
		return nil, e
	}
	return &q, nil
}

type projectTarget struct {
	ArtifactSHA256 string `json:"artifact_sha256,omitempty" doc:"Supply the trusted ZIP digest when available to check for a prior denial on this build."`
	Requirements
	Host     string `json:"host,omitempty" doc:"Optional exact fleet name or @self."`
	TeamID   string `json:"team_id,omitempty" doc:"Optional trusted app metadata. Supply both identifiers or neither."`
	BundleID string `json:"bundle_id,omitempty"`
}

func (q projectTarget) validate() *rpc.Error {
	if e := q.Requirements.validate(); e != nil {
		return e
	}
	if q.ArtifactSHA256 != "" && !digest.MatchString(q.ArtifactSHA256) {
		return rpc.NewError(rpc.CodeBadRequest, "use lowercase hexadecimal SHA-256 for artifact_sha256")
	}
	if (q.TeamID != "" || q.BundleID != "") && (!teamID.MatchString(q.TeamID) || len(q.BundleID) > 200 || !bundleID.MatchString(q.BundleID)) {
		return rpc.NewError(rpc.CodeBadRequest, "supply both trusted team_id and bundle_id, or omit both")
	}
	return nil
}

func (h *host) registerProject(s *server.Server) {
	rpc.Register(s.Registry(), rpc.Spec{Name: "mac_test.preflight", RequireRevision: true, Summary: "Check a resolved project request against live host policy without reserving a slot.", Safety: rpc.ReadOnly, LocalOnly: true,
		Description: "Inspect checked for state, reason and next_step. Only selected is eligible. Pin its session fields on start. Member hashes, signed artifact and live grants still require a fresh clone.",
		Examples:    []rpc.Example{{Title: "Check a named image", Params: projectTarget{Requirements: Requirements{"atelier", []string{"accessibility"}}}}}},
		func(ctx context.Context, q projectTarget) (selection, error) {
			if e := q.validate(); e != nil {
				return selection{}, e
			}
			mode := modeParams{Permissions: clean}
			if q.Image != "clean" {
				mode = modeParams{Permissions: preapproved, Approval: &q.Image}
			}
			return h.selectHost(ctx, s.Registry(), q.Host, mode, &q), nil
		})
}

const denialRecovery = "check for an app regression and test a different signed build with fresh live checks. Ask the owner to renew only on confirmed consent loss"

func (q projectTarget) assess(r *readiness) {
	block := func(state, reason, next string) { r.State = state; r.Reason = reason; r.Next = next; r.Slots = 0 }
	refresh := func(reason string) { block("refresh", reason, "request a fresh approval from the Mac owner") }
	switch {
	case r.Busy:
		block("busy", slotBusy, "retry when the slot is free")
	case r.State == "offline":
		block("offline", r.Reason, "refresh host.list and retry")
	case r.State == "refresh":
		refresh(r.Reason)
	case r.Image == "" && q.Image != "clean" && r.Choices["clean"].Image != "":
		block("prepare", "no approval for this name", "prepare a signed artifact and request owner approval")
	case r.Slots != 1 || r.Reason != "":
		block("incompatible", r.Reason, "check host access, installation and API revision 13")
	case q.Image != "clean" && !slices.Equal(q.Permissions, r.Choices[q.Image].Checks):
		refresh("approved permission checks differ")
	case q.Image != "clean" && q.TeamID != "" && (q.TeamID != r.TeamID || q.BundleID != r.BundleID):
		refresh("approved signing identity differs")
	case r.Denials[q.ArtifactSHA256] != "":
		block("refresh", "prior denial for this ZIP at "+r.Denials[q.ArtifactSHA256], denialRecovery)
	default:
		r.State = "ready"
		r.Next = "verify the signed artifact and live checks on mac_test.start"
		if q.Image != "clean" && q.TeamID == "" {
			r.Next = "compare trusted app metadata with team_id and bundle_id, then " + r.Next
		} else if q.Image != "clean" {
			r.IdentityMatched = true
		}
		if len(r.Denials) > 0 {
			r.Next = "prior denial on this image. Check denials by artifact_sha256 before starting, then " + r.Next
		}
	}
}
