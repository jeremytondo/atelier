package fleet

import (
	"cmp"
	"context"
	"strings"

	"github.com/jeremytondo/atelier/internal/integrations/mise"
	"github.com/jeremytondo/atelier/internal/miseapi"
	"github.com/jeremytondo/atelier/internal/serviceapi"
)

type ToolsParams struct {
	StatusParams
	Tools []string `json:"tools,omitempty" doc:"Global mise tool selectors. Repeat for several. Omit for all. No bump or project tools."`
}

type Tool struct {
	mise.Version
	Allowed string `json:"allowed,omitempty" doc:"An upgrade available within the request, when reported by mise."`
}

type Comparison struct {
	Part    string `json:"part"`
	Field   string `json:"field" doc:"running or channel."`
	Value   string `json:"value,omitempty" doc:"Normalized for comparison. Missing values and stale peers are excluded."`
	Verdict string `json:"verdict" doc:"missing, only, same, common, differs, or tie (multiple most frequent values)."`
	Common  string `json:"common,omitempty" doc:"The most frequent value, when different and unique. This is never a desired version."`
}

type DriftMember struct {
	ListEntry
	Comparisons []Comparison `json:"comparisons"`
	Mise        Coverage     `json:"mise"`
	Tools       []Tool       `json:"tools"`
}

type Drift struct {
	Peers []DriftMember `json:"peers"`
}

func (f *manager) tools(ctx context.Context, m ListEntry, selectors []string) ([]Tool, Coverage) {
	var status miseapi.Status
	tools := []Tool{}
	coverage := f.read(ctx, m, "mise.status", miseapi.Params{Tools: selectors}, &status)
	if coverage.State != "ok" {
		return tools, coverage
	}
	invalid := Coverage{"invalid_reply"}
	if status.Tools == nil || status.Outdated == nil {
		return tools, invalid
	}
	updates := map[string]miseapi.Tool{}
	for _, t := range status.Outdated {
		if t.Latest == "" || updates[t.Name].Latest != "" || t.Bump != "" {
			return []Tool{}, invalid
		}
		updates[t.Name] = t
	}
	selected := map[string]bool{}
	for _, selector := range selectors {
		selected[selector] = false
	}
	seen := map[string]bool{}
	for _, v := range status.Tools {
		if seen[v.Name] || !mise.ValidTool(v.Name) || v.Requested == "" {
			return []Tool{}, invalid
		}
		if len(selected) > 0 {
			exact := v.Name + "@" + v.Requested
			_, byName := selected[v.Name]
			_, byRequest := selected[exact]
			if !byName && !byRequest {
				return []Tool{}, invalid
			}
			if byName {
				selected[v.Name] = true
			}
			if byRequest {
				selected[exact] = true
			}
		}
		seen[v.Name] = true
		u, ok := updates[v.Name]
		if ok && (u.Requested != v.Requested || u.Current != v.Current) {
			return []Tool{}, invalid
		}
		delete(updates, v.Name)
		tools = append(tools, Tool{Version: v, Allowed: u.Latest})
	}
	for _, matched := range selected {
		if !matched {
			return []Tool{}, invalid
		}
	}
	if len(updates) > 0 {
		return []Tool{}, invalid
	}
	return tools, coverage
}

func (f *manager) drift(ctx context.Context, p ToolsParams) (Drift, error) {
	if err := (miseapi.Params{Tools: p.Tools}).Validate(); err != nil {
		return Drift{}, err
	}
	members, err := f.selectMembers(p.Hosts)
	if err != nil {
		return Drift{}, err
	}
	comparisons := Compare(members)
	d := Drift{Peers: make([]DriftMember, len(members))}
	pending := f.prepareReads(members, func(i int, entry ListEntry, gap string) {
		d.Peers[i] = DriftMember{ListEntry: entry, Comparisons: comparisons[entry.Host], Mise: Coverage{gap}, Tools: []Tool{}}
	})
	err = liveReads(ctx, len(pending), func(ctx context.Context, i int) {
		row := &d.Peers[pending[i]]
		row.Tools, row.Mise = f.tools(ctx, row.ListEntry, p.Tools)
	})
	return d, err
}

var VersionParts = []string{"core", "os", "rex", "t3"}

type Part struct {
	Version, Channel string
	Running          string
}

func PartsOf(s Snapshot) map[string]Part {
	parts := map[string]Part{"core": {Version: s.AtelierVersion, Running: s.AtelierVersion}}
	if s.HostStatus != nil {
		parts["os"] = Part{Version: s.HostStatus.OSImageVersion, Running: s.HostStatus.OSImageVersion}
	}
	for _, sv := range s.Services {
		v := sv.Versions
		channel := v.Channel
		if channel == serviceapi.ChannelUnknown {
			channel = ""
		}
		switch sv.Name {
		case serviceapi.Atelier:
			parts["core"] = Part{Version: s.AtelierVersion, Running: s.AtelierVersion, Channel: channel}
		case serviceapi.Rex, serviceapi.T3:
			version := cmp.Or(v.Running, v.Installed)
			if version == "" && sv.Verdict != nil {
				version = sv.Verdict.Version
			}
			parts[string(sv.Name)] = Part{Version: version, Running: v.Running, Channel: channel}
		}
	}
	return parts
}

// Compare supplies both fleet status markers and the drift explanations.
func Compare(members []Snapshot) map[string][]Comparison {
	result := map[string][]Comparison{}
	for _, part := range VersionParts {
		for _, field := range []string{"running", "channel"} {
			if part == "os" && field == "channel" {
				continue
			}
			counts := map[string]int{}
			values := map[string]string{}
			for _, s := range members {
				if s.Status != Online || s.Stale {
					continue
				}
				p := PartsOf(s)[part]
				v := p.Channel
				if field == "running" {
					v = strings.TrimPrefix(p.Running, "v")
					if part == "core" {
						v = serviceapi.CoreVersion(p.Running)
					}
				}
				if v != "" {
					counts[v]++
					values[s.Host] = v
				}
			}
			mode, top, tie := "", 0, false
			for value, n := range counts {
				if n > top {
					mode, top, tie = value, n, false
				} else if n == top {
					tie = true
				}
			}
			for _, s := range members {
				c := Comparison{Part: part, Field: field, Value: values[s.Host]}
				switch {
				case c.Value == "":
					c.Verdict = "missing"
				case len(values) == 1:
					c.Verdict = "only"
				case len(counts) == 1:
					c.Verdict = "same"
				case tie && counts[c.Value] < top:
					c.Verdict = "differs"
				case tie:
					c.Verdict = "tie"
				case c.Value == mode:
					c.Verdict = "common"
				default:
					c.Verdict = "differs"
					c.Common = mode
				}
				result[s.Host] = append(result[s.Host], c)
			}
		}
	}
	return result
}
