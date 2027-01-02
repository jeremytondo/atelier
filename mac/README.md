# Atelier for Mac

Atelier.app bundles the `atelier` CLI/server, provides keyboard control of windows and Spaces, and shows the fleet in the menu bar (Apple silicon, macOS 27).

## Install and channels

For full Mac setup, see the [root README](../README.md#setup). Choose one channel and one installer per Mac (`jeremytondo/tap/atelier` for stable `mac/v*`, `jeremytondo/tap/atelier@dev` for `mac/dev`):

```sh
brew install --cask jeremytondo/tap/atelier
open -a Atelier
atelier doctor
```

Switch channels with `brew uninstall --cask atelier && brew install --cask jeremytondo/tap/atelier@dev` (reverse to switch back; `--zap` also clears window lists). For mise-managed installs, set `"brew-cask:jeremytondo/tap/atelier@dev" = "latest"` (omit `@dev` for stable) under `[bootstrap.packages]` — mise skips Homebrew's conflict checks, so keep only one entry.

Allow the Login Item for the bundled server, then open **Setup…** to grant full access under **System & App Protection Override** (**Accessibility** before macOS 27.3) and disable automatic Space rearrangement (Atelier uses Mission Control order). If an upgrade finished while running, use **Update Installed** in the menu or reopen a closed app.

## Keys

- **Leader:** `Option+Space` (e.g. `w f` fill window, `s 3` Space 3; Backspace goes up, Escape closes).
- **Windows:** Hold `Cmd+Option` + number to focus; add `Shift` to reorder.
- **Spaces:** Hold `Option` + number (`0` = Space 10) to select; add `Shift` to move. Use `Control+Option+N` in password fields when Secure Input blocks `Option+N`.
- **Config:** Run `atelier mac config init` for a commented starter (`~/.config/atelier/config-next.toml`, override with `ATELIER_CONFIG`), check with `atelier mac config check`, and reload with `Control+Option+Cmd+R`.

### Leader shortcuts

Add these bindings to `[keymap.leader]` and reload. Press `⌥ Space → c` to see **Communications**, then `e` for Email or `c` for Calendar. You can also type straight through.

```toml
[keymap.leader]
"c" = { menu = "Communications" }
"c e" = { app = "Mail", label = "Email" }
"c c" = { app = "Calendar" }
"d" = { menu = "Development" }
"d t" = { app = "Terminal" }
"a s" = "setup"
```

Use an app name or bundle ID such as `com.apple.mail`. The shortcut focuses or launches the app even without setup or an assigned Desktop. To nest a group, add another key, for example `"c w" = { menu = "Work" }`, then bind `"c w n" = "spaces next"`. Only an explicit setup action like `a s` runs workspace setup.

The default reload shortcut moved from `c r` to `a r` under **Atelier**. Add `"c r" = "config reload"` to keep the old shortcut. Uppercase letters in leader sequences now imply Shift. Change older `"C"` bindings to `"c"` for an unshifted press. Use either `"C"` or `"shift+c"` for Shift+C, since they bind the same key.

## Diagnostics and development

- Inspect app↔server connection logs: `log stream --predicate 'subsystem == "com.elevenideas.Atelier" && category == "server-link"'`
- Quit the installed app before running `mise run mac:dev` (both builds share the single-instance lock; `mac:dev` runs a private local-only server and reads your usual config unless `ATELIER_CONFIG` is set). Follow [Mac test precautions](AGENTS.md).
- **Release Core first when changing the Mac command contract.** Stable Mac packages bundle the latest published Apple silicon Core release; dev packages build Core from the same checkout.
