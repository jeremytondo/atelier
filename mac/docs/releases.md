# Installing and releasing Atelier for Mac

Both channels require macOS 27 on Apple silicon. They share one app, configuration and permissions. Choose one channel and one installer per Mac.

| Channel | Homebrew cask | Release |
| --- | --- | --- |
| Stable | `jeremytondo/tap/atelier` | Versioned `mac/vX.Y.Z` |
| Development | `jeremytondo/tap/atelier@dev` | Latest `mac/dev` prerelease |

## Install, update, and switch

For Homebrew, follow [installation](../README.md#install) and upgrade with `brew upgrade --cask atelier` or `brew upgrade --cask atelier@dev`. Open the app once to approve its first launch before using the bundled CLI.

To switch from stable to development, run

```sh
brew uninstall --cask atelier
brew install --cask jeremytondo/tap/atelier@dev
```

Reverse the casks to switch back. Normal removal preserves configuration and window lists. Homebrew's `--zap` also clears window lists and the first-launch record.

Homebrew may request permission to quit the app during an upgrade. A closed app stays closed. If the old build is still running, check **Update Installed** in the menu. The app waits for active work before switching builds. An unreadable job list blocks automatic restart. Follow [server recovery](../../docs/setup.md#server-unavailable) before restarting the service manually.

### With mise

[Desktop setup](../../docs/setup.md#on-a-mac-with-atelierapp) uses mise to install the same cask without Homebrew. Select one entry in the desktop configuration. For stable, omit `@dev`.

```toml
[bootstrap.packages]
"brew-cask:jeremytondo/tap/atelier@dev" = "latest"
```

Use [Atelier update](../../docs/setup.md#update-atelier) for a managed installation. When switching channels, replace the existing entry and apply the bootstrap packages. Both casks install `/Applications/Atelier.app`. Mise skips Homebrew's conflict checks and uninstall steps. Check the chosen channel before applying. Pruning mise tools alone leaves the cask installed.

After any upgrade, run `atelier --host @self doctor` and `atelier --host @self version --json`. Compare the installed and running app and the server with the app's bundled Core. App and Core versions are independent. Allow active jobs to finish, then recheck any pending switch.

## Checking a release on a Mac

Use a disposable Mac account and the development channel. Follow [test precautions](../AGENTS.md). Run `mise run mac:release-test` for release logic with fake publishing commands. Separately record what you actually verified on a signed installation.

1. Preview each installer with `brew install --cask --dry-run jeremytondo/tap/atelier@dev` or `mise bootstrap packages apply --dry-run`. Test them on separate clean installations.
2. Check `codesign --verify --deep --strict /Applications/Atelier.app` and `spctl -a -vv /Applications/Atelier.app`. Verify the expected signing team and identifiers of the app, Core and private helper. Only `atelier` should be on PATH.
3. Open the app and verify Login Items and `launchctl print gui/$UID/dev.atelier.server`. The server path should be inside the bundle. Check local and peer [admission](../../docs/setup.md#verify-the-installation), a test notification and refusal of a call through the Mac's own tailnet address.
4. Upgrade while running. Confirm that an active job delays the switch, the replacement opens once, Accessibility still works and the running server matches the new bundled Core. Repeat with the app closed and confirm it stays closed.
5. On the disposable installation, check that disabling the Login Item stops the server. Before removing the cask, run `atelier --host @self server uninstall` for any legacy service. Check for a leftover LaunchAgent, listener or Login Item.

## Releasing

Only dispatch the [Mac release workflow](../../.github/workflows/mac-release.yml) explicitly from `main`. It releases the remote commit. Check full history and tags before using [release planning](../scripts/release-plan.sh). The build number depends on the commit count including merged branches.

**Release Core first when changing the Mac command contract.** Stable packages use the latest published final Core for Apple silicon. Its embedded registration must agree with the app's method names, access rules, safety labels and schemas. Development packages build Core from the same checkout. Verify both version lines.

- For local testing, `mise run mac:package` builds a signed development app without notarizing or publishing it. To test the stable Core download and signing path locally, run `mac/scripts/package.sh stable 0.0.0 "$(git rev-list --count HEAD)" --skip-notarization` from the repository root.
- When ready to publish, use `mise run mac:release:dev` for development or the appropriate `mac:release:patch`, `mac:release:minor` or `mac:release:major` task for stable. Never move stable tags.
- Check the published archive checksum and the corresponding [tap](https://github.com/jeremytondo/homebrew-tap) cask. If publication fails, inspect the release and tap before retrying. A dry run cannot confirm tap credentials. Use the stable channel to recover from a broken dev build.

## One-time GitHub setup

Before adding secrets, restrict both deployment environments to **Selected branches → `main`**. This policy prevents unmerged branches from accessing release credentials. A workflow condition alone cannot enforce that restriction.

- **`mac-release`** supplies the `package` job with secrets `ATELIER_DEVELOPER_ID_CERTIFICATE_BASE64` and `ATELIER_DEVELOPER_ID_CERTIFICATE_PASSWORD` (the exported Developer ID Application identity with its private key), secret `ATELIER_APP_STORE_CONNECT_KEY_BASE64` (the App Store Connect API key used for notarization), and variables `ATELIER_APP_STORE_CONNECT_KEY_ID` and `ATELIER_APP_STORE_CONNECT_ISSUER_ID`.
- **`homebrew-tap`** supplies the `publish` job with secret `ATELIER_TAP_TOKEN`, a fine-grained token that may write the contents of `jeremytondo/homebrew-tap` and nothing else.

Keep the `check` job free of release credentials. Only `package` sees signing credentials. Only `publish` may write releases or push to the tap.
