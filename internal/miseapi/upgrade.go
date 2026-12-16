package miseapi

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/jeremytondo/atelier/internal/command"
	"github.com/jeremytondo/atelier/internal/integrations/mise"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/rpc"
)

// Upgraded records the observed versions and requests, including changes
// to the config that didn't change the installed version.
type Upgraded struct {
	Name            string `json:"name"`
	From            string `json:"from,omitempty" doc:"Absent if previously missing."`
	To              string `json:"to"`
	RequestedBefore string `json:"requested_before"`
	RequestedAfter  string `json:"requested_after"`
}

// Result is available even when mise exits unsuccessfully. A nil Outdated
// means the check failed, distinct from a successful empty list.
type Result struct {
	Attempted         bool           `json:"attempted" doc:"Whether mise was asked to upgrade anything. False for a no-op."`
	Upgraded          []Upgraded     `json:"upgraded"`
	Unchanged         []mise.Version `json:"unchanged"`
	Unverified        []mise.Version `json:"unverified" doc:"Before versions whose new installation could not be verified."`
	Outdated          *[]Tool        `json:"outdated,omitempty" doc:"Still outdated after the upgrade. Absent when unknown."`
	VerificationError string         `json:"verification_error,omitempty"`
}

type inspection int

const (
	forReport inspection = iota
	forUpgrade
)

// inspect resolves selectors against the global config before passing names
// to mise. A version on mise's command line can override the request, even
// writing a new one with --bump. Never forward it.
func (s *service) inspect(ctx context.Context, r command.Runner, path string, p Params, mode inspection) (Status, error) {
	raw, err := r.Output(ctx, path, mise.GlobalArgs(s.dir)...)
	if err != nil {
		return Status{}, s.runErr(err)
	}
	all, err := mise.ParseGlobal([]byte(raw), p.Tools)
	if err != nil {
		return Status{}, s.runErr(err)
	}
	st := Status{multiple: map[string]bool{}, Tools: []mise.Version{}, Outdated: []Tool{}}
	var names []string
	seen := map[string]mise.Version{}
	matched := make(map[string]bool, len(p.Tools))
	for _, selector := range p.Tools {
		matched[selector] = false
	}
	for i, v := range all {
		if len(p.Tools) > 0 {
			exact := v.Name + "@" + v.Requested
			_, byName := matched[v.Name]
			_, byRequest := matched[exact]
			if !byName && !byRequest {
				continue
			}
			if byName {
				matched[v.Name] = true
			}
			if byRequest {
				matched[exact] = true
			}
		}
		st.Tools = append(st.Tools, v)
		// A name-only upgrade could also touch the other request. The
		// inventory is sorted and mise outdated reports one row per name.
		if i > 0 && all[i-1].Name == v.Name || i+1 < len(all) && all[i+1].Name == v.Name {
			if mode == forUpgrade {
				return Status{}, rpc.Errorf(rpc.CodeUnavailable, "multiple global versions of %s, cannot verify a unique request", v.Name)
			}
			st.multiple[v.Name] = true
			continue
		}
		seen[v.Name] = v
		if len(p.Tools) > 0 {
			names = append(names, v.Name)
		}
	}
	for _, selector := range p.Tools {
		if !matched[selector] {
			// Keep the observed versions if a request disappeared during
			// readback. Before an upgrade any mismatch stops the entire job.
			return st, rpc.Errorf(rpc.CodeNotFound, "%q matches no global mise request. Check tools status without filters on this server", selector).WithField("tools")
		}
	}
	if len(seen) == 0 {
		return st, nil
	}
	raw, err = r.Output(ctx, path, mise.GlobalOutdatedArgs(s.dir, false, names)...)
	if err != nil {
		return st, s.runErr(err)
	}
	if raw = strings.TrimSpace(raw); raw == "" || raw == "null" {
		return st, rpc.NewError(rpc.CodeUnavailable, "missing JSON from mise outdated")
	}
	parsed, err := mise.ParseOutdated([]byte(raw))
	if err != nil {
		return st, s.runErr(err)
	}
	for _, t := range parsed {
		// Unfiltered mise outdated also lists skills. Only tool requests
		// seen in the global inventory are in scope.
		v, ok := seen[t.Name]
		if !ok {
			if st.multiple[t.Name] || strings.HasPrefix(t.Name, "skill:") {
				continue
			}
			return st, rpc.Errorf(rpc.CodeUnavailable, "unexpected tool %q in mise outdated", t.Name)
		}
		if !mise.ValidTool(t.Name) || t.Bump != "" || t.Latest == "" || t.Requested != v.Requested || t.Current != v.Current {
			return st, rpc.Errorf(rpc.CodeUnavailable, "inconsistent global version for %s from mise ls and mise outdated", t.Name)
		}
		st.Outdated = append(st.Outdated, toolOf(t))
	}
	return st, nil
}

