# Installing and releasing Atelier for Mac

Atelier for Mac is installed with Homebrew from the shared tap [jeremytondo/homebrew-tap](https://github.com/jeremytondo/homebrew-tap), which holds other tools besides. There are two channels. Both need macOS 27 on Apple silicon, install `Atelier.app` with the `atelier-mac` command inside it, and link the command onto your path.

| Channel | Cask | What it follows | Release tag |
| --- | --- | --- | --- |
| Stable | `atelier` | Versioned releases, which keep their downloads for good | `mac/vX.Y.Z` |
| Development | `atelier@dev` | The newest development build; each one replaces the last | `mac/dev` |

Both are released from this repository. Up to `v0.0.2` they were released from `jeremytondo/atelier-next`, and its releases stay where they are; the version chain continues here from there.

## Install, update, and switch

Install by full name the first time, which also adds the tap:

```sh
brew install --cask jeremytondo/tap/atelier        # or jeremytondo/tap/atelier@dev
```

After that the short names do: `brew upgrade --cask atelier`, `brew uninstall --cask atelier@dev`. After installing or upgrading, run `atelier-mac doctor`; it checks that the command, the installed app, and the running app are the same build. Open Atelier once before using `atelier-mac`; until you confirm the app's first launch, macOS holds the command too.

An installation from a release of `jeremytondo/atelier-next` upgrades like any other: the cask names the same app, and only where it downloads from has changed.

The two channels are the same app in the same place, so only one is installed at a time, and they share its settings, its window lists, its Accessibility permission, and its place in Login Items. To switch, uninstall one and install the other:

```sh
brew uninstall --cask atelier
brew install --cask jeremytondo/tap/atelier@dev
```

Installing, upgrading, switching, and uninstalling all leave `~/.config/atelier/` and the window lists alone. `brew uninstall --zap` removes the window lists and the record of the first launch, and never the configuration.

On an upgrade Homebrew quits a running Atelier, which finishes any command in progress first, and opens the new one afterwards; an Atelier that was closed stays closed. Homebrew's quit needs permission to control Atelier, and says so when it lacks it. The old app then keeps running beside the new command: `atelier-mac doctor` reports the older build still running, and `atelier-mac restart` replaces it with the installed one. The cask cannot do that for you, since Homebrew runs a cask's steps without the network, which counts Atelier's socket.

## Releasing

A release is started by hand and never by a push, by the `Mac release` workflow, which these tasks dispatch:

```sh
mise run mac:release:dev                        # the development build of main
mise run mac:release:dev --ref my-branch        # a pushed branch other than main
mise run mac:release:minor                      # the next stable minor version; also patch, major
```

It releases the branch as it is on GitHub; nothing local is pushed. `.github/workflows/mac-release.yml` and the scripts in `mac/scripts` it runs, each with its own header, are the reference for how. What they promise:

- The app, the command inside it, and the release's metadata name the same build, or nothing is produced. A development build's number is the UTC time, so it always advances, which is how Homebrew sees an upgrade.
- Stable versions come from the `mac/vX.Y.Z` tags alone, never from the core's, Linux's, or the old image's. Until the first one, they continue from `v0.0.2`, the last version released from `jeremytondo/atelier-next`, so the first stable release from here is `mac/v0.0.3` or later.
- The tap changes only after the published download has been fetched back and its checksum matches, and only that channel's cask changes. A failure before then takes back what the run put on GitHub, so what people can install is as it was; stable is the fallback for a bad development build.
- Stable releases are never overwritten. The development channel is one GitHub prerelease, tagged `mac/dev`, holding the newest build alone.
- A Mac release is never marked as the repository's latest release, which the other parts of Atelier share.
- Release titles are `Atelier for Mac Dev 0.0.3-dev.20261204120000` for development builds and `Atelier for Mac 0.0.3` for stable versions. Each release includes Homebrew install and upgrade instructions and a list of the PRs since the latest stable Mac version that changed `mac/`, so the core's and Linux's PRs stay out. Until the first stable release here, the list covers the full history.

`mac/scripts/publish.sh … --dry-run` changes nothing and says what a real run would do; it cannot tell whether the tap's token works. `mise run mac:package` makes the signed app locally without notarizing, for looking at, and the publisher refuses it. `mise run mac:release-test` tests the release scripts against disposable history and fake GitHub and tap commands, and `Mac check` runs it too.

The casks are what require macOS 27. The app's own deployment target stays 26.0, the newest that the Xcode on GitHub's `macos-26` runners can build for.

## One-time GitHub setup

The `mac-release` environment of this repository holds the secrets `ATELIER_DEVELOPER_ID_CERTIFICATE_BASE64` and `ATELIER_DEVELOPER_ID_CERTIFICATE_PASSWORD` (the exported Developer ID Application identity with its private key), `ATELIER_APP_STORE_CONNECT_KEY_BASE64` (the App Store Connect API key used for notarization), and the variables `ATELIER_APP_STORE_CONNECT_KEY_ID` and `ATELIER_APP_STORE_CONNECT_ISSUER_ID`. The repository secret `ATELIER_TAP_TOKEN` is a fine-grained token that may write the contents of the tap and nothing else. Only the job that signs sees the signing credentials, and only the job that publishes may write releases.
