# Installing and releasing Atelier for Mac

Atelier for Mac is installed with Homebrew from the shared tap [jeremytondo/homebrew-tap](https://github.com/jeremytondo/homebrew-tap), which holds other tools besides. There are two channels. Both need macOS 27 on Apple silicon, install `Atelier.app` with the Go CLI/server and a private signed support executable, and link only `atelier` onto your path.

| Channel | Cask | What it follows | Release tag |
| --- | --- | --- | --- |
| Stable | `atelier` | Versioned releases, which keep their downloads for good | `mac/vX.Y.Z` |
| Development | `atelier@dev` | The newest development build; each one replaces the last | `mac/dev` |

Both are released from this repository (earlier releases up to `v0.0.2` remain in `jeremytondo/atelier-next`; see [Releasing](#releasing) for versioning).

## Install, update, and switch

Install by full name the first time, which also adds the tap:

```sh
brew install --cask jeremytondo/tap/atelier        # or jeremytondo/tap/atelier@dev
```

After that the short names do: `brew upgrade --cask atelier`, `brew uninstall --cask atelier@dev`. Desktop Macs using the cask get `atelier` from the app rather than from mise's `github:` backend (so there is only one `atelier` on `PATH`). After installing or upgrading, run `atelier doctor`; it checks that the command, the installed app, and the running app are the same build, reports the bundled Atelier Core version separately, and checks that the running server matches it. Open Atelier once before using `atelier`; until you confirm the app's first launch, macOS holds the command too.

An installation from a release of `jeremytondo/atelier-next` upgrades like any other: the cask names the same app, and only where it downloads from has changed.

The two channels are the same app in the same place, so only one is installed at a time, and they share its settings, its window lists, its Accessibility permission, and its place in Login Items. To switch, uninstall one and install the other:

```sh
brew uninstall --cask atelier
brew install --cask jeremytondo/tap/atelier@dev
```

Installing, upgrading, switching, and uninstalling all leave `~/.config/atelier/` and the window lists alone. `brew uninstall --zap` removes the window lists and the record of the first launch, and never the configuration.

On an upgrade Homebrew quits a running Atelier, which finishes any command in progress first, and opens the new one afterwards; an Atelier that was closed stays closed. Homebrew's quit needs permission to control Atelier, and says so when it lacks it. Without it the old app keeps running beside the new one until it notices the new build, within a minute, and restarts as it by itself once no command and no server job is running (see [With mise](#with-mise)). `atelier mac restart` does the same at once, while a command is let finish. The cask cannot do it for you, since Homebrew runs a cask's steps without the network, which counts Atelier's socket.

### The server inside the app

The app registers its bundled server as a LaunchAgent when it opens. See [server recovery](../../docs/setup.md#server-unavailable) if an older installation prevents it from loading. `atelier mac restart` returns before the server is back, so wait a few seconds before `atelier doctor`. If an older install left a legacy Tailscale Serve `:8443` mapping, run `atelier server uninstall` before `brew uninstall` while the command is still there.

### Crossing the revision 8 boundary

A revision 7 server cannot report jobs to the current app. An unreadable list keeps the update waiting and prevents an automatic server reload. The menu gives recovery instructions, including after the 15-minute notice. Restart Now cannot override an unreadable list. With a readable list, it can reopen the app while known work continues on the existing server.

Follow [Upgrade a revision 7 server](../../docs/setup.md#upgrade-a-revision-7-server) on the Mac. Once active work is confirmed finished and the new app is installed, use `atelier -S local server restart` for the loaded LaunchAgent. Reopen the updated app if necessary. Check `atelier -S local status --json` for the original host, a new instance and support for revision 8, then check `atelier -S local job list --json` and `atelier -S local doctor`. If the revision already matches, check [private history](../../docs/setup.md#recover-private-job-history).

### With mise

mise's `brew-cask:` backend installs the same casks without Homebrew. This is how the owner's desktop Macs get Atelier: the dotfiles' desktop module lists the cask, and `atelier setup` then removes its own bootstrap copy of `atelier`, so only the app's is on `PATH` (see [Mac setup](../../docs/setup.md#on-a-mac-with-atelierapp)):

```toml
[bootstrap.packages]
"brew-cask:jeremytondo/tap/atelier@dev" = "latest"   # or jeremytondo/tap/atelier
```

It checks the download, installs the app and links `atelier` as Homebrew does, but it skips the cask's `uninstall` stanza, `caveats` and `conflicts_with`. So an upgrade leaves the old app and server running, until the old app notices the new build, within a minute, and restarts as it by itself once no command and no server job is running; the new app then reloads the server once it runs no job. The menu shows the update waiting meanwhile, with Restart Now, and `atelier doctor` passes while it's in progress. `mise prune` won't remove the cask. Name one channel only, since both install `/Applications/Atelier.app`. To read the tap's cask, mise needs Ruby 3, which `apply` installs and `--dry-run` doesn't (observed in mise `v2026.12.4` source).

On an upgrade the previous cask may leave a link to the signed helper. Setup and the first launch of the replacement app clear a direct link in `/opt/homebrew/bin` to that helper. They leave other programs and indirect links alone. The private bundle path `Contents/Helpers/atelier-mac` and signing identifier `com.elevenideas.Atelier.cli` stay fixed so a running older build can verify the replacement and start it with `restart`.

### Checking a release on a Mac

Nothing here can be tested off a Mac, so check a release that changes how Atelier is installed by hand, on the development channel:

1. **Dry runs.** `brew install --cask --dry-run jeremytondo/tap/atelier@dev` and `mise bootstrap packages apply --dry-run` name the new version and change nothing.
2. **Install.** Install with Homebrew and open Atelier. `codesign --verify --deep --strict` and `spctl -a -vv` pass on `/Applications/Atelier.app`. Login Items lists Atelier, `launchctl print gui/$UID/dev.atelier.server` is running with its `path` inside the app, and `~/Library/Logs/Atelier/server.log` grows.
3. **Tailnet.** `atelier server install` writes nothing to `~/Library/LaunchAgents` and leaves `tailscale serve status` without `:8443` (turning off one that pointed at `serve.sock`). `atelier server status` lists the Mac's tailnet addresses on `:8443`, a peer reaches the Mac with `atelier -S <mac> whoami --json` (admission `tailscale_owner`) and `atelier -S <mac> api call mac.notify '{"title":"hi"}'`, the Mac's own `atelier -S <mac> whoami` is refused, and `atelier doctor` passes.
4. **An earlier install.** With a plist from `atelier server install` on a Mac without the app, install the app: it registers nothing, and doctor names the plist. `atelier server install` then `atelier mac restart` leave the server running from the app.
5. **Upgrade with Homebrew while running.** `brew upgrade --cask atelier@dev`: it asks for no password, Atelier reopens, and the server is the new build. The Accessibility permission held.
6. **Upgrade with mise while running.** `mise bootstrap packages apply`, and nothing else. Within a minute Atelier restarts as the new build by itself, and a few seconds later the menu shows the server as the build the app includes, doctor passes, and the Accessibility permission held. Doctor passes throughout, run in a loop, even in the moment between the two apps. With a job running on the server (`atelier api call job.list '{"state":"running"}'`), the menu shows Update Installed with Restart Now, doctor reports the switch in progress, and the restart waits for the job; after the restart, with the job still running, the menu shows the server's reload waiting for it under Update Installed. Quitting Atelier while the restart waits for a command leaves it closed.
7. **Login Items.** Switching Atelier off there stops the server, and Setup and doctor say so.
8. **Uninstall.** `atelier server uninstall`, then `brew uninstall --cask atelier@dev`: launchd has no `dev.atelier.server`, nothing listens on `:8443`, and Login Items no longer lists Atelier.

## Releasing

A release is started by hand from `main` and never by a push, by the `Mac release` workflow, which these tasks dispatch:

```sh
mise run mac:release:dev                        # the development build of main
mise run mac:release:minor                      # the next stable minor version; also patch, major
```

**Release core before stable Mac when the Mac command contract changes.** The app registers all of `mac.*` at once. The bundled CLI derives its commands from the registration embedded in the core tag. Stable planning and local packaging require the newest final core tag to support the app’s schema keywords and access rules, including API revision 8. The method names, access, safety and parameter and result schemas must agree. Dev builds use the core from the same checkout.

The workflow releases `main` as it is on GitHub; nothing local is pushed, and unmerged branches are tested with local builds rather than release credentials. `.github/workflows/mac-release.yml` and the scripts in `mac/scripts` it runs, each with its own header, are the reference for how. What they promise:

- **Independent Mac and core versions.** `Atelier.app` (`Info.plist`), the private helper, and the Homebrew casks stay on the `mac/v*` version line, with `CFBundleVersion` and the cask build number using the monotonic commit count of `main` (`git rev-list --count HEAD`, never switched to `--first-parent`, always computed from full `fetch-depth: 0` history). The bundled `atelier` binary carries its own version on the `core/v*` line, verified against the binary before signing and notarizing. Packaging records that version in `Build.core`, `release.json` and the signed app resource `Contents/Resources/atelier-core-version`. The server reads this resource without starting the CLI or helper. For older apps without it, `service.list` leaves the installed core and restart need unknown.
  - **Stable Mac releases (`mac/vX.Y.Z`)** bundle the newest released `core/vX.Y.Z` (`darwin/arm64`) binary fetched from its GitHub release (matching Linux), verifying that the release is published and complete (`atelier_darwin_arm64.tar.gz` and `checksums.txt` present and SHA-256 verified) and failing loudly instead of falling back, then re-signing the bundled `atelier` with the app's Developer ID identity.
  - **Development Mac releases (`mac/dev`)** compile the bundled `atelier` from `HEAD` and stamp it with the exact `vX.Y.Z` when `HEAD` carries a `core/vX.Y.Z` tag, or `v<next-patch>-dev.<count>+<sha>` (for example `v0.4.2-dev.8+afc9184`) after the highest `core/vX.Y.Z` tag — never with the Mac app's version. Local packaging (`mise run mac:package`) follows the same core-versioning behavior.
- **The signing team is compiled in.** Packaging asks codesign which team the identity signs for (its certificate's OU, not the identity's name), writes it to `Build.team` with the version and core, and checks that the signed app meets the requirement it holds an update to: Developer ID, that team, and `com.elevenideas.Atelier` (the private helper as `com.elevenideas.Atelier.cli`). A running app restarts as a new build under it only when that build meets it too.
- **Independent tag lines and one-time `atelier@dev` transition.** Stable Mac versions come from `mac/vX.Y.Z` tags alone, never from `core/v*`, `os/v*`, or old tags, and a Mac release never triggers a core release. Until the first `mac/v*` tag exists, releases start at `0.3.0` (or `1.0.0` for `major`), ahead of `atelier-next`'s `v0.0.2`. Earlier `atelier@dev` installs used UTC timestamp build numbers (`0.3.0,<timestamp>`). Cut `mac/v0.3.0` (`mise run mac:release:patch` or `minor`) **before** cutting another `mac/dev` release so `atelier@dev` advances to `0.3.1,<commit-count>`, strictly above existing `0.3.0,<timestamp>` installs without `CFBundleVersion` going backwards within `0.3.0` (`release-plan.sh dev` refuses to run while `mac/dev` exists without any `mac/v*` tag).
- The tap changes only after the published download has been fetched back and its checksum matches, and only that channel's cask changes. A failure before then takes back what the run put on GitHub, so what people can install is as it was; stable is the fallback for a bad development build.
- Stable releases are never overwritten. The development channel is one GitHub prerelease, tagged `mac/dev`, holding the newest build alone.
- A Mac release is never marked as the repository's latest release, which the other parts of Atelier share.
- Release titles are `Atelier for Mac Dev 0.3.1-dev.112` for development builds and `Atelier for Mac 0.3.0` for stable versions. Both state the bundled Atelier Core version and include Homebrew install and upgrade instructions: stable releases link to the bundled `core/vX.Y.Z` GitHub release and list only Mac-side PRs since the previous `mac/v*` tag (excluding unreleased core PRs); development releases state the dev core stamp and continue listing Mac and core PRs (excluding `os/`). Until the first stable release here, the list covers the full history.

`mac/scripts/publish.sh … --dry-run` changes nothing and says what a real run would do; it cannot tell whether the tap's token works. `mise run mac:package` makes the signed dev app locally without notarizing, for looking at, and the publisher refuses it; to exercise the stable core fetch and Developer ID re-sign path locally on a Mac before cutting a stable release, run `mac/scripts/package.sh stable 0.0.0 "$(git rev-list --count HEAD)" --skip-notarization`. `mise run mac:release-test` tests the release scripts against disposable history and fake GitHub and tap commands, and `Mac check` runs it too.

The casks are what require macOS 27. The app's own deployment target stays 26.0, the newest that the Xcode on GitHub's `macos-26` runners can build for.

## One-time GitHub setup

Create both deployment environments with a **selected branches: `main`** deployment-branch policy before adding any secrets—the GitHub environment policy (not the workflow's `if:` check) is the security boundary that prevents unmerged branches from reading release credentials:

- **`mac-release`** (used by the `package` job): secrets `ATELIER_DEVELOPER_ID_CERTIFICATE_BASE64` and `ATELIER_DEVELOPER_ID_CERTIFICATE_PASSWORD` (the exported Developer ID Application identity with its private key), secret `ATELIER_APP_STORE_CONNECT_KEY_BASE64` (the App Store Connect API key used for notarization), and variables `ATELIER_APP_STORE_CONNECT_KEY_ID` and `ATELIER_APP_STORE_CONNECT_ISSUER_ID`.
- **`homebrew-tap`** (used by the `publish` job): secret `ATELIER_TAP_TOKEN`, a fine-grained token that may write the contents of `jeremytondo/homebrew-tap` and nothing else.

Tests run in a separate `check` job with no environment and no secrets; only `package` sees the signing credentials, and only `publish` may write releases or push to the tap.
