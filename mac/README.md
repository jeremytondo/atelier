# Atelier for Mac

Atelier.app gives you keyboard control of windows and Spaces, shortcuts for Quick Apps and a menu bar view of your fleet. Run `atelier` from a terminal to control the same workspace locally or from an authorized peer.

## Install

Use an Apple silicon Mac running macOS 27. For a complete desktop environment, follow [machine setup](../docs/setup.md#on-a-mac-with-atelierapp). For the app alone, install the [Homebrew cask](docs/releases.md#install-update-and-switch).

```sh
brew install --cask jeremytondo/tap/atelier
open -a Atelier
atelier --host @self doctor
```

Allow the Login Item for the bundled server. Open **Setup…** in the menu bar to grant Accessibility and disable automatic Space rearrangement. Atelier uses Mission Control order, so rearranging by recent use can change what a numbered shortcut selects. Allow notifications in System Settings for alerts.

## Keys

- **Leader menu.** Press `Option+Space`, then `w f` to fill a window or `s 3` to select Space 3. Backspace goes up a level and Escape closes the menu. Vim directions and arrow keys have separate bindings.
- **Windows.** Hold `Cmd+Option` to see numbered windows on this Desktop. Press a number to focus that window. Add Shift to reorder the focused window.
- **Spaces.** Hold Option to see Spaces on this display. Press a number to select a Space or add Shift to move the current Space. Use 0 for Space 10. Full-screen and Split View Spaces count toward positions. Only Desktops have Desktop numbers.
- **Password fields.** Use `Control+Option+N` to select Space N when Secure Input would insert a character for `Option+N`.

## Configuration

Use `atelier --host @self mac config init` to write a commented starter if missing. The running app reads `~/.config/atelier/config-next.toml` unless launched with `ATELIER_CONFIG`. Use `atelier --host @self mac config path` to find the active file.

Bindings use native command names. For example, the shortcut for `atelier mac window focus --slot 1` uses `windows select 1`. Use `unbind` to remove a default.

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

Run `atelier --host @self mac config check`, then reload with `Control+Option+Cmd+R` or the menu. Saving alone leaves the current settings active. Check `atelier --host @self mac config show` for effective bindings and skipped settings. An unreadable file leaves the last good configuration in effect.

## The Mac provider

Keep the app open for [Mac commands](../docs/cli.md#atelier-mac). The server can run without it. Check the [available methods](../docs/api.md#mac) and [peer permissions](../docs/architecture.md#transport--trust) before granting access. A tagged VM requires a separate [notification grant](../docs/setup.md#restricted-development-vm).

```sh
atelier --host mini whoami --json
atelier --host mini mac window list --json
```

Replace `mini` with the Mac's name. Use a freshly listed slot and ID together when changing focus. If a command loses its reply or reports partial success, inspect the workspace again before doing anything else.

The **Fleet** menu shows cached status. Use **Copy Host Name** and check that machine directly before acting. For a missing provider, check `atelier --host @self doctor` and [server recovery](../docs/setup.md#server-unavailable). To inspect connection problems, run

```sh
log stream --predicate 'subsystem == "com.elevenideas.Atelier" && category == "server-link"'
```

## Build and check

Use Xcode 26 on Apple silicon. Follow [Mac test precautions](AGENTS.md) before running `mise run mac:build` and `mise run mac:test`. See [release checks](docs/releases.md#checking-a-release-on-a-mac) for installation and signing.

Quit the installed app before starting `mise run mac:dev`. Both builds use the same single-instance lock. The task runs a private local server with a temporary home and prints a command for its socket. The debug app still needs Accessibility and reads your usual configuration unless you set `ATELIER_CONFIG` first. Quit it from the menu to stop the test server.

### Verify window focus on a disposable Desktop

Automated tests cannot verify where keyboard input lands. Use an isolated Mac account, two saved test windows and a disposable Desktop. For remote checks use an authorized test peer and a networked test installation. The development server accepts only local calls.

1. Confirm the host ID and admission on both machines. Focus A, then list windows. Record A and B's slots and IDs. Keep the control terminal off the test Desktop.
2. With B's current values, run `atelier --host "$target" mac window focus --slot "$slot" --id "$id" --json`. Verify keyboard focus visually and in a fresh list. Restore A with its current pair. Repeat from the peer. Stop if the Desktop or mapping changes unexpectedly.
3. Try A's slot with B's ID. Expect refusal and no movement. Confirm the peer cannot initialize local configuration. After an ambiguous result, read state before continuing.
4. With only a test-owned server, stop it by its retained handle. Verify shortcuts and the leader still work. Restore the server and check the same host, a new instance and working Mac commands. Closing the app alone should leave the server reachable.
5. Restore A, close only the test windows and remove the disposable Desktop. Record observed effects and any skipped checks separately from simulated results. Omit personal paths, window titles and logs.
