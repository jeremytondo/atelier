# Prepare a Mac test host

These are **operator steps**. Atelier validates a local clone. Image acquisition, preparation, publication, rollback and interrupted-run recovery are manual.

## Host and capacity

Use an explicitly approved Apple silicon Mac with virtualization available. Once the shared desktop or workstation tools have synced, check `mise dot conflicts`, run `mise install tart` and confirm the path with `mise which tart`. The service checks the signed Cirrus Labs Tart 2.43.0 bundle at `~/.local/share/mise/installs/tart/2.43.0/tart.app`. Installation alone grants no hosting permission and starts no guest or image download.

After updating Atelier, check `atelier skill status` on each participating machine. Run `atelier skill setup` to refresh outdated agent instructions.

Allow one active guest. The ATE-174 spike used 4 vCPUs, 8192 MiB guest RAM and a 50 GB virtual disk on a 16 GB Mac. Allow RAM for the host and disk for the download (about 31 GB), working base (about 36 GB), candidate and clone growth. Check available space before a refresh. APFS copy-on-write savings vary. Status does not measure this headroom.

## Build an isolated candidate

Start from the [ATE-174 spike’s public vanilla image](https://linear.app/elevenideas/issue/ATE-174/disposable-macos-app-testing-across-the-atelier-fleet#comment-2a38850a-316b-4b9a-8a81-fb2d6322e5fd) for macOS 27.0 (26A428). Use this digest only as rebuild input.

```text
ghcr.io/cirruslabs/macos-golden-gate-vanilla@sha256:b78a521145ebef24e9916c0b3999e165bb12b587d11524c5fa3ba4fe7bf79bb9
```

1. Set `INPUT` to the pinned reference above. With a new local name, run `TART_NO_AUTO_PRUNE=1 mise exec -- tart clone "$INPUT" candidate-v1` to create a standalone candidate. Keep SIP enabled. Use a disposable guest account with automatic Aqua login. Stage tools offline. Isolate all boots from the network and personal fleet. Validation runs headlessly with a discard-only network socket, no forwarding, host shares, clipboard or audio. Avoid default networked boots.
2. In the guest, prepare the Tart guest agent (daemon and Aqua agent) and in-process Peekaboo at `/opt/homebrew/bin/peekaboo`. The spike used agent 0.16.0 and Peekaboo 4.9.12. Hide desktop widgets. Avoid AppleScript and Automation prompts.
3. In an attended guest session, request Peekaboo Accessibility, Event Synthesizing and Screen Recording through the guest agent. In guest Privacy & Security, grant **tart-guest-agent** access under Device Control and Data Access and Screen & System Audio Recording. Grant no permissions to the app under test. Perform a real ScreenCaptureKit capture through the agent with `--capture-engine sck --no-remote` and respond to the private window picker prompt inside the guest. Permission flags alone are insufficient. If re-consent is due, repeat on a maintenance candidate.
4. Confirm SIP and enable Gatekeeper in the guest. Under Privacy & Security → Allow applications from, choose **App Store & Known Developers** with guest-only admin authentication. Check `spctl --status --verbose` for enabled assessments and Developer ID. Plain status can also report enabled assessments under App Store-only policy. Require a fresh offline clone to pass actual `spctl --assess --type execute -vv` on the pinned build through validation.
5. Remove staging files, captures, guest agent logs, shell history, caches and personal data. Inspect for secrets and retained copies. Never include personal accounts, fleet membership or registry credentials. Rebuild from clean inputs if sanitization is uncertain. Shut down cleanly and keep the stopped base free of saved state and overlays.

## Opt in and validate

Work in the service user's home. Record the live `host_id` from `atelier api call mac_test.status`. With the slot idle, put the exact ID and local VM name in the owner's mode-0600 `~/.config/atelier/mac-test.json`. Replace both example values. The VM must reside under `~/.tart/vms`.

```json
{"host_id":"LIVE_HOST_ID","base":"candidate-v1"}
```

For approved transfers, create private `~/atelier-mac-test/apps` and `~/atelier-mac-test/evidence` directories on both machines. Preserve existing approvals in mode-0600 `~/.config/atelier/transfers.json`. Grant the source read access to apps and write access to evidence, with the inverse on the Mac. See `atelier cp --help`.

Follow `atelier skill show mac-test` through the actual service. Require a new headless clone, Aqua, 1440×900 capture, observed foreground typing, pinned app acceptance and verified cleanup without prompting. If `~/.tart/atelier-validation` remains, inspect job history, process ownership and directory identity. Confirm the owned run has stopped before removing only proven job files. Leave ambiguous entries untouched.

## Publish, refresh and roll back

Require explicit publisher authorization **after** sanitization and validation. Keep any versioned GHCR package private. Record its immutable digest, tool versions and evidence separately. Use the host’s local `gh` grant (`read:packages`) only for the approved registry read. Keep publisher grants separate and credentials out of logs, RPCs and guests.

Interactive `atelier setup` requests package reads. Check **GitHub packages** in `atelier doctor` on the Mac. On older builds, use `env -u GH_TOKEN -u GITHUB_TOKEN gh auth status -h github.com --active` and check for `read:packages` or `write:packages`. For a missing grant, run `env -u GH_TOKEN -u GITHUB_TOKEN gh auth refresh -h github.com -s read:packages`, complete GitHub approval and recheck. Only a pull by the service proves access to the private image. Never copy the token or auth output into a job. Scope credentials to the pull subprocess with `TART_REGISTRY_HOSTNAME=ghcr.io` and the approved repository and digest. Never export them to the session.

For distribution, use Tart to pull the approved private digest into a separate cache entry. Keep the working stopped base available offline. Prepare a second standalone copy under a new name. Save the previous config before switching. For tool refreshes, match the service’s Tart pin and update guest tools only in the candidate. Verify their identities, renew consent as needed and repeat validation on a fresh clone. If any check fails, restore the previous base selection while idle, recheck status and validate the retained version. Never overwrite the working base during refresh.
