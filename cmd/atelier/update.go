package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"os/signal"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/spf13/cobra"

	"github.com/jeremytondo/atelier/internal/fleet"
	"github.com/jeremytondo/atelier/internal/job"
	"github.com/jeremytondo/atelier/internal/macapp"
	"github.com/jeremytondo/atelier/internal/rpc"
	"github.com/jeremytondo/atelier/internal/server"
	"github.com/jeremytondo/atelier/internal/serviceapi"
)

const updateWait = 30 * time.Minute

func newUpdateCmd(g *globalFlags) *cobra.Command {
	def := serviceapi.CommandMethods()[serviceapi.UpdateMethod]
	// The CLI supplies the identity it observed, never a user override.
	def.Params = rpc.SchemaFor[struct{}]()
	return methodCommand{Method: def,
		Detail:  "Only Atelier is upgraded. Wait up to 30m for installation and another 3m for Mac activation. --no-wait returns the accepted job. A successful Mac job records installation only.",
		Example: "  atelier update\n  atelier --host macbook-air update --json",
		Dispatch: func(cmd *cobra.Command, _ map[string]any, _ json.RawMessage) error {
			raw, err := g.startUpdate(cmd)
			if err != nil {
				return err
			}
			if noWait(cmd) {
				return g.accepted(cmd, raw)
			}
			row := g.waitUpdate(cmd, raw)
			if err := g.showUpdates(cmd, []updateRow{row}, false); err != nil {
				return err
			}
			if row.Job != nil && row.Job.State != job.Succeeded && (row.Error == nil || row.Error.Data.JobID == "") {
				return exitError{jobExit(row.Job.State)}
			}
			if row.Error != nil {
				return exitError{exitCode(row.Error.Data.Code)}
			}
			return nil
		},
	}.command(g)
}

func (g *globalFlags) startUpdate(cmd *cobra.Command) (json.RawMessage, error) {
	if err := g.checkRevision(cmd, serviceapi.UpdateMethod); err != nil {
		return nil, err
	}
	method := methodCommand{Method: serviceapi.CommandMethods()[serviceapi.UpdateMethod],
		Missing: func(*cobra.Command, string) error {
			return rpc.NewError(rpc.CodeNotSupported, "this server needs an initial local upgrade to a build with service.update")
		}}
	params := map[string]any{"host_id": g.hostID}
	data, err := encodeParams(params)
	if err != nil {
		return nil, err
	}
	if err := g.checkLiveMethod(cmd, method, params, data); err != nil {
		return nil, err
	}
	return g.call(cmd, serviceapi.UpdateMethod, data)
}

type updateRow struct {
	Host        string        `json:"host"`
	HostID      string        `json:"host_id,omitempty"`
	Status      string        `json:"status"`
	RunningCore string        `json:"running_core,omitempty"`
	RunningApp  *macapp.Build `json:"running_app,omitempty"`
	Job         *job.Snapshot `json:"job,omitempty"`
	Error       *rpc.Error    `json:"error,omitempty"`
}

func (r updateRow) problem(err error) updateRow {
	r.Error = rpc.AsError(err)
	r.Status = "failed"
	switch {
	case r.Error.Data.Acceptance == "unknown":
		r.Status = "acceptance_unknown"
	case r.Error.Data.Code == rpc.CodeNotSupported:
		r.Status = "unsupported"
	case r.Job != nil && r.Job.State == job.Canceled:
		r.Status = "canceled"
	case r.Job != nil && (r.Job.State == job.Running || r.Job.State == job.Unknown):
		r.Status = "unknown"
	}
	return r
}

