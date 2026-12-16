package miseapi

import (
	"context"
	"encoding/json"
	"strings"
	"time"

	"github.com/jeremytondo/atelier/internal/fanout"
	"github.com/jeremytondo/atelier/internal/integrations/mise"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// A missing version is explicit on the wire, including in discovery.
type Version string

func (v Version) MarshalJSON() ([]byte, error) {
	if v == "" {
		return []byte("null"), nil
	}
	return json.Marshal(string(v))
}
func (Version) JSONSchema() *rpc.Schema { return &rpc.Schema{Type: "string", Nullable: true} }

type Installed struct {
	Name      string  `json:"name"`
	Requested string  `json:"requested"`
	Current   Version `json:"current" doc:"Installed version, null if missing."`
}
type Inventory struct {
	Tools []Installed `json:"tools"`
}
type Row struct {
	Installed
	Allowed Version `json:"allowed" doc:"Newest version allowed by the configured request."`
	Latest  Version `json:"latest" doc:"Newest release overall, independent of the request."`
	Note    string  `json:"note,omitempty"`
}
type Report struct {
	Tools []Row `json:"tools"`
}
type StatusParams struct {
	Params
	IncludeLatest *bool `json:"include_latest,omitempty" doc:"Defaults to true. Set false to check allowed versions only, as for a preview."`
}

func (s *service) list(ctx context.Context, p Params) (Inventory, error) {
	if err := p.Validate(); err != nil {
		return Inventory{}, err
	}
	path, err := s.mise()
	if err != nil {
		return Inventory{}, err
	}
	ctx, cancel := context.WithTimeout(ctx, statusTimeout)
	defer cancel()
	raw, err := s.runner(nil).Output(ctx, path, mise.GlobalArgs(s.dir)...)
	if err != nil {
		return Inventory{}, s.runErr(err)
	}
	configured, err := mise.ParseGlobal([]byte(raw), p.Tools)
	if err != nil {
		return Inventory{}, s.runErr(err)
	}
	result := Inventory{Tools: []Installed{}}
	for _, v := range configured {
		if len(p.Tools) > 0 {
			found := false
			for _, name := range p.Tools {
				if name == v.Name || name == v.Name+"@"+v.Requested {
					found = true
					break
				}
			}
			if !found {
				continue
			}
		}
		result.Tools = append(result.Tools, Installed{v.Name, v.Requested, Version(v.Current)})
	}
	return result, nil
}

func (s *service) report(ctx context.Context, p StatusParams) (Report, error) {
	if err := p.Validate(); err != nil {
		return Report{}, err
	}
	st, err := s.status(ctx, p.Params)
	if err != nil {
		return Report{}, err
	}
	allowed := map[string]string{}
	for _, t := range st.Outdated {
		allowed[t.Name] = t.Latest
	}
	result := Report{Tools: make([]Row, len(st.Tools))}
	var lookups []int
	for i, v := range st.Tools {
		row := Row{Installed: Installed{v.Name, v.Requested, Version(v.Current)}, Allowed: Version(v.Current)}
		if a, ok := allowed[v.Name]; ok {
			row.Allowed = Version(a)
		}
		if row.Current == "" {
			row.Note = "missing installation. "
		}
		if st.multiple[v.Name] {
			row.Allowed = ""
			row.Note += "multiple global requests. Allowed version unknown. "
		} else if row.Allowed == "" {
			row.Note += "allowed version unavailable. "
		}
		switch {
		case p.IncludeLatest != nil && !*p.IncludeLatest:
			row.Note += "latest not requested"
		case v.Requested == "latest" && row.Allowed != "":
			row.Latest = row.Allowed
		default:
			lookups = append(lookups, i)
			row.Note += "latest unavailable"
		}
		row.Note = strings.TrimSpace(row.Note)
		result.Tools[i] = row
	}
	if len(lookups) > 0 {
		// This optional work has its own budget. An error cannot discard an
		// allowed version or influence a guarded update.
		path, err := s.mise()
		if err == nil {
			latest, cancel := context.WithTimeout(ctx, 3*time.Second)
			defer cancel()
			fanout.Each(latest, 6, len(lookups), func(ctx context.Context, i int) error {
				row := &result.Tools[lookups[i]]
				if !mise.ValidTool(row.Name) {
					return nil
				}
				args := []string{"latest", row.Name}
				if s.dir != "" {
					args = append([]string{"--cd", s.dir}, args...)
				}
				v, err := s.runner(nil).Output(ctx, path, args...)
				if err == nil && len(strings.Fields(v)) == 1 {
					row.Latest = Version(strings.TrimSpace(v))
					row.Note = strings.TrimSpace(strings.TrimSuffix(row.Note, "latest unavailable"))
				}
				return nil
			})
		}
	}
	return result, nil
}
