# Atelier architecture

Keep this document focused on decisions future changes must preserve and the reasons behind them. Put procedures in [setup](setup.md), version-specific changes in release notes and command and method details in the [generated reference](reference.md).

## Topology and ownership

Every machine runs the same Go server for its user. A CLI or agent on any machine can call a peer directly if that peer admits it. The Mac presents the fleet but has no special authority. Other machines must keep working when the Mac is offline.

- **Mac.** Atelier.app bundles the CLI and server. The server can outlive the app, so native actions belong to the app and disappear from discovery when it disconnects.
- **Linux.** The bootc image owns the base system. The user's mise installation supplies the core so the OS and server can update independently.
- **Provisioning.** Atelier owns machine identity, privileged setup and service wiring. Personal tools and configuration belong in the separate dotfiles repository.
- **Integrations.** Rex owns terminals. T3 Code owns threads, worktrees and its service lifecycle. Atelier uses their local interfaces. Either can be unavailable without taking down Atelier.

## Fleet

A **host** is a physical or virtual machine. Its **server** is the Atelier process, which can restart without changing host identity. An **endpoint** is one address of that server. The **fleet** consists of this host and its known **peers**, including offline machines. The **coordinator** is the host collecting results for a selection and may itself be a target.

Each server keeps its own view of the fleet so dashboards can answer without waiting on every peer. Treat snapshots as potentially stale. Read local state in process, follow source events such as `host.changed` and `service.versions`, and exclude `host.list.*` and `job.log` from both local and remote inputs. Subscribe before loading `host.list` and reconcile queued changes on every connection.

Use names for selection and stable host IDs for identity. Never choose between ambiguous matches or let a replacement inherit a previous machine's observations. Recheck identity and live state before acting.

A fleet tool upgrade must apply only the selection the user reviewed. Bind confirmation to that selection, consume it once and have each target recheck its own configuration before changing anything. The coordinator records progress so [recovery](setup.md#job-recovery) can inspect each target without repeating dispatch.

For Atelier's own updates, each target controls its installation source and owns its update job. Update peers before the coordinator. A parent job on the coordinator would prevent its own update because the server waits for active work to finish.

## Transport & trust

Both listeners share one RPC registry. The connection establishes the caller's authority.

- **Local.** Check the Unix socket's peer credentials against the server user's UID. Reject calls through the machine's own tailnet address because they would bypass that check.
- **Tailnet.** Listen directly on Tailscale addresses. A local process could forge identity headers through a loopback proxy. Derive identity from Tailscale, validate the destination host and reject browser requests. Reject shared nodes. Require the same verified owner for personal peers and an explicit grant for tagged nodes. Bind each connection to both node identities and the original admission. Recheck them before dispatch and before releasing protected results or events. Fail closed if identity cannot be verified.

**Personal peers and configured managers can make changes**, including rebooting a machine with [OS permissions](setup.md#os-updates-over-the-api). Managing a [tagged VM](setup.md#restricted-development-vm) gives it no return access. A receiving Mac can grant notifications separately. Only local callers may relay requests, so a peer cannot borrow another server's authority.

Providers register only over the local socket. The server must enforce each method's access rules during discovery and dispatch because providers receive no caller identity. Safety labels describe effects. Neither those labels nor API revision declarations grant access.

On Mac, verify the signing team and expected identity of replacement code before handing it control. Verify the launched helper itself before it runs, since a checked path can be replaced. This trusts same-team releases across versions, including downgrades, and assumes trusted OS process control.

## Jobs and recovery

The accepting host owns the job and records acceptance before starting work. Only one server may own a history at a time. If history is unreadable, block changes and keep diagnostics available for [repair](setup.md#recover-private-job-history). Persist structured results and verification evidence. Keep raw logs and subprocess diagnostics in memory.

A lost reply can mean the change already happened. Never replay a change automatically or infer acceptance from a similar job. Retry reads through the original route after confirming the same host. Interrupting a wait leaves the job alone.

After a restart, resolve interrupted jobs from saved evidence without resuming work. A new server instance alone cannot prove a managed restart or reboot. Require evidence specific to the requested change within its verification window. Report a proven mismatch as failure and insufficient evidence as unknown. Waiters, events and restored history must agree on the outcome. See [job recovery](setup.md#job-recovery).

## CLI design

Start server-backed capabilities as RPC methods reachable through `atelier api call`. Add a dedicated subcommand only when at least one of these applies.

- People run it frequently by hand.
- It needs controls for streaming or waiting.
- It must work locally without a running server.

Keep flag parsing and terminal output in the CLI. Derive validation, discovery, offline help and completion from the registry. Map each command explicitly. Use a positional subject and kebab-case flags for options. Reserve bare `key=value` for arbitrary data. Keep nested JSON and exact wire keys in `api call`.

Honor the selected server throughout a workflow. A failed connection must never redirect a command to another machine. Check compatibility and live capabilities over the intended transport. Give automation structured output, stable error codes and bounded waits.