func (g *globalFlags) waitUpdate(cmd *cobra.Command, raw json.RawMessage) updateRow {
	r := updateRow{Host: g.targetName(), HostID: g.hostID}
	start, err := startedJob(serviceapi.UpdateMethod, raw)
	if err != nil {
		return r.problem(err)
	}
	r.Job = &start
	_, snapshot, err := g.checkedWait(cmd, start, updateWait)
	if err != nil {
		return r.problem(err)
	}
	r.Job = &snapshot
	if snapshot.Error != nil {
		return r.problem(rpc.NewError(snapshot.Error.Code, snapshot.Error.Message))
	}
	if snapshot.State != job.Succeeded {
		return r.problem(rpc.Errorf(rpc.CodeUnavailable, "job %s. %s", snapshot.State, g.waitHint(start)))
	}
	var install serviceapi.UpdateResult
	core := serviceapi.CoreVersion
	if json.Unmarshal(snapshot.Result, &install) != nil || install.Previous == "" || install.Installed == "" || install.Running == "" ||
		(install.App == nil) != (install.PreviousApp == nil) || install.App == nil && core(install.Running) != core(install.Installed) {
		return r.problem(rpc.NewError(rpc.CodeUnavailable, "incomplete installation evidence. Check service list on the same target"))
	}
	r.Status = "unchanged"
	if core(install.Previous) != core(install.Installed) {
		r.Status = "updated"
	}
	if install.App != nil {
		if *install.App != *install.PreviousApp {
			r.Status = "updated"
		}
		if err := g.waitMacActivation(cmd, install); err != nil {
			r.Status = "pending"
			r.Error = rpc.AsError(err)
			return r
		}
		r.RunningApp = install.App
	}
	r.RunningCore = install.Installed
	return r
}

// Only repeat reads. Require both the app build and the managed server's
// Core, even for Mac releases that bundle an unchanged Core.
func (g *globalFlags) waitMacActivation(cmd *cobra.Command, install serviceapi.UpdateResult) error {
	original := cmd.Context()
	ctx, cancel := context.WithTimeout(original, 3*time.Minute)
	defer cancel()
	cmd.SetContext(ctx)
	defer cmd.SetContext(original)
	want := install.App
	if want.Build == "" || want.Version == "" || want.Core != install.Installed {
		return rpc.NewError(rpc.CodeUnavailable, "invalid Mac installation evidence")
	}
	var retry reconnect
	for {
		var st server.Status
		err := g.callInto(cmd, "server.status", &st)
		if err == nil {
			if st.HostID != g.hostID || st.Compatibility() != "compatible" {
				return rpc.NewError(rpc.CodeRefused, "server identity or API changed during the Mac update")
			}
			var v macapp.Versions
			err = g.callInto(cmd, "host.mac_version", &v)
			if err == nil {
				if v.Installed == nil || *v.Installed != *want {
					return rpc.NewError(rpc.CodeUnavailable, "installed app changed during handoff. Check host.mac_version")
				}
				if v.State == "running" && v.Running != nil && *v.Running == *want && serviceapi.CoreVersion(st.AtelierVersion) == serviceapi.CoreVersion(install.Installed) {
					return nil
				}
				if v.State == "not_running" && v.RestartPhase == "" {
					return rpc.NewError(rpc.CodeUnavailable, "installed. Open Atelier.app on this Mac to finish activation")
				}
				if v.Update == "stalled" {
					return rpc.NewError(rpc.CodeUnavailable, "installed. Check Update Installed in the Atelier menu")
				}
			}
		}
		if err != nil {
			if retry.retry(ctx, err, reconnectLimit) {
				continue
			}
			return err
		}
		retry = reconnect{}
		select {
		case <-ctx.Done():
			return rpc.NewError(rpc.CodeTimeout, "installed. Activation unconfirmed. Check host.mac_version and server.status")
		case <-time.After(2 * time.Second):
		}
	}
}

func (g *globalFlags) fleetUpdateCmd(list rpc.MethodDefinition) *cobra.Command {
	cmd := methodCommand{Method: list, Validate: func(map[string]any) error {
		if g.remote() {
			return rpc.NewError(rpc.CodeRefused, "fleet update requires a local coordinator. Use --host @self")
		}
		return nil
	}, Result: g.updateFleet}.command(g)
	cmd.Annotations[rpcMethod] += " " + serviceapi.UpdateMethod
	cmd.Use = strings.Replace(cmd.Use, "list", "update", 1)
	cmd.Short = "From the local coordinator, update Atelier on selected fleet members or the entire fleet by default."
	cmd.Long = cmd.Short + "\n\nRead fleet.list locally and call service.update directly on each online member. Repeat hosts= with exact names to limit the selection. Wait for peers first, then update this machine. Offline members are never queued. Any unverified member gives a nonzero exit."
	cmd.Example = "  atelier fleet update hosts=mini hosts=macbook-air\n  atelier --host @self fleet update --json"
	return cmd
}

