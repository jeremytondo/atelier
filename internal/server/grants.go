package server

import (
	"context"
	"encoding/json"
	"io"
	"os"
	"strings"
	"syscall"

	"github.com/jeremytondo/atelier/internal/integrations/tailscale"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// FleetPolicy pins one development VM. The VM authorizes a personal
// manager separately from any notification grant on the receiving Mac.
type FleetPolicy struct {
	VMTag        string `json:"vm_tag"`
	VMNode       string `json:"vm_node_id"`
	Manage       bool   `json:"manage,omitempty"`
	Notify       bool   `json:"allow_notify,omitempty"`
	ManagerNode  string `json:"manager_node_id,omitempty"`
	ManagerUser  int64  `json:"manager_user_id,omitempty"`
	ManagerLogin string `json:"manager_login,omitempty"`
}

var policySchema = rpc.SchemaFor[FleetPolicy]()

// Policy is reread on demand. Missing, malformed and ambiguous policy
// all mean no additional trust. Personal peer checks remain independent.
func (s *Server) Policy() FleetPolicy {
	var p FleetPolicy
	if s.policyPath == "" {
		return p
	}
	const limit = 16 << 10
	file, err := os.OpenFile(s.policyPath, os.O_RDONLY|syscall.O_NOFOLLOW|syscall.O_NONBLOCK, 0)
	if err != nil {
		return p
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil || !info.Mode().IsRegular() || info.Mode().Perm()&0022 != 0 || info.Size() > limit {
		return p
	}
	if stat, ok := info.Sys().(*syscall.Stat_t); !ok || int(stat.Uid) != s.uid {
		return p
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil || len(data) > limit || policySchema.ValidateParams(data) != nil || json.Unmarshal(data, &p) != nil ||
		!strings.HasPrefix(p.VMTag, "tag:") || len(p.VMTag) <= 4 || p.VMNode == "" || p.VMNode == p.ManagerNode {
		return FleetPolicy{}
	}
	return p
}

func (p FleetPolicy) IsVM(id string, tags []string) bool {
	return id != "" && id == p.VMNode && len(tags) == 1 && tags[0] == p.VMTag
}

func (p FleetPolicy) grants(self *tailscale.Node, who tailscale.WhoIs) Admission {
	n := who.Node
	switch {
	case p.IsVM(self.ID, self.Tags) && len(n.Tags) == 0 && n.StableID == p.ManagerNode && n.User > 0 && n.User == p.ManagerUser && who.UserProfile.LoginName == p.ManagerLogin && p.ManagerLogin != "" && p.ManagerLogin != "tagged-devices":
		return TailscaleManager
	case len(self.Tags) == 0 && p.Notify && p.IsVM(n.StableID, n.Tags):
		return TailscaleNotify
	}
	return ""
}

// Expose only protocol negotiation, filtered help and a live admitted
// notification provider. Every dispatch goes back through the provider's
// own registry checks. No privileged registry is used for discovery.
func (s *Server) callerRegistry(ctx context.Context) *rpc.Registry {
	call, _ := CallFromContext(ctx)
	if call.Caller.Admission != TailscaleNotify {
		return s.reg
	}
	r := rpc.New(s.hasCapability)
	type revision struct {
		Revision int `json:"api_revision"`
		Minimum  int `json:"api_min_revision"`
	}
	rpc.Register(r, rpc.Spec{Name: "server.status", Summary: "Check API compatibility.", Safety: rpc.ReadOnly}, func(context.Context, struct{}) (revision, error) { return revision{APIRevision, APIMinRevision}, nil })
	doc, ok := s.reg.Describe(ctx, "mac.notify")
	if ok && doc.Access == "admitted" {
		m := rpc.Method{Spec: rpc.Spec{Name: doc.Name, Summary: doc.Summary, Safety: doc.Safety, Capability: doc.Capability, RequireRevision: true},
			Params: doc.Params, Result: doc.Result, Handler: func(ctx context.Context, params json.RawMessage) (any, error) {
				return s.reg.Call(ctx, "mac.notify", params)
			}}
		if err := r.Add(m); err != nil {
			s.log.Warn("invalid notification method", "err", err)
		}
	}
	return r
}
