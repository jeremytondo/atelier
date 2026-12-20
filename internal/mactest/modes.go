package mactest

import "github.com/jeremytondo/atelier/internal/rpc"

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
	Permissions permissionMode `json:"permissions,omitempty" doc:"Select clean (default, no app grants) or preapproved (owner-approved app Accessibility). Never falls back."`
}

func (p modeParams) mode() permissionMode {
	if p.Permissions == "" {
		return clean
	}
	return p.Permissions
}

// The owner pins the signing identity, not a particular build. Session ZIP
// and bundle checks still apply independently to every requested version.
type approval struct {
	Image    string `json:"image"`
	TeamID   string `json:"team_id"`
	BundleID string `json:"bundle_id"`
}

func (a approval) valid() bool {
	return validImage(a.Image) && teamID.MatchString(a.TeamID) && len(a.BundleID) <= 200 && bundleID.MatchString(a.BundleID)
}