func (g *globalFlags) updateFleet(cmd *cobra.Command, params map[string]any, raw json.RawMessage) error {
	var list fleet.List
	if json.Unmarshal(raw, &list) != nil || len(list.Peers) == 0 {
		return rpc.NewError(rpc.CodeUnavailable, "no fleet members to update")
	}
	// Fail closed if an older coordinator ignored the requested subset.
	if names, ok := params["hosts"].([]any); ok {
		selected := make(map[string]bool, len(names))
		for _, name := range names {
			selected[name.(string)] = true
		}
		for _, p := range list.Peers {
			if !selected[p.Host] {
				return rpc.NewError(rpc.CodeRefused, "fleet.list returned a different selection")
			}
			delete(selected, p.Host)
		}
		if len(selected) != 0 {
			return rpc.NewError(rpc.CodeRefused, "fleet.list omitted a selected host")
		}
	}
	ctx, stop := signal.NotifyContext(cmd.Context(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	rows := make([]updateRow, len(list.Peers))
	counts := map[string]int{}
	for _, p := range list.Peers {
		counts[p.HostID]++
	}
	run := func(i int, p fleet.ListEntry) {
		r := updateRow{Host: p.Host, HostID: p.HostID}
		defer func() { rows[i] = r }()
		if p.Status != fleet.Online {
			r.Status = string(p.Status)
			return
		}
		switch {
		case ctx.Err() != nil:
			r.Error = rpc.NewError(rpc.CodeUnavailable, "interrupted before dispatch")
		case p.Stale:
			r.Error = rpc.NewError(rpc.CodeRefused, "fleet discovery is stale")
		case p.HostID == "" || counts[p.HostID] != 1:
			r.Error = rpc.NewError(rpc.CodeRefused, "missing or ambiguous host identity")
		case !p.Self && !strings.HasPrefix(p.Endpoint, "http://") && !strings.HasPrefix(p.Endpoint, "https://"):
			r.Error = rpc.NewError(rpc.CodeRefused, "invalid peer endpoint")
		}
		if r.Error != nil {
			r.Status = "skipped"
			return
		}
		target := *g
		target.hostID = p.HostID
		if !p.Self {
			target.server, target.target = p.Endpoint, nil
		}
		child := &cobra.Command{}
		child.SetContext(ctx)
		start, err := target.startUpdate(child)
		if err != nil {
			r = r.problem(err)
			return
		}
		r = target.waitUpdate(child, start)
		r.Host = p.Host
	}
	// The coordinator cannot hold a parent job open while its own server
	// drains. Leave it available until the peers have reported back.
	var peers sync.WaitGroup
	for i, p := range list.Peers {
		if !p.Self {
			peers.Go(func() { run(i, p) })
		}
	}
	peers.Wait()
	for i, p := range list.Peers {
		if p.Self {
			run(i, p)
		}
	}
	if err := g.showUpdates(cmd, rows, true); err != nil {
		return err
	}
	var failed bool
	for _, r := range rows {
		switch r.Status {
		case "updated", "unchanged":
		case "acceptance_unknown", "pending":
			return exitError{jobExit(job.Unknown)}
		case "unknown":
			if r.Job != nil {
				return exitError{jobExit(job.Unknown)}
			}
			failed = true
		default:
			failed = true
		}
	}
	if failed {
		return exitError{jobExit(job.Failed)}
	}
	return nil
}

func (g *globalFlags) showUpdates(cmd *cobra.Command, rows []updateRow, multiple bool) error {
	if g.json {
		var value any = rows[0]
		if multiple {
			value = struct {
				Peers []updateRow `json:"peers"`
			}{rows}
		}
		data, err := json.Marshal(value)
		if err != nil {
			return err
		}
		return printJSON(cmd.OutOrStdout(), data)
	}
	for _, r := range rows {
		detail := ""
		if r.Job != nil {
			var install serviceapi.UpdateResult
			if json.Unmarshal(r.Job.Result, &install) == nil && install.Installed != "" {
				detail = "Core " + install.Previous + " → " + install.Installed
				if install.App != nil && install.PreviousApp != nil {
					detail = install.PreviousApp.String() + " → " + install.App.String()
				}
			}
			detail += "  " + r.Job.JobID
		}
		if r.Error != nil {
			detail += "  " + r.Error.Message
		}
		fmt.Fprintf(cmd.OutOrStdout(), "%s  %s  %s\n", terminalField(r.Host), terminalField(r.Status), terminalField(strings.TrimSpace(detail)))
	}
	return nil
}
