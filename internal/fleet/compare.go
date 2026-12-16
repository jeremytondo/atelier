package fleet

import (
	"cmp"
	"context"
	"maps"
	"slices"

	"github.com/jeremytondo/atelier/internal/integrations/mise"
	"github.com/jeremytondo/atelier/internal/miseapi"
)

type ToolHost struct {
	ListEntry
	Coverage Coverage `json:"coverage"`
}
type Group struct {
	Name       string          `json:"name"`
	Requested  string          `json:"requested,omitempty"`
	Installed  miseapi.Version `json:"installed"`
	Configured bool            `json:"configured" doc:"False if this request has no matching configuration on these hosts."`
	Hosts      []string        `json:"hosts"`
	Count      int             `json:"count"`
}
type ToolComparison struct {
	Hosts  []ToolHost `json:"hosts"`
	Groups []Group    `json:"groups"`
	Usable int        `json:"usable"`
}

func (f *manager) compareTools(ctx context.Context, p ToolsParams) (ToolComparison, error) {
	params := miseapi.Params{Tools: p.Tools}
	if err := params.Validate(); err != nil {
		return ToolComparison{}, err
	}
	members, err := f.selectMembers(p.Hosts)
	if err != nil {
		return ToolComparison{}, err
	}
	report := ToolComparison{Hosts: make([]ToolHost, len(members)), Groups: []Group{}}
	inventories := make([]miseapi.Inventory, len(members))
	pending := f.prepareReads(members, func(i int, m ListEntry, gap string) { report.Hosts[i] = ToolHost{m, Coverage{gap}} })
	err = liveReads(ctx, len(pending), func(ctx context.Context, index int) {
		i := pending[index]
		h := &report.Hosts[i]
		inv := &inventories[i]
		if gap := f.fresh(ctx, h.ListEntry, h.Self && (h.NodeID == "" || slices.Contains(p.Hosts, Self))); gap != "" {
			h.Coverage.State = gap
			return
		}
		h.Coverage = f.read(ctx, h.ListEntry, "tools.list", params, inv)
		if h.Coverage.State != "ok" {
			return
		}
		if inv.Tools == nil {
			h.Coverage.State = "invalid_reply"
			return
		}
		seen := map[miseapi.Installed]bool{}
		for _, v := range inv.Tools {
			if !mise.ValidTool(v.Name) || v.Requested == "" || seen[v] || len(p.Tools) > 0 && !slices.Contains(p.Tools, v.Name) && !slices.Contains(p.Tools, v.Name+"@"+v.Requested) {
				h.Coverage.State = "invalid_reply"
				return
			}
			seen[v] = true
		}
	})
	if err != nil {
		return ToolComparison{}, err
	}
	names := map[string]bool{}
	matched := map[string]bool{}
	groups := map[miseapi.Installed][]string{}
	for i, h := range report.Hosts {
		if h.Coverage.State != "ok" {
			continue
		}
		report.Usable++
		for _, v := range inventories[i].Tools {
			names[v.Name] = true
			matched[v.Name], matched[v.Name+"@"+v.Requested] = true, true
			groups[v] = append(groups[v], h.Host)
		}
	}
	for _, name := range p.Tools {
		if !matched[name] {
			names[name] = true
		}
	}
	for i, h := range report.Hosts {
		if h.Coverage.State != "ok" {
			continue
		}
		missing := maps.Clone(names)
		for _, v := range inventories[i].Tools {
			delete(missing, v.Name)
		}
		for name := range missing {
			key := miseapi.Installed{Name: name}
			groups[key] = append(groups[key], h.Host)
		}
	}
	for key, hosts := range groups {
		report.Groups = append(report.Groups, Group{Name: key.Name, Requested: key.Requested, Installed: key.Current, Configured: key.Requested != "", Hosts: hosts, Count: len(hosts)})
	}
	slices.SortFunc(report.Groups, func(a, b Group) int {
		return cmp.Or(cmp.Compare(a.Name, b.Name), cmp.Compare(a.Requested, b.Requested), cmp.Compare(b.Installed, a.Installed))
	})
	return report, nil
}
