package mactest

import (
	"reflect"
	"regexp"
	"slices"

	"github.com/jeremytondo/atelier/internal/rpc"
)

type networkMode string

const (
	standard networkMode = "standard"
	offline  networkMode = "offline"
)

func (networkMode) JSONSchema() *rpc.Schema {
	return &rpc.Schema{Type: "string", Enum: []string{string(standard), string(offline)}}
}

type permissionMode string

const (
	clean       permissionMode = "clean"
	preapproved permissionMode = "preapproved"
)

func (permissionMode) JSONSchema() *rpc.Schema {
	return &rpc.Schema{Type: "string", Enum: []string{string(clean), string(preapproved)}}
}

type modeParams struct {
	Approval    *string        `json:"approval,omitempty" doc:"Exact short name in mac_test.ready choices. Required with preapproved. Omit for clean."`
	Permissions permissionMode `json:"permissions,omitempty" doc:"Select clean (default, no app grants) or preapproved (run the checks configured for this signed app). Never falls back."`
}

func (p modeParams) mode() permissionMode {
	if p.Permissions == "" {
		return clean
	}
	return p.Permissions
}

var shortName = regexp.MustCompile(`^[a-z][a-z0-9-]{0,31}$`)

func validApprovalName(name string) bool {
	switch name {
	case "clean", "preapproved", "default", "standard", "offline":
		return false
	}
	return shortName.MatchString(name)
}

func (p modeParams) name() string {
	if p.Approval == nil {
		return ""
	}
	return *p.Approval
}

func (p modeParams) validate() *rpc.Error {
	if p.mode() == clean && p.Approval == nil || p.mode() == preapproved && validApprovalName(p.name()) {
		return nil
	}
	return rpc.NewError(rpc.CodeBadRequest, "supply permissions preapproved with one exact approval name from mac_test.ready, or omit approval for clean").WithField("approval")
}

// The owner pins the signing identity, not a particular build. Session ZIP
// and bundle checks still apply independently to every requested version.
type approval struct {
	Image    string   `json:"image"`
	TeamID   string   `json:"team_id,omitempty"`
	BundleID string   `json:"bundle_id,omitempty"`
	Checks   []string `json:"checks,omitempty" doc:"Required app permission probes, in order. Only clean has no checks."`
}

func (a approval) valid() bool {
	if !validImage(a.Image) || !teamID.MatchString(a.TeamID) || len(a.BundleID) > 200 || !bundleID.MatchString(a.BundleID) {
		return false
	}
	return validChecks(a.Checks)
}

func validChecks(checks []string) bool {
	if len(checks) == 0 || len(checks) > 8 {
		return false
	}
	for i, name := range checks {
		if !shortName.MatchString(name) || slices.Contains(checks[:i], name) {
			return false
		}
	}
	return true
}

// Admission and pull must compare the entire policy across preflight,
// including names that may have been rebound while the slot was idle.
func (p policy) equal(other policy) bool { return reflect.DeepEqual(p, other) }

func (p policy) validApprovals() bool {
	seen := map[string]bool{p.SessionImage: true}
	for name, a := range p.Approvals {
		if p.SessionImage == "" || !validApprovalName(name) || !a.valid() || seen[a.Image] {
			return false
		}
		seen[a.Image] = true
	}
	return true
}