func (s *service) run(ctx context.Context, o *job.Job, path string, upgrade UpgradeParams) (any, error) {
	p := upgrade.Params
	r := s.runner(o)
	before, err := s.inspect(ctx, r, path, p, forUpgrade)
	if err != nil {
		return nil, err
	}
	if upgrade.Guard != nil && *upgrade.Guard != Guard(s.hostID, s.instanceID, before) {
		return nil, rpc.NewError(rpc.CodeRefused, "global requests, installations or available upgrades changed before dispatch")
	}
	if len(before.Outdated) == 0 {
		o.Logf("No selected global tool is outdated.")
		return compare(before, before, nil), nil
	}
	// Explicit names keep skills and tools outside the selection untouched.
	var names []string
	for _, t := range before.Outdated {
		names = append(names, t.Name)
	}
	runErr := r.Run(ctx, path, mise.UpgradeArgs(s.dir, false, names)...)

	// Even a canceled or failed install may have changed some tools. Keep the
	// exclusive job until readback ends and use names in case requests moved.
	rctx, cancel := context.WithTimeout(s.life, rereadTimeout)
	defer cancel()
	if len(p.Tools) > 0 {
		p.Tools = nil
		for _, v := range before.Tools {
			p.Tools = append(p.Tools, v.Name)
		}
	}
	after, checkErr := s.inspect(rctx, r, path, p, forUpgrade)
	res := compare(before, after, checkErr)
	switch {
	case runErr != nil && ctx.Err() != nil:
		return res, ctx.Err()
	case runErr != nil:
		return res, s.runErr(runErr)
	case res.VerificationError != "":
		return res, rpc.Errorf(rpc.CodeUnavailable, "upgrade verification failed. Check tools status on this server. %s", res.VerificationError)
	case len(after.Outdated) > 0:
		return res, rpc.NewError(rpc.CodeUnavailable, "some tools remain outdated. Check the job logs and tools status on this server")
	}
	// A clean outdated report alone is insufficient. A different pin can
	// make an unexpected install appear current.
	allowed := map[string]string{}
	for _, v := range before.Outdated {
		allowed[v.Name] = v.Latest
	}
	for _, u := range res.Upgraded {
		if u.RequestedBefore != u.RequestedAfter || upgrade.Guard != nil && u.To != allowed[u.Name] {
			return res, rpc.NewError(rpc.CodeUnavailable, "installed version or global request differs from the selected update")
		}
		delete(allowed, u.Name)
	}
	if len(allowed) != 0 {
		return res, rpc.NewError(rpc.CodeUnavailable, "the selected update could not be verified")
	}
	return res, nil
}

func compare(before, after Status, checkErr error) Result {
	res := Result{Attempted: len(before.Outdated) > 0, Upgraded: []Upgraded{}, Unchanged: []mise.Version{}, Unverified: []mise.Version{}}
	if checkErr != nil {
		res.VerificationError = checkErr.Error()
	} else {
		res.Outdated = &after.Outdated
	}
	installed := map[string]mise.Version{}
	for _, v := range after.Tools {
		installed[v.Name] = v
	}
	for _, b := range before.Tools {
		a, ok := installed[b.Name]
		switch {
		case ok && a == b:
			res.Unchanged = append(res.Unchanged, b)
		case !ok || a.Current == "":
			res.Unverified = append(res.Unverified, b)
		default:
			res.Upgraded = append(res.Upgraded, Upgraded{Name: b.Name, From: b.Current, To: a.Current, RequestedBefore: b.Requested, RequestedAfter: a.Requested})
		}
	}
	if len(res.Unverified) > 0 && checkErr == nil {
		res.VerificationError = fmt.Sprintf("missing global installation for %s", res.Unverified[0].Name)
		res.Outdated = nil
	}
	return res
}

// HistoryResult keeps observed versions without command diagnostics.
func (r Result) HistoryResult() any {
	if r.VerificationError != "" {
		r.VerificationError = "verification failed. Check tools status"
	}
	return r
}

// Guard is an optimistic precondition, never an authorization. The
// receiver recomputes it under the exclusive mise job before invoking mise.
func Guard(hostID, instanceID string, st Status) string {
	allowed := map[string]string{}
	for _, t := range st.Outdated {
		allowed[t.Name] = t.Latest
	}
	data, _ := json.Marshal([]any{st.Tools, allowed})
	return fmt.Sprintf("%s/%s/%x", hostID, instanceID, sha256.Sum256(data))
}
