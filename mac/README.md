# Atelier for Mac

`Atelier.app` is Atelier's native Mac app: a keyboard-driven workspace for macOS with Desktops, ordered window lists, Quick Apps, and a leader menu. It is one native Mac app and an `atelier-mac` command. While it runs, it also offers the Mac's native actions to the rest of Atelier as the `mac.*` methods of the Atelier server on the same Mac; see [The `mac.*` provider](#the-mac-provider).

It came here from its own repository, `jeremytondo/atelier-next`, which still holds its history and its releases up to `v0.0.2`. It is built, released, and installed from here now.

## Install

Atelier needs macOS 27 on Apple silicon. `brew install --cask jeremytondo/tap/atelier` installs the stable app with both `atelier-mac` and the bundled `atelier` CLI/server on your path, and `jeremytondo/tap/atelier@dev` the newest development build instead; afterwards `atelier-mac doctor` checks the installation. [Installing and releasing](docs/releases.md) covers updating, switching channels, and how a release is made: the `Mac release` workflow, dispatched by `mise run mac:release:dev` and `mac:release:patch|minor|major`, publishes to this repository under `mac/dev` and `mac/vX.Y.Z` and updates the tap. Coming from the Hammerspoon version is covered in `docs/releases.md` of `jeremytondo/atelier-next`.

The installed app runs the [Atelier server](../docs/operations.md#on-a-mac-with-atelierapp) on this Mac from inside itself: a LaunchAgent it carries, `dev.atelier.server`, runs its own `Contents/Helpers/atelier`, and the app registers it with `SMAppService` whenever it opens, so the server starts at every login, shows under Atelier in Login Items, and is replaced with the app on every upgrade. To reach it from your other machines, run `atelier server install` once; on a Mac with the app it only points Tailscale Serve at the server, which Tailscale may ask you to allow. The development app built in `mac/.build` carries neither the `atelier` nor the agent, and leaves the server to whatever runs it. `atelier-mac doctor` checks that the server runs, is the app's build, and is on the tailnet, and the app's Setup window shows how its agent stands.

Atelier goes by the order of your Spaces, so turn off "Automatically rearrange Spaces based on most recent use" in System Settings, under Desktop & Dock. Left on, macOS moves a Space whenever one of its windows comes forward.

## The Hammerspoon version

Atelier previously ran on Hammerspoon 2. That version is kept in two tags of `jeremytondo/atelier-next`, not in this tree:

- `hammerspoon-final`: the complete version. Its `api/`, `defaults/`, and `tests/` describe the behaviour the native app must match, and its README lists the manual trial.
- `hammerspoon-companion`: the above plus the `Atelier.app` Xcode project and the Spotlight action.

Read behaviour and pull individual files from those tags. Do not restore either tree wholesale; the shapes belong to the old design.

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

`atelier-mac doctor` checks the installation and changes nothing; it works with no app running and exits with 1 when something is wrong. Besides the builds, the permission, and the configuration, it asks the installed app's own `atelier` (`atelier server status --json` and `atelier status --json`, which only look) whether the server runs, is the installed app's build, is the one launchd runs, has no competing LaunchAgent, and is on the tailnet. `atelier-mac quit` and `atelier-mac restart` end and restart the app once any command in progress is done. `atelier-mac doctor --help` and the others say the rest.

### How the code is laid out

Each layer knows only the one below it: `App`, then `UI`, then `AtelierKit`, then `MacOS`. `AtelierKit` is everything Atelier knows and does, with nothing visible; `UI` is what appears on screen. Shortcuts, the leader menu, the `atelier-mac` command and the `mac.*` methods all run the same `AtelierKit` commands. Only `MacOS` touches Accessibility or private macOS calls, and its workarounds stay inside it. `Client` is what `atelier-mac` and the app's own socket agree on. `ServerLink` is the app's WebSocket to the Atelier server, with no knowledge of what it offers. Tests use Swift Testing and small hand-written fakes, such as `FakeMac`.

Test window and Space changes only on disposable Desktops and saved test windows, never on your own; unit tests don't establish that macOS changed focus or Spaces. Never kill an app by name or pattern, only a process you started.

## Keys

The built-in shortcuts are the ones `atelier-mac config show` lists. Option+Space opens the leader menu in the bottom-right corner of the screen: type a sequence such as `w f` for Fill or `s 3` for Space 3, Backspace goes up a level, Escape leaves, and a click or a switch of apps leaves too and lands where it was aimed. Directions are `h`, `j`, `k`, and `l`, as in Vim: `w h` puts the window on the left half and `s shift+l` moves the Space one place right. The arrow keys do the same without a row in the menu; they are bindings of their own, so changing or unbinding `w h` leaves `w left` alone, and an arrow you bind yourself gets its row. Every other key is consumed while the menu is open, so a typo never reaches the app. Holding Cmd+Option shows the current Desktop's numbered windows in the same corner, with Shift allowed for the reorder shortcuts. Holding Option for a moment shows the display's numbered Spaces there: Desktops, full-screen windows, and Split View pairs in Mission Control order, so the numbers are the ones Option+2 goes to and Option+Shift+2 moves the current Space to. Choosing a Space or opening the leader puts the list away until Option is released and held again.

## Configuration

Atelier runs with built-in keys and no Quick Apps. `~/.config/atelier/config-next.toml` overrides them (the name is temporary, while `config.toml` may still hold a file in an earlier draft format): `atelier-mac config show` prints what is in effect, `atelier-mac config open` opens the file (writing a commented starting point if there is none), and `atelier-mac config reload`, the menu bar, or ⌃⌥⌘R applies your edits; nothing applies on save. A key is modifiers and a key joined by `+`, a value is a command as the terminal takes it, and `unbind` removes a key. `theme`, at the top of the file, is `"light"`, `"dark"`, or `"system"` (the default, which follows macOS) and applies to everything Atelier shows; `[leader]` sets the leader key, the delay before its menu appears, and the inactivity timeout (or `false`); `[window-list]` sets the modifiers that show the window list; `[space-list]` sets the modifiers that show the list of Spaces, the delay before it appears, and `enabled = false` to never show it, none of which changes a shortcut. A setting with a problem is left out and listed by `config show` and the menu bar until it is fixed; a file that cannot be parsed is refused whole, and the previous configuration stays in effect. To try a configuration without touching your own, start the app with `ATELIER_CONFIG=/path/to/config.toml` in its environment.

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

When it starts, the one running `Atelier.app` connects to the [Atelier server](../docs/operations.md) on the same Mac, at `server.sock`'s `GET /ws`, and registers the `mac` namespace with `provider.register`. The socket is `~/Library/Application Support/Atelier/server.sock`, or `$ATELIER_SOCKET` when the app is started with it set. The server then lists the `mac` capability and the methods below, and forwards each call to one, from this Mac or a tailnet peer, to the app, which runs it and answers.

**Who can call them.** Any device the tailnet's owner admits, over `serve.sock` too; see [the trust model](../docs/architecture.md#wire-examples).

| Method | Safety | What it does |
| -- | -- | -- |
| `mac.notify` | mutating | Shows a notification: `{"title", "subtitle"?, "body"?}` → `{"delivered", "reason"?}` |
| `mac.app.open` | mutating | Launches an app, or reopens it if it's running, without bringing it forward: exactly one of `{"bundle_id"}` or `{"name"}` → `{"opened", "name", "bundle_id"?}` |
| `mac.space.list` | read_only | The Spaces of the display with the keyboard, as `spaces list` shows them |
| `mac.space.focus` | mutating | Switches Space: exactly one of `{"position"}` or `{"desktop"}` → `{"changed"}` |
| `mac.window.list` | read_only | The current Desktop's numbered windows, as `windows list` shows them |
| `mac.window.focus` | mutating | Focuses the window in a slot: `{"slot"}` → `{"focused"}` |

`atelier api describe mac.notify` and the others give the full schemas, and the server checks params against them before forwarding a call. A slot, position or Desktop with nothing in it is `not_found`, and without the Accessibility permission the window and Space methods are `refused`. `mac.app.open` opens by `bundle_id` only an app in the usual app folders (`/Applications`, `/System/Applications`, `~/Applications` and the like) or one already running; any other is `not_found`. `mac.notify` takes a burst of 5, then one every 2 seconds; past that it's `unavailable`.

```sh
atelier api call mac.notify '{"title":"Test"}'          # on this Mac
atelier -H <mac> api call mac.notify '{"title":"Test"}' # from a peer
atelier status --json                                   # "mac" is in capabilities while the app runs
```

When the app starts, macOS asks whether Atelier may send notifications, if it hasn't been answered yet. Until that's allowed, and while notifications for Atelier are off in System Settings, under Notifications, `mac.notify` answers `{"delivered": false, "reason": "…"}` at once rather than failing or waiting for the answer.

The app keeps trying to connect while the server isn't running, half a second after a failure at first and up to every 30 seconds, and reconnects when the server restarts. The server drops `mac.*` and its capability as soon as the connection ends, so they're there only while the app runs. The app logs the link under the `server-link` category of `com.elevenideas.Atelier`:

```sh
log stream --predicate 'subsystem == "com.elevenideas.Atelier" && category == "server-link"'
```

`mac/Sources/AtelierKit/Provider/provider-register.json` is the one copy of the registration: `provider.register`'s params, bundled as a SwiftPM resource of `AtelierKit` and loaded with `Bundle.module`, and registered as-is by the server's tests, so a change to the methods changes both sides' tests. The Xcode project links the `AtelierKit` package product, and Xcode copies a package's resource bundle into the app.

## The fleet in the menu

The menu bar's menu has a **Fleet** item with a summary, such as "1 of 4 online", and a submenu with one item per peer the Atelier server on this Mac follows (see [Fleet](../docs/operations.md#fleet)): its name, a dot for its state (green online, yellow connecting, red unreachable), and its state in a word, with unreachable shown as offline. Each peer's own submenu has its details: its state, OS and architecture, Atelier version, when it was last seen, and why it can't be reached, whole in the tooltip; and **Copy Host Name**. With no peers the summary and the submenu say why: not connected to the server yet, loading, no peers, or unavailable, with the server's reason, when it has no fleet (no Tailscale, or `--fleet=false`). An open menu, its submenus too, follows changes as they come.

Nothing polls. On each connection to `server.sock` the app calls `events.subscribe` with `{"topics": ["fleet.*"]}` and then `fleet.status`, which the server answers from its warm cache; from then on only the server's `fleet.peer.*` events change the section.
