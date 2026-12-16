package main

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"sync"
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
		Detail:  "Use --host @all or repeat --host to update peers first and the coordinator last. Only Atelier is upgraded. Wait up to 30m for installation and another 3m for Mac activation. --no-wait returns the accepted job. A successful Mac job records installation only.",
		Example: "  atelier update\n  atelier --host macbook-air update --json",
		Dispatch: func(cmd *cobra.Command, _ map[string]any, _ json.RawMessage) error {
			if g.multiple() {
				if noWait(cmd) {
					return rpc.NewError(rpc.CodeBadRequest, "multi-host updates require verification. Remove --no-wait")
				}
				return g.updateFleet(cmd)
			}
			raw, err := g.startUpdate(cmd)
			if err != nil {
				return err
			}
			if noWait(cmd) {
				return g.accepted(cmd, raw)
			}
			row := g.waitUpdate(cmd, raw)
			if err := g.showUpdates(cmd, []updateRow{row}); err != nil {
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
			return rpc.NewError(rpc.CodeNotSupported, "this server needs an initial local upgrade to a build with atelier.update")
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
	} else {
		var st server.Status
		if err := g.callInto(cmd, "server.status", &st); err != nil {
			return r.problem(err)
		}
		if st.HostID != g.hostID || st.Compatibility() != "compatible" || core(st.AtelierVersion) != core(install.Installed) {
			r.Status = "pending"
			r.Error = rpc.NewError(rpc.CodeUnavailable, "running Core build or host identity unverified. Check atelier version")
			return r
		}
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
			var report serviceapi.AtelierVersion
			err = g.callInto(cmd, "atelier.version", &report)
			v := report.Mac
			if err == nil && v == nil {
				return rpc.NewError(rpc.CodeUnavailable, "missing Mac activation report")
			}
			if err == nil {
				if v.Installed == nil || *v.Installed != *want {
					return rpc.NewError(rpc.CodeUnavailable, "installed app changed during handoff. Check atelier.version")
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
			return rpc.NewError(rpc.CodeTimeout, "installed. Activation unconfirmed. Check atelier.version and server.status")
		case <-time.After(2 * time.Second):
		}
	}
}

func (g *globalFlags) updateFleet(cmd *cobra.Command) error {
	targets, err := g.targets(cmd)
	if err != nil {
		return err
	}
	ctx := cmd.Context()
	rows := make([]updateRow, len(targets))
	counts := map[string]int{}
	for _, t := range targets {
		counts[t.hostID]++
	}
	run := func(i int) {
		target := targets[i]
		p := target.member
		r := updateRow{Host: p.Host, HostID: p.HostID}
		defer func() { rows[i] = r }()
		if err := target.ready(); err != nil {
			r = r.problem(err)
			if p.Status != fleet.Online {
				r.Status = string(p.Status)
			}
			return
		}
		if ctx.Err() != nil || counts[p.HostID] != 1 {
			r = r.problem(rpc.NewError(rpc.CodeRefused, "interrupted or ambiguous host identity"))
			return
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
	for i, t := range targets {
		p := t.member
		if !p.Self {
			peers.Go(func() { run(i) })
		}
	}
	peers.Wait()
	// Do not take down the coordinator while a dispatched peer update
	// remains unverified. Offline or unsupported peers received no change.
	var pending bool
	for _, r := range rows {
		if r.Status == "acceptance_unknown" || r.Job != nil && r.Status != "updated" && r.Status != "unchanged" {
			pending = true
		}
	}
	for i, t := range targets {
		p := t.member
		if p.Self {
			if pending {
				rows[i] = updateRow{Host: p.Host, HostID: p.HostID, Status: "skipped", Error: rpc.NewError(rpc.CodeUnavailable, "peer update not verified. Coordinator left running")}
				continue
			}
			run(i)
		}
	}
	if err := g.showUpdates(cmd, rows); err != nil {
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

func (g *globalFlags) showUpdates(cmd *cobra.Command, rows []updateRow) error {
	if g.json {
		return printValue(cmd.OutOrStdout(), map[string]any{"hosts": rows})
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
