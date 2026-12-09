# API & CLI Conventions

Atelier's API and CLI are designed to stay consistent, self-describing, and predictable for both humans and agents. For the current full map of every command and RPC method, see [docs/surface.md](surface.md).

## Before you code: issue contract

Before implementing a feature that adds or changes an API method or CLI command, write a short contract block in the issue and settle it first:

```markdown
### API & CLI contract
- **Surface:** API-only | API + CLI subcommand | local-only CLI
- **RPC methods:** `namespace.verb` (`read_only` | `mutating`, capability `…`, sync | `op`)
  - params: `{field: type, optional?: type}`
  - result: `{...}` (or `op` result shape)
  - errors: `bad_request` / `not_found` / `not_supported` / `refused` / `unavailable`
- **Events:** any new `events.*` topic and payload (or none)
- **CLI commands:** `atelier …` (args, flags, human vs `--json` output, exit codes)
- **Compatibility & docs:** `APIRevision` bump? `cmd/atelier/skill/guide.md` update?
```

Keeping this to 10–20 lines makes naming, safety, and error cases obvious before writing Go or Swift.

## API-only vs. dedicated CLI command

Every server-backed capability starts as an RPC method. Do **not** mirror every namespace as a top-level CLI subcommand by default.

- **Keep it API-only (`atelier api call`)** when the capability is mostly driven by agents, scripts, or UI clients, or has a small set of request/response calls (today: `host.*`, `mise.*`, `rex.*`, `t3.*`, `mac.*`).
- **Add a dedicated CLI subcommand** when at least one of these holds:
  1. Humans run it frequently by hand (`status`, `whoami`, `fleet`, `service`).
  2. It needs streaming, waiting, or exit-code ergonomics that `atelier api call` doesn't give (`events`, `op wait`, `op logs -f`, `service logs -f`).
  3. It must work locally with no running server (`setup`, `os`, `version`, `doctor`, `server`, `skill`).

When adding a new namespace, record its CLI mapping in `namespaceCLI` in `cmd/atelier/surface_test.go` and regenerate [docs/surface.md](surface.md).

## RPC API rules

- **Naming:** `namespace.verb` (or `namespace.noun.verb` when a namespace manages distinct resources, as in `mac.space.focus`). All method names and JSON fields are `snake_case`.
- **Strict schemas:** Params must be a closed JSON object (`additionalProperties: false`). Go structs registered with `rpc.Register` get this automatically; provider manifests (`provider-register.json`) are checked by `server.ParseProviderRegistration` and `provider.register`.
- **Self-describing specs:** Every method must have a concise `Summary`, a `Safety` tag (`read_only` or `mutating`), `doc:"..."` tags on non-obvious fields, and at least one schema-checked `Example`.
- **Safe defaults on mutations:** Destructive or disruptive side effects default off (e.g., `reboot: false`, `force: false`).
- **Sync vs. async `op.*`:** Fast, bounded reads and actions return their result directly. Anything that shells out to a long-running tool, streams logs, or can take more than a couple seconds starts an op via `srv.Ops()` and returns an `op.Snapshot` at once.
- **Capabilities:** Gate host- or tool-dependent namespaces with a named capability (`os`, `mise`, `rex`, `t3`, `fleet`, `mac`, `systemd`/`launchd`) so unsupported hosts fail predictably with `not_supported` and `server.status` advertises what's live.
- **Trust boundaries:** By default, registered methods are reachable on both `server.sock` and the tailnet listener (`:8443`). Anything that must stay local to the machine (like `provider.register`) enforces `server.RequireLocal(ctx)` and fails with `refused` over the tailnet.
- **Standard error codes:** Always return one of `bad_request`, `not_found`, `not_supported`, `refused`, `timeout`, `unavailable`, or `internal` (with `.WithField(...)` when a specific param is at fault). Never invent ad-hoc error codes or expect callers to parse error message text.

## CLI rules

- **Keep `cmd/atelier` thin:** Flag parsing, terminal formatting, and exit codes live in `cmd/atelier`; business logic lives in `internal/`.
- **Attach server commands with `g.attach`:** Gives them `-H/--host`, `--json`, `--timeout`, single-line JSON errors on stderr under `--json`, and consistent error-to-exit-code mapping. Local-only commands attached to `g` (like `server` and `doctor`) reject `-H` with `bad_request`.
- **Explicit arguments and group commands:** Every leaf command sets `Args` (`cobra.NoArgs`, `cobra.ExactArgs(n)`, etc.). Every parent command that only groups subcommands uses `RunE: group` so unknown subcommands fail with `bad_request` instead of printing help and exiting `0`.
- **Flags:** Use `kebab-case` names, non-empty usage text, and avoid colliding with root persistent flags (`-H`, `--host`, `--json`, `--timeout`).
- **Non-TTY and `--json` safety:** Server-talking commands never prompt interactively. With `--json`, stdout carries only valid JSON (or NDJSON for streaming commands) and stderr carries the JSON error object.

## API revisions

`APIRevision` and `APIMinRevision` live in `internal/server/server.go` and are reported by `server.status`:

- **Bump `APIRevision`** whenever a change adds something a client may depend on: a new built-in method, a new optional param or result field, a new capability, or a new event topic.
- **Bump `APIMinRevision`** only for breaking changes: removing or renaming a method or field, changing a field's type, or tightening a required param.

## Keeping the surface in sync

Whenever a change touches CLI commands, flags, Go RPC types, or `mac/Sources/AtelierKit/Provider/provider-register.json`:

1. Run `mise run core:surface` to regenerate [docs/surface.md](surface.md) and review the diff.
2. Update `cmd/atelier/skill/guide.md` if agents should know about a new command, namespace, or workflow.
3. Run `mise run core:test` — `TestSurface` and `TestSurfaceInvariants` verify that `docs/surface.md`, the Cobra tree, the RPC registry, `provider-register.json`, and `guide.md` all agree.
