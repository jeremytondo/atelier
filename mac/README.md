# Atelier for Mac

`Atelier.app` is Atelier's native Mac app: a keyboard-driven workspace for macOS with Desktops, ordered window lists, Quick Apps, and a leader menu. It is one native Mac app and an `atelier-mac` command. While it runs, it also offers the Mac's native actions to the rest of Atelier as the `mac.*` methods of the Atelier server on the same Mac; see [The `mac.*` provider](#the-mac-provider).

## Install

Atelier requires macOS 27 on Apple silicon at runtime (the casks enforce 27, while the app builds with the macOS 26 SDK on Xcode 26). Install with `brew install --cask jeremytondo/tap/atelier` (or `jeremytondo/tap/atelier@dev`), then run `atelier-mac doctor`. See [Installing and releasing](docs/releases.md) for channels, mise installs, upgrades, and releases.

The installed app runs this Mac's [Atelier server](../docs/setup.md#on-a-mac-with-atelierapp) from inside itself, and the server listens on the tailnet directly. If an older install left a Tailscale Serve rule on `:8443`, `atelier server install` removes it.

Atelier goes by the order of your Spaces, which macOS rearranges by most recent use unless that setting is off. `atelier-mac doctor` and Setup say when it's on, and how to turn it off.

## Build and check

Atelier builds for Apple silicon Macs only, with Xcode 26 (Swift 6.2, the macOS 26 SDK). From anywhere in the repository:

| Command | Result |
| -- | -- |
| `mise run mac:build` | Builds the Swift package, with the `atelier-mac` command at `mac/.build/debug/atelier-mac`. It's `swift build` in `mac/`. |
| `mise run mac:test` | Runs the Swift tests. It's `swift test` in `mac/`. |
| `mise run mac:dev` | Builds the development `Atelier.app` into `mac/.build/xcode` with `xcodebuild`, and opens it. |
| `mise run mac:package` | Builds the signed `Atelier.app` that ships into `mac/dist`, without notarizing it. Needs a Developer ID certificate. |
| `mise run mac:release-test` | Tests the release scripts against disposable history and fake GitHub and tap commands. |

The `Mac check` workflow runs `swift build`, `swift test`, and the release script tests, and builds the app unsigned with `xcodebuild`, on pull requests that touch `mac/`.

The development app appears in the menu bar. It needs the Accessibility permission, and without it opens its setup window, which says so and has the way to the right settings pane; **Setup…** in its menu opens that window again. The build is signed with your Apple Development certificate when you have one, so the permission survives rebuilds.

`atelier-mac --help` lists what the command can ask the running app, one subcommand per request, such as `atelier-mac desktops new` or `atelier-mac windows move by -1`. The two talk over `atelier.sock` in `~/Library/Application Support/Atelier/`, where the app also keeps the window lists between runs. Changing Desktops needs macOS 27.

`atelier-mac doctor` checks the installation and changes nothing; it works with no app running and exits with 1 when something is wrong. It also asks the installed app's own `atelier` whether the server answers, is the build the app carries, and is on the tailnet. `atelier-mac quit` and `atelier-mac restart` end and restart the app once any command in progress is done; `restart` leaves closed an app that quit by another road while it was asking, opens again one that ended by itself while busy, as by a crash, and leaves a restart already under way to it. An update installed under the running app, as mise's is, needs no restart: the app restarts as it by itself once nothing is running (see [Mac upgrades](docs/releases.md#with-mise)). `atelier-mac doctor --help` and the others say the rest.

### How the code is laid out

Target dependencies in [`Package.swift`](Package.swift) enforce the package layering (`UI` → `AtelierKit` → `MacOS` → `DesktopBridge`, plus `Client` and `ServerLink`, with `App/` bundling `UI` and `AtelierKit`). Shortcuts, the leader menu, `atelier-mac`, and `mac.*` all run the same `AtelierKit` commands; only `MacOS` touches Accessibility or private macOS APIs. Tests use Swift Testing and small hand-written fakes such as `FakeMac`.

## Keys

Run `atelier-mac config show` for the active bindings.

- **Leader menu (`Option+Space`):** opens in the bottom-right corner; type sequences like `w f` (Fill) or `s 3` (Space 3). `Backspace` goes up a level, `Escape` / clicking / switching apps closes it, and other keys are consumed while open.
- **Directions:** Vim keys (`h`, `j`, `k`, `l`, e.g. `w h` or `s shift+l`) and arrow keys have separate bindings—arrows are hidden from the menu unless you bind them yourself.
- **Window list (hold `Cmd+Option`):** shows the current Desktop's numbered windows (Shift allowed for reorder shortcuts).
- **Space list (hold `Option`):** shows the display's numbered Spaces (Desktops, full-screen windows, Split View pairs) in Mission Control order, matching `Option+N` / `Option+Shift+N`. Dismisses when you pick a Space or open the leader.

## Configuration

Atelier starts with built-in bindings and no Quick Apps; `~/.config/atelier/config-next.toml` overrides them (override path with `ATELIER_CONFIG=/path/to/config.toml`).

- **Commands:** `atelier-mac config show` (effective config + validation issues), `atelier-mac config path` (prints the full path, for `$EDITOR "$(atelier-mac config path)"`; Atelier must be running, since it asks the app, which owns its `ATELIER_CONFIG`), `atelier-mac config init` (writes a commented starter if missing; never overwrites), `atelier-mac config reload` (or menu bar / `⌃⌥⌘R`; edits do not apply on save).
- **Syntax:** keys join modifiers with `+`, values are CLI commands, and `unbind` removes a binding. Invalid individual settings are skipped and reported; unparseable files keep the previous config active.
- **Sections:** top-level `theme` (`"light"`, `"dark"`, `"system"`), `[leader]`, `[window-list]`, `[space-list]`, `[keymap.global]`, `[keymap.leader]`, and `[[quick-apps]]`. Run `atelier-mac config init` for a commented starter listing every option, or see `atelier-mac --help`.

```toml
theme = "dark"

[keymap.global]
"ctrl+option+w" = "windows select 1"
"cmd+option+1" = "unbind"

[keymap.leader]
"x" = { menu = "Extras" }
"x n" = "desktops new"

[[quick-apps]]
app = "1Password"
leader = "a p"
shortcut = "ctrl+option+p"
```

## The `mac.*` provider

When it starts, the one running `Atelier.app` connects to the [Atelier server](../docs/architecture.md#topology-and-ownership) on the same Mac, at `server.sock`'s `GET /ws`, and registers the `mac` namespace with `provider.register`. The socket is `~/Library/Application Support/Atelier/server.sock`, or `$ATELIER_SOCKET` when the app is started with it set. The server then lists the `mac` capability and the methods below, and forwards each call to one, from this Mac or a tailnet peer, to the app, which runs it and answers.

**Who can call them.** The app registers only over `server.sock` after checking for API revision 7 and the required access declaration on that connection. Update both builds and restart an older server if Mac commands are unavailable. Local callers and tailnet peers admitted by the server's `tailscale_owner` boundary can call methods with `admitted` access. The server restricts `local_only` actions to its own socket. See [the trust model](../docs/architecture.md#transport--trust).

| Method | Safety | What it does |
| -- | -- | -- |
| `mac.notify` | mutating | Shows a notification: `{"title", "subtitle"?, "body"?}` → `{"delivered", "reason"?}` |
| `mac.app.open` | mutating | Launches an app, or reopens it if it's running, without bringing it forward: exactly one of `{"bundle_id"}` or `{"name"}` → `{"opened", "name", "bundle_id"?}` |
| `mac.space.list` | read_only | The Spaces of the display with the keyboard, as `spaces list` shows them |
| `mac.space.focus` | mutating | Switches Space: exactly one of `{"position"}` or `{"desktop"}` → `{"changed"}` |
| `mac.window.list` | read_only | The current Desktop's numbered windows, as `windows list` shows them |
| `mac.window.focus` | mutating | Focuses a slot, with an optional listed ID guard. Returns `focused` and `changed` |
| `mac.window.cycle`, `move`, `arrange` | mutating | Cycle by direction, reorder by offset or slot, or apply a native arrangement |
| `mac.space.next`, `previous`, `move`, `shift` | mutating | Navigate all Spaces, move between positions, or shift the current Space by offset or to a position |
| `mac.desktop.create`, `delete` | mutating | Make and enter a Desktop or delete the current Desktop by ID on a single display |
| `mac.quick_app.list` | read_only | Configured Quick Apps and their visibility |
| `mac.quick_app.toggle` | mutating | Show or hide a configured app by name, bundle ID or path |
| `mac.config.path`, `show`, `check` | read_only | The running app's path, effective settings and file problems, including its `ATELIER_CONFIG` override |
| `mac.config.init`, `reload` | mutating, local only | Create a starter if missing or load settings, retaining the last good configuration on read failure |

Use `atelier mac space list` for IDs and Mission Control positions. Full-screen and Split View Spaces count toward positions and have no Desktop number. Deleting requires the current Desktop's listed ID. Windows move to the next Desktop, or the preceding one if the last is deleted. A creation result with `switched=false` means a Desktop was made and switching could not be confirmed. Inspect the current list before continuing. Partial creation and a configuration check with problems both print their results and exit 1.

`atelier api describe mac.notify` and the others give the full schemas, and the server checks params against them before forwarding a call. A slot, position or Desktop with nothing in it is `not_found`, and without the Accessibility permission the window and Space methods are `refused`. `mac.app.open` opens by `bundle_id` only an app in the usual app folders (`/Applications`, `/System/Applications`, `~/Applications` and the like) or one already running; any other is `not_found`. `mac.notify` takes a burst of 5, then one every 2 seconds; past that it's `unavailable`.

```sh
atelier -S mini mac window list
atelier -S mini mac window focus slot=2 id=42 --json
atelier -S mini mac app open bundle_id=com.apple.Safari
atelier -S local api call mac.notify '{"title":"Test"}' # on this Mac
atelier -S <mac> api call mac.notify '{"title":"Test"}' # from a peer
atelier -S local status --json                          # "mac" is in capabilities while the app runs
```

When the app starts, macOS asks whether Atelier may send notifications, if it hasn't been answered yet. Until that's allowed, and while notifications for Atelier are off in System Settings, under Notifications, `mac.notify` answers `{"delivered": false, "reason": "…"}` at once rather than failing or waiting for the answer.

The app keeps trying to connect while the server isn't running, half a second after a failure at first and up to every 30 seconds, and reconnects when the server restarts. The server drops `mac.*` and its capability as soon as the connection ends, so they're there only while the app runs. The app logs the link under the `server-link` category of `com.elevenideas.Atelier`:

```sh
log stream --predicate 'subsystem == "com.elevenideas.Atelier" && category == "server-link"'
```

`mac/Sources/AtelierKit/Provider/provider-register.json` is the one copy of the registration: `provider.register`'s params, bundled as a SwiftPM resource of `AtelierKit` and loaded with `Bundle.module`, and registered as-is by the server's tests, so a change to the methods changes both sides' tests. The Xcode project links the `AtelierKit` package product, and Xcode copies a package's resource bundle into the app.

## The fleet in the menu

The menu bar's menu has a **Fleet** item with a summary, such as "1 of 4 online", and a submenu with one item per member of the fleet the Atelier server on this Mac follows (see [Fleet](../docs/architecture.md#fleet)): this Mac first, marked *(this Mac)*, then each peer. Each has its name, a dot for its state (green online, yellow connecting, red unreachable), and its state in a word, with unreachable shown as offline. An online member whose services need a restart, a repair or an update, as its `service.list` says, has an orange dot and *needs attention* after its state; this Mac too, when its own T3 service needs repair, and the mark comes and goes as its `service.versions` events do. Each member's own submenu has its details: its state, OS and architecture, Atelier version, its Rex and T3 versions and channels, what its services need, when a peer was last seen, and why it can't be reached, whole in the tooltip; and **Copy Host Name**. The summary counts this Mac. With no peers a line under this Mac says so; with no members at all the summary and the submenu say why: not connected to the server yet, loading, or unavailable, with the server's reason, when it has no fleet (no Tailscale, or `--fleet=false`). An open menu, its submenus too, follows changes as they come.

Nothing polls. On each connection to `server.sock` the app calls `events.subscribe` with `{"topics": ["fleet.*"]}` and then `fleet.status`, which the server answers from its warm cache, this Mac's snapshot included; from then on only the server's `fleet.peer.*` events change the section.
