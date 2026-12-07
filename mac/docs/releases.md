# Installing and releasing Atelier for Mac

Atelier for Mac is installed with Homebrew from the shared tap [jeremytondo/homebrew-tap](https://github.com/jeremytondo/homebrew-tap), which holds other tools besides. There are two channels. Both need macOS 27 on Apple silicon, install `Atelier.app` with both `atelier-mac` and the Go `atelier` CLI/server bundled inside it, and link both commands onto your path.

| Channel | Cask | What it follows | Release tag |
| --- | --- | --- | --- |
| Stable | `atelier` | Versioned releases, which keep their downloads for good | `mac/vX.Y.Z` |
| Development | `atelier@dev` | The newest development build; each one replaces the last | `mac/dev` |

Both are released from this repository. Up to `v0.0.2` they were released from `jeremytondo/atelier-next`, and its releases stay where they are; releases from here start at `0.3.0` so Homebrew sees an upgrade and the bundled `atelier` aligns ahead of `core/v0.2.1`.

## Install, update, and switch

Install by full name the first time, which also adds the tap:

```sh
brew install --cask jeremytondo/tap/atelier        # or jeremytondo/tap/atelier@dev
```

After that the short names do: `brew upgrade --cask atelier`, `brew uninstall --cask atelier@dev`. Desktop Macs using the cask get `atelier` from Homebrew rather than mise (so there is only one `atelier` on `PATH`). After installing or upgrading, run `atelier-mac doctor`; it checks that the command, the installed app, and the running app are the same build. Open Atelier once before using `atelier-mac`; until you confirm the app's first launch, macOS holds the command too.

An installation from a release of `jeremytondo/atelier-next` upgrades like any other: the cask names the same app, and only where it downloads from has changed.

The two channels are the same app in the same place, so only one is installed at a time, and they share its settings, its window lists, its Accessibility permission, and its place in Login Items. To switch, uninstall one and install the other:

```sh
brew uninstall --cask atelier
brew install --cask jeremytondo/tap/atelier@dev
```

Installing, upgrading, switching, and uninstalling all leave `~/.config/atelier/` and the window lists alone. `brew uninstall --zap` removes the window lists and the record of the first launch, and never the configuration.

On an upgrade Homebrew quits a running Atelier, which finishes any command in progress first, and opens the new one afterwards; an Atelier that was closed stays closed. Homebrew's quit needs permission to control Atelier, and says so when it lacks it. The old app then keeps running beside the new command: `atelier-mac doctor` reports the older build still running, and `atelier-mac restart` replaces it with the installed one. The cask cannot do that for you, since Homebrew runs a cask's steps without the network, which counts Atelier's socket.

### The server inside the app

The installed app runs this Mac's [Atelier server](../../docs/operations.md#on-a-mac-with-atelierapp) from its own `Contents/Helpers/atelier`, through a LaunchAgent it carries, `dev.atelier.server`, which it asks macOS for each time it opens. It shows under Atelier in Login Items; switched off there, the server stops and Atelier leaves it off. Its log is `~/Library/Logs/Atelier/server.log`. `atelier server install`, run once, only points Tailscale Serve at it.

Before quitting Atelier, on an upgrade and on uninstall alike, the cask's `uninstall launchctl:` takes the server out of launchd, so an old server never outlives its app. It also deletes `~/Library/LaunchAgents/dev.atelier.server.plist`, which is where an earlier `atelier server install` put its own agent. That ends that conflict in the app's favour. Homebrew reopens an Atelier it quit, and the new app has its agent loaded again. When Atelier was closed, the server stays down until Atelier is next opened, or the next login. Homebrew also looks for a system-wide service of that name, which Atelier never installs. When it finds none it skips that pass and asks for no password.

To remove Atelier and its Serve mapping both, run `atelier server uninstall` before `brew uninstall`, while the command is still there.

### With mise

mise's `brew-cask:` backend installs the same casks without Homebrew, from the global config:

```toml
[bootstrap.packages]
"brew-cask:jeremytondo/tap/atelier@dev" = "latest"   # or jeremytondo/tap/atelier
```

Read against mise's source (`v2026.12.4`), it checks the download's sha256, removes the quarantine, swaps the app into `/Applications` in one step, and links `atelier-mac` and `atelier` into `/opt/homebrew/bin`, as Homebrew does. To read a tap's cask it needs Ruby 3: `apply` installs one, `--dry-run` does not. It ignores the cask's `depends_on macos:`, `caveats`, and `uninstall`, and its `conflicts_with` never matches a tap's full name. So:

- An upgrade neither quits Atelier nor stops its server. Both keep running the old build until `atelier-mac restart`. The new Atelier then finds the server another build and restarts it from the new app, once. Until then `atelier-mac doctor` reports both as older builds.
- mise warns that macOS may drop privacy permissions when it replaces an app. Atelier's are tied to its signature, which a release keeps, so they should stay. The checklist below confirms it.
- Plain `mise prune` leaves Atelier installed, because mise cannot run an `uninstall` stanza, and `prune --force` removes the app without one. Before removing it that way, run `atelier server uninstall` and quit Atelier. Then run `launchctl bootout gui/$UID/dev.atelier.server`.
- Name one channel only. Both install `/Applications/Atelier.app`, and mise will not stop the second from replacing the first.

### Checking a release on a Mac

None of this can be tested off a Mac, so check a release that changes how Atelier is installed by hand on one, with the development channel:

1. **Dry runs.** `brew install --cask --dry-run jeremytondo/tap/atelier@dev` and, with the entry above, `mise bootstrap packages apply --dry-run` name the expected version and change nothing.
2. **Install.** Install with Homebrew and open Atelier.
   - `codesign --verify --deep --strict /Applications/Atelier.app` and `spctl -a -vv /Applications/Atelier.app` pass.
   - Login Items lists Atelier.
   - `launchctl print gui/$UID/dev.atelier.server` is running, with its `path` inside the app.
   - `atelier server status` says the app runs it, and `~/Library/Logs/Atelier/server.log` grows.
3. **Serve.** `atelier server install` writes nothing to `~/Library/LaunchAgents` and sets up Serve on `:8443`. `atelier -H <this Mac> status` answers from a peer, and `atelier-mac doctor` passes.
4. **Login Items.** Switch Atelier off in Login Items. The server stops, and both the Setup window and `atelier-mac doctor` say so. Switch it back on.
5. **An earlier install.** On a Mac that ran `atelier server install` before it had the app, `atelier server status` and `atelier-mac doctor` report the conflict, and the app registers nothing. `atelier server uninstall --no-serve` and `atelier-mac restart` end it, and the server then runs from the app.
6. **Upgrade with Homebrew while running.** Run `brew upgrade --cask atelier@dev` with Atelier and the server running.
   - Atelier reopens, and the server has a new pid.
   - `atelier-mac doctor` finds the app, `atelier-mac`, and the server all the new build.
   - The Accessibility permission held: the leader menu works, and the Setup window does not open.
7. **Upgrade with Homebrew while closed.** Quit Atelier and upgrade. The server stays down until Atelier is opened, then runs the new build.
8. **Upgrade with mise while running.** Release again and run `mise bootstrap packages apply`.
   - `atelier-mac doctor` reports the old builds.
   - `atelier-mac restart` brings the new app up, and it restarts the server once. `atelier-mac doctor` then passes.
   - The Accessibility permission held.
9. **Uninstall.** Run `atelier server uninstall`, then `brew uninstall --cask atelier@dev`. `launchctl print gui/$UID/dev.atelier.server` finds nothing, `tailscale serve status` no longer lists `:8443`, and Login Items no longer lists Atelier.

## Releasing

A release is started by hand from `main` and never by a push, by the `Mac release` workflow, which these tasks dispatch:

```sh
mise run mac:release:dev                        # the development build of main
mise run mac:release:minor                      # the next stable minor version; also patch, major
```

It releases `main` as it is on GitHub; nothing local is pushed, and unmerged branches are tested with local builds rather than release credentials. `.github/workflows/mac-release.yml` and the scripts in `mac/scripts` it runs, each with its own header, are the reference for how. What they promise:

- The app, `atelier-mac`, the bundled `atelier` binary, and the release's metadata name the same build, or nothing is produced. A development build's number is the UTC time, so it always advances, which is how Homebrew sees an upgrade.
- Stable versions come from the `mac/vX.Y.Z` tags alone, never from the core's, OS's, or old tags. Until the first `mac/v*` tag exists, releases start at `0.3.0` (or `1.0.0` for `major`), ahead of both `atelier-next`'s `v0.0.2` and `core/v0.2.1`.
- The tap changes only after the published download has been fetched back and its checksum matches, and only that channel's cask changes. A failure before then takes back what the run put on GitHub, so what people can install is as it was; stable is the fallback for a bad development build.
- Stable releases are never overwritten. The development channel is one GitHub prerelease, tagged `mac/dev`, holding the newest build alone.
- A Mac release is never marked as the repository's latest release, which the other parts of Atelier share.
- Release titles are `Atelier for Mac Dev 0.3.0-dev.20261204120000` for development builds and `Atelier for Mac 0.3.0` for stable versions. Each release includes Homebrew install and upgrade instructions and a list of the PRs since the latest stable Mac version that changed the Mac app or the bundled core (excluding `os/`). Until the first stable release here, the list covers the full history.

`mac/scripts/publish.sh … --dry-run` changes nothing and says what a real run would do; it cannot tell whether the tap's token works. `mise run mac:package` makes the signed app locally without notarizing, for looking at, and the publisher refuses it. `mise run mac:release-test` tests the release scripts against disposable history and fake GitHub and tap commands, and `Mac check` runs it too.

The casks are what require macOS 27. The app's own deployment target stays 26.0, the newest that the Xcode on GitHub's `macos-26` runners can build for.

## One-time GitHub setup

Create both deployment environments with a **selected branches: `main`** deployment-branch policy before adding any secrets—the GitHub environment policy (not the workflow's `if:` check) is the security boundary that prevents unmerged branches from reading release credentials:

- **`mac-release`** (used by the `package` job): secrets `ATELIER_DEVELOPER_ID_CERTIFICATE_BASE64` and `ATELIER_DEVELOPER_ID_CERTIFICATE_PASSWORD` (the exported Developer ID Application identity with its private key), secret `ATELIER_APP_STORE_CONNECT_KEY_BASE64` (the App Store Connect API key used for notarization), and variables `ATELIER_APP_STORE_CONNECT_KEY_ID` and `ATELIER_APP_STORE_CONNECT_ISSUER_ID`.
- **`homebrew-tap`** (used by the `publish` job): secret `ATELIER_TAP_TOKEN`, a fine-grained token that may write the contents of `jeremytondo/homebrew-tap` and nothing else.

Tests run in a separate `check` job with no environment and no secrets; only `package` sees the signing credentials, and only `publish` may write releases or push to the tap.
