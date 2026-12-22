# Prepare a Mac test host

These are **operator steps**. Atelier can pull one approved private digest and validate a local clone. The owner controls image preparation, publication, base selection, session access and rollback.

## Host and capacity

Use an explicitly approved Apple silicon Mac with virtualization available. Once the shared desktop or workstation tools have synced, check `mise dot conflicts`, run `mise install tart` and confirm the path with `mise which tart`. The service checks the signed Cirrus Labs Tart 2.43.0 bundle at `~/.local/share/mise/installs/tart/2.43.0/tart.app`. Installation alone grants no hosting permission and starts no guest or image download.

After updating Atelier, check `atelier skill status` on each participating machine. Run `atelier skill setup` to refresh outdated agent instructions.

Allow one active guest. The ATE-174 spike used 4 vCPUs, 8192 MiB guest RAM and a 50 GB virtual disk on a 16 GB Mac. Allow RAM for the host and disk for the download (about 31 GB), working base (about 36 GB), candidate and clone growth. A pull or session requires at least 60 GiB free on the Tart volume, 16 GiB of physical RAM and four logical CPUs. Allow more disk for larger images. APFS copy-on-write savings vary. Check session capacity with `mac_test.ready`.

## Build an isolated candidate

Start from the [ATE-174 spike’s public vanilla image](https://linear.app/elevenideas/issue/ATE-174/disposable-macos-app-testing-across-the-atelier-fleet#comment-2a38850a-316b-4b9a-8a81-fb2d6322e5fd) for macOS 27.0 (26A428). Use this digest only as rebuild input.

```text
ghcr.io/cirruslabs/macos-golden-gate-vanilla@sha256:b78a521145ebef24e9916c0b3999e165bb12b587d11524c5fa3ba4fe7bf79bb9
```

1. Pull the pinned vanilla digest into a new private `TART_HOME` with signed Tart and `TART_NO_AUTO_PRUNE=1`. Verify the manifest SHA-256, leave the pristine input stopped and prepare a new standalone clone with a random MAC and 1440×900 display, refit off. Never reuse a previous guest, cache or snapshot.
2. Verify archive checksums, binary signatures and expected signing teams for [tart-guest-agent 0.16.0](https://github.com/openai/tart-guest-agent/releases/tag/v0.16.0) and [Peekaboo CLI 4.9.12](https://github.com/openclaw/Peekaboo/releases/tag/v4.9.12), including `libswiftCompatibilitySpan.dylib`. Attach verified installation media read-only for preparation only. Keep the guest offline at every boot. Use `--net-fd` with a connected Unix datagram socketpair whose peer discards all packets, `--no-clipboard` and `--no-audio`. No forwarding, host shares, VNC, fleet access or host UI automation.
3. Attend the guest console using a disposable account with automatic Aqua login. Before launching any tools, confirm SIP and Gatekeeper are enabled. In guest Privacy & Security → Allow applications from, choose **App Store & Known Developers** with guest-only admin authentication. Check `spctl --status --verbose` for both assessments and Developer ID. Stop on any rejection. Never override Gatekeeper, remove quarantine or edit consent databases.
4. Install the signed guest agent as an Aqua user LaunchAgent with **only** `--run-rpc`. Omit the root daemon, automatic resizing and clipboard integration. Verify the actual binary, account and Aqua execution. Install the CLI at `/opt/homebrew/bin/peekaboo` with its compatibility library. A signature alone does not establish notarization or execution approval.
5. Through the agent, run Peekaboo in-process with `--no-remote`. Grant Accessibility, Event Synthesizing and Screen Recording to **tart-guest-agent** inside the guest only. Grant nothing to the app under test. Exercise ScreenCaptureKit with `--capture-engine sck` and respond to the private window picker inside the guest. Renew consent on a maintenance candidate if needed. Do not send Apple Events or approve Automation prompts. The guest uses JavaScript through `osascript` only to read CoreGraphics window metadata for menu checks.
6. Disable and verify remote login, screen sharing and file sharing. Hide widgets. Remove setup artifacts, captures, guest agent logs, histories, caches and snapshots. Inspect for retained copies or secrets. Never include personal accounts, fleet membership or registry credentials. Rebuild if sanitization is uncertain. Run `sync` and shut down from inside the guest. Wait for Tart to exit before detaching the media. A quick `tart stop` can lose recent changes. Inspect the next clone for leftover state and retain a stopped standalone base without saved state or overlays. Require a fresh offline clone to pass the pinned build’s actual Gatekeeper execution assessment.

## Choose a guest image

Use the shared clean image for any signed app that needs no saved grants, and for first-launch and denial tests. Only prepare a named image for a specific signed app and set of grants. Two configurations of the same app can use different names and digests. Do not combine unrelated apps’ permissions in one image.

The owner’s `checks` list selects app-specific verification programs already installed in the image. It cannot grant macOS permissions. On an unmanaged guest, approve required permissions once during offline preparation where macOS requires it. Ordinary test runs need no console. Keep the automation agent’s permissions separate.

## Prepare a named image

For each check name `NAME`, install a reviewed, root-owned executable at `/usr/local/libexec/atelier-test-NAME` in a directory the test user cannot modify. It receives the absolute app path, verified decimal PID and expected build as three arguments. Confirm that build performs the protected action through the app itself. Only success prints exactly `NAME-ok` and one newline with exit code zero. Exit nonzero on denial, uncertainty or a prompt. The host rechecks process identity on success and explicit denial. A missing probe or unexpected output fails the session. Never approve a prompt during a test.

For example, a recorder might have `screen-recording` and `microphone` checks. Its screen probe must verify capture by that recorder and print `screen-recording-ok`. The agent’s own screenshot cannot establish the app’s permission. Supply these probes with your own app’s image. Atelier ships only its own Accessibility example.

For either approval method, the owner reviews the guest installer. For Atelier, inspect `atelier skill show mac-test-installer` and save it as mode 0600 `~/.config/atelier/mac-test-atelier.sh`. For other projects supply a self-contained Bash script up to 256 KiB as `mac-test-NAME.sh` there. Install only reviewed probes and dependencies. Never script credentials, app launch or consent. Pin the exact file’s `shasum -a 256` as `installer_sha256`.

### Set up remote approval once

Use Core API revision 14 on the CLI, relay and Mac for Jump Desktop. Keep the service and Tailscale running. Routine approvals need no host desktop login. The guest account must sign in to Aqua automatically.

1. On an idle Mac, make a **separate offline copy** of the verified clean VM using the isolation steps above. In that disposable guest enable Screen Sharing once in System Settings → General → Sharing. Allow only the disposable user. Use the disposable guest account’s own login in Jump. Leave legacy VNC passwords, Remote Management, Remote Login and file sharing off. Never install Jump Desktop Connect or enable Tart VNC. Do not change clean or a working approval.
2. Shut down cleanly. Place only the stopped standalone copy’s `config.json`, `nvram.bin` and `disk.img` in mode-0700 `~/.tart/atelier-jump-seed/` outside the selectable VMs. Pin their individual `shasum -a 256` values and the original clean digest below. Keep the seed private, never publish it, and rebuild it when clean changes.
3. Review the guest bridge in a checkout matching Core. Build on Apple silicon, verify and pin the executable. It runs from the temporary guest preparation directory and connects only the host vsock to guest loopback Screen Sharing. Nothing needs installing in the seed.

```sh
bridge="$HOME/.config/atelier/mac-test-jump"
(umask 077 && /usr/bin/xcrun clang -arch arm64 -O2 -Wall -Wextra -Werror mac/Guest/approval-bridge.c -o "$bridge") &&
  chmod 700 "$bridge" && /usr/bin/codesign --verify --strict "$bridge" &&
  shasum -a 256 "$bridge" "$HOME"/.tart/atelier-jump-seed/{config.json,nvram.bin,disk.img}
```

Choose a trusted personal phone or laptop. In a private terminal on the Mac, match its Tailscale IP against the device itself and use the corresponding stable `ID`. Keep the output private. With a standalone CLI instead of the Mac app, use `tailscale status --json` before the pipe.

```sh
TAILSCALE_BE_CLI=true /Applications/Tailscale.app/Contents/MacOS/Tailscale status --json |
  jq -r '.Peer[] | [.DNSName, .TailscaleIPs[0], .ID] | @tsv'
```

Atelier requires both the owner’s Tailscale login and a listed device. Other devices on the same login may run agents. The coordinator can retrieve the link but cannot use it because its `peer_node_id` is forbidden in `owner_node_ids`. Every process on a listed device can act as you. Exclude VM hosts, automation nodes, shared devices, proxies and subnet routers.

Add the following `console` object to the existing mode-0600 `~/.config/atelier/mac-test.json` session policy while idle. For a legacy policy with `base` and `session_image`, replace `base` with `"sessions":true` in the same edit and keep `session_image` unchanged. Replace the example IDs, digest and hashes. Keep all SHA-256 pins lowercase.

Use each image name in either `console.projects` or manual `approvals`. To switch a manual approval, save its rule and digest for rollback, then move the name to `console.projects` before requesting a refresh. Changing the binding while a request is pending blocks it with `approval_changed`.

```json
{
  "owner_node_ids":["PHONE_NODE_ID","LAPTOP_NODE_ID"],
  "jump":{
    "clean_image":"EXACT_SESSION_IMAGE",
    "config_sha256":"CONFIG_SHA256",
    "nvram_sha256":"NVRAM_SHA256",
    "disk_sha256":"DISK_SHA256",
    "bridge_sha256":"BRIDGE_SHA256"
  },
  "projects":{
    "atelier":{
      "app_name":"Atelier.app",
      "team_id":"337D6CNU4E",
      "bundle_id":"com.elevenideas.Atelier",
      "checks":["accessibility"],
      "installer_sha256":"REVIEWED_GUEST_SCRIPT_SHA256"
    }
  }
}
```

**Upgrade from revision 13.** First save a private copy of `mac-test.json` and keep the installed `mac-test-console` helper for rollback. Upgrade the CLI, relay and Mac to revision 14 before adding `console.jump`. While idle, add the Jump settings above to the existing `console` object. Preserve project rules, device pins, approvals, the request file and its ZIPs. The old `helper_sha256` is accepted for migration only. You can remove it in the same edit. Core no longer runs the old helper. Until Jump is configured, existing images remain usable and pending requests stay saved. Remote approval links are unavailable. Retry `mac_test.console` with the original request after setup.

Malformed hashes or overlapping device roles invalidate the whole policy. Restore the last valid policy before running tests. A missing bridge or seed, stale file hash or clean binding mismatch in an otherwise valid policy blocks only Jump preparation. **Before downgrading to Core revision 13**, restore the saved revision 13 policy and its matching helper while idle. That revision rejects policies containing `console.jump`.

### Approve with Jump Desktop

1. Retrieve the private `mac_test.console` URL from the coordinator or locally using the pinned `host_id` and `request_id`. On an allowed Tailscale device verify the ZIP hash, signing identity, build and permissions against trusted records. Press **Start preparation**. Stay on the page during **Confirming start**. Once **Preparing the offline Mac** appears, you can leave. Pending requests use no slot.
2. Return to the same page or use the private ready notice. Save the displayed host and TCP port 15900 as a **VNC** connection in Jump Desktop. Use a direct connection with clipboard sync and credential saving off. Allow only your personal devices to reach that port over Tailscale. Authenticate only to the disposable guest. Never use a proxy, public forwarding, the host login or host desktop automation.
3. Disconnect and reconnect on the same device until the displayed expiry, at most eight minutes from readiness. A second viewer is refused immediately. The page shows a snapshot. Refresh to check **Viewer busy** before switching devices. On the other allowed device open the same private link and choose **Take over on this device**. This disconnects the current viewer and reserves the same guest for the new device without extending expiry. If your phone lost its connection and the page still shows **Viewer busy**, choose **Take over on this device** on the same phone to clear the stuck viewer, then reconnect.
4. Authenticate at the guest Terminal prompt as needed. Approve only the requested permissions. For Atelier Accessibility, look for **Atelier** in guest Settings → Privacy & Security → Accessibility. If missing, click **+**, select `/Applications/Atelier.app` and click **Open**. Check that Atelier itself is enabled. Leave the separate `tart-guest-agent` grant unchanged. Do not launch the app.
5. Close Settings. In guest Terminal, choose **Window → Approve.command**, type **Done** and press Return. Confirm any guest admin prompt. Access closes before the guest disables Screen Sharing, removes staging and shuts down. The Mac checks that sharing stays off and verifies the protected actions on a fresh offline clone before activation.

If a live Tailscale address or identity lookup is temporarily unavailable, the Mac disconnects all viewers and pauses access for up to eight seconds to verify the original endpoint and device again. If the control page returns 404 during an outage, refresh the same private link once Tailscale recovers. Check the original request if the page stays unavailable. Reconnect when ready. Handoff stays blocked while access is paused. The expiry never moves. Done also requires successful verification. A refusal or policy change ends the attempt immediately.

After `interrupted`, `jump_expired`, `jump_authorization_unavailable`, `jump_authorization_lost` or a failed check, inspect the original request, current inventory recovery advice and local job history. Confirm cleanup and device authorization before retrying the same request. Never assume interruption means approval. If Start is withheld, inspect the indicated workspace on the Mac, confirm the guest has stopped and preserve uncertain entries. Refresh after resolving the residue. For `verify_jump_seed` check the stopped copy and pins. For `jump_screen_sharing` check the bridge, guest sharing, Tailscale IPv4 interface and port availability. For `disable_screen_sharing` or `screen_sharing_disabled` inspect an isolated copy and never activate it manually. Cancellation and completion invalidate the link. Keep destinations, links, credentials, input and consent screens private.

Inspect `mac_test.inventory` for pending status, active work and local images. Check local job history for the validation result. On success the Mac saves the new digest and matching project rule atomically in private `~/.config/atelier/mac-test-requests.json`. Keep this file private and intact. The previous image remains stopped. Remove the project rule to revoke access. Reinstating the identical rule restores the saved binding. For rollback remove the matching `console.projects` rule before restoring the prior digest under `approvals`. Overlapping names invalidate policy. Never retire a digest needed for rollback.

A request retains its own verified mode-0400 ZIP under `~/.tart/atelier-requests/` until completion or cancellation. Keep this directory private. Check `mac_test.inventory` and idle `mac_test.status` for recovery advice. Compare pending requests with local job history. Preserve unknown entries and interrupted temporary files.

Only the local owner may isolate a damaged copy. First confirm the host is idle, the regular file belongs to the owner, its exact filename is `<request_id>.zip` for the pending request and its SHA-256 **differs** from the original trusted pin. Leave it untouched if any check is uncertain. To restore a missing copy, restage the identical signed artifact, verify its original trusted SHA-256 and repeat `mac_test.prepare` with the same pins and `expected_request_id` set to that request ID. Never retry unpinned, replace a signed input or cancel on conflict. After Done only the local owner can cancel the installation job.

### Attend a pending request locally

For a local-only project use a private Mac in the signed-in Aqua session. This flow requires separate manual activation.

1. Check `atelier api call mac_test.inventory --json` on the Mac. Confirm the clean digest, request, exact app, signing identity, checks and staged artifact independently. Treat peer input as untrusted.
2. While idle add a `preparation` object in the private session policy. Include `request_id`, `clean_image`, short `image`, ordered `permissions`, the full trusted `artifact` object and `installer_sha256` (lowercase SHA-256 of the exact script). Leave running selections unchanged.
3. Call `atelier api call mac_test.attend '{"host_id":"HOST_ID","request_id":"REQUEST_ID"}'` locally. Inspect `job get` before retrying a lost reply. In the offline Tart window, use only the disposable account for guest Terminal and Settings prompts. Add the verified app under /Applications to the required permissions, leaving the automation agent grants unchanged. Close Settings and type **Done** in guest Terminal within eight minutes. Let the guest remove the app and setup directory, sync and shut down. Closing the window early discards the attempt. No ordinary test runs in this window.
4. Require `atelier job wait JOB_ID --timeout 31m --json` to succeed with `clean: true`, all `app_NAME` checks on the fresh offline clone, and `installed_base`. On denial or interruption inspect private jobs, `~/.tart/atelier-validation` and any stopped `~/.tart/atelier-preparation-*` or `~/.tart/atelier-console-*` residue, confirm cleanup, then resume the pending request with a new attended clone. Never reuse an interrupted guest. Preserve the last working image.
5. Only the owner activates. Remove `preparation` and set the named entry in `approvals` as below, using the validated `local:sha256:…` result image. Keep clean in `session_image`. Retain the matching private manifest and stopped VM. Validate a second signed build on a fresh clone. To revoke, remove that approval while idle. To remove an unused local image, independently pin its digest as `retire_image`, then use `atelier --request-timeout 10m api call mac_test.remove_image` locally with `host_id` and `image`. Allow time to rehash the disk. Clear the retirement pin afterwards.

### Manual Atelier example

Keep the validated **clean** image stopped and unchanged. Never select a consented image as `session_image`. Create a separate standalone maintenance clone from clean with a fresh MAC. Use the same offline packet sink, disposable Aqua account and read-only preparation media for every boot. No personal accounts, scripted password entry, system security overrides or consent database edits.

1. Export `atelier skill show mac-test-accessibility > atelier-test-accessibility` from the matching Core build. Inspect the script. In the candidate install it root-owned and executable as `/usr/local/libexec/atelier-test-accessibility`. Create a root-owned symlink at `/usr/local/share/atelier-test/jq` to the verified system `/usr/bin/jq`. Run system jq in place. A copied binary can be killed at launch. Pin and verify all tools before attaching media. Verify they execute offline under Gatekeeper.
2. Use a trusted stapled Atelier ZIP. Verify SHA-256, Developer ID team, bundle ID, version, build and execution assessment as in artifact validation. Install it at `/Applications/Atelier.app`. **Before launching it**, use **+** in guest Privacy & Security → Accessibility to add `/Applications/Atelier.app`. Keep the agent grants separate. In the disposable Aqua account set `defaults write com.apple.dock mru-spaces -bool false` and verify the value. Leave first launch for a fresh offline clone.
3. Remove the preparation bundle, ZIP and all preparation artifacts. Preserve owner consent. Finish sanitation, `sync` and shut down inside the guest as above. Check a fresh offline clone before installing a build. Require an empty app destination, no app or server running and no prior test files, config or fleet identities. Never boot the reusable base for tests.
4. With sessions disabled, set `base` to the stopped candidate’s local VM name as shown below. Run `mac_test.validate` offline with the pinned artifact. Once sessions are enabled, validation follows the clean `session_image`. Before publication, test another headless offline clone with a second verified signed build at the same path. Run the installed probe as the Aqua user with the app path, verified decimal PID and expected build. Require exactly `accessibility-ok` and exit zero. The probe uses the bundled CLI's `api call atelier.version --json` and `api call mac.window.list --json` to check the running build and protected window access. Exercise focus, leader and Desktop switching too. If server startup is blocked, check guest Login Items on an attended offline maintenance clone and renew the candidate. An agent-only grant must fail. Never approve a prompt in a test clone. Before enabling peer access repeat this test through an offline `mac_test.start` against the installed digest.

Keep a record of each image's name, permission mode and identity with its digest. On stale consent or a signing identity change, build a fresh candidate from clean, repeat the guest approval and both build checks, then replace only that entry in `approvals` while idle. A routine signed release with the same identity uses the existing digest and new artifact pins.

## Opt in and validate

Work in the service user's home. Record the live `host_id` from `atelier api call mac_test.status`. With the slot idle, put the exact ID and local VM name in the owner's mode-0600 `~/.config/atelier/mac-test.json`. Replace both example values. The VM must reside under `~/.tart/vms`.

```json
{"host_id":"LIVE_HOST_ID","base":"local-candidate"}
```

For approved transfers, create a mode-0700 `~/atelier-mac-test` and private mode-0700 `~/atelier-mac-test/apps` and `~/atelier-mac-test/evidence` directories on both machines. Preserve existing approvals in mode-0600 `~/.config/atelier/transfers.json`. Grant the source read access to apps and write access to evidence, with the inverse on the Mac. See `atelier cp --help`.

Use the local validation instructions in `atelier skill show mac-test` through the actual service. Require a new headless clone, Aqua, 1440×900 capture, foreground typing read back in the same TextEdit process and window, confirmed editor exit, pinned app acceptance and verified cleanup without prompting. If `~/.tart/atelier-validation` remains, inspect job history, process ownership and directory identity. Confirm the owned run has stopped before removing only proven job files. Leave ambiguous entries untouched.

## Publish, refresh and roll back

Require explicit publisher authorization **after** sanitization and validation. Keep the GHCR package private. Use the host’s local `gh` grant (`read:packages`) only for the approved registry read. Keep publisher grants separate and credentials out of logs, RPCs and guests.

### Version the base

Use the macOS major version in the package name and `YYYY.MM.DD.N` for the tag. The service currently accepts only the macOS 27 package.

For example, `ghcr.io/jeremytondo/atelier-macos-27:2026.12.19.1` is the first build for December 19, 2026. Use the UTC build date with a two-digit month and day. Start `N` at 1 each day. A second build that day, even for a tool-only update, gets `2026.12.19.2`.

1. Confirm the tag is unused. Never overwrite a published tag. Keep previous versions for rollback.
2. After publication, read the manifest by tag and digest. Verify identical bytes and private visibility. Record the tag, full SHA-256 digest, exact macOS version and build, Peekaboo version, Tart guest agent version and validation evidence together in the private release record.
3. Pin `image` and `session_image` by approved digest only. Never use `latest` or a calendar tag in host policy. Adding a tag to an existing manifest leaves the digest and host selections unchanged.

### Check package read access

Interactive `atelier setup` requests package reads. Check **GitHub packages** in `atelier doctor` on the Mac. On older builds, use `env -u GH_TOKEN -u GITHUB_TOKEN gh auth status -h github.com --active` and check for `read:packages` or `write:packages`. For a missing grant, run `env -u GH_TOKEN -u GITHUB_TOKEN gh auth refresh -h github.com -s read:packages`, complete GitHub approval and recheck. Only a pull by the service proves access to the private image. Never copy the token or auth output into a job. Scope credentials to the pull subprocess with `TART_REGISTRY_HOSTNAME=ghcr.io` and the approved repository and digest. Never export them to the session.

## Pull an approved digest through the service

Use the local socket on the opted-in Mac. Confirm the service build with `atelier version --json`, check `atelier api call mac_test.status` and record the live `host_id`. Stop if busy. An image-only policy will report no selected local base until you choose one. Prepare real owner-controlled `~/.tart` and `~/.tart/vms` directories on the same APFS volume. Use a service umask of `0022` or `0077`. A group-writable download directory fails verification. The service uses the installed binary under `~/.local/share/mise/installs/gh/latest` and the service user's default saved github.com login. Shell overrides such as `GH_CONFIG_DIR` and `XDG_CONFIG_HOME` do not apply. Unlock the login keychain if needed.

Authenticated pulls require the deprecated macOS `/usr/bin/sandbox-exec` and system paths from `/usr/bin/getconf`. The service requires an existing, writable, user-owned `TemporaryItems` directory under the system user temp directory. It stops if confinement is unavailable. The pull profile denies access to Tart’s user caches and the temporary client’s entire `Library` directory and restricts writes to private staging, `/dev/null` and Foundation’s `TemporaryItems/NSIRD_tart_` prefix. The job’s cleanup check cannot verify removal of those Foundation items. Offline validation and VM boots do not use this profile.

Save the old policy. In the mode-0600 `~/.config/atelier/mac-test.json`, set `image` to the approved private reference. Replace the placeholders with the live ID and 64 lowercase hex digest characters. For the first pull, omit `base`. During refresh keep the current selection and change only `image`.

```json
{"host_id":"LIVE_HOST_ID","base":"local-candidate","image":"ghcr.io/jeremytondo/atelier-macos-27@sha256:APPROVED_DIGEST_HEX"}
```

Use `atelier api describe mac_test.pull`. Prepare the same private `validation.json` as for local validation, with **both** the live host ID and the pinned artifact. Submit the following start **once** and save the returned job ID.

```sh
atelier api call mac_test.pull @validation.json
atelier job wait JOB_ID --timeout 95m --json
atelier job get JOB_ID --json
```

The job has a 90-minute deadline. It checks the unauthenticated GHCR challenge for the exact repository, pull scope and HTTPS token endpoint before reading credentials. Signed Tart makes its own HTTPS requests and trusts GHCR's subsequent challenges. Only the pull subprocess gets registry credentials. The service checks the manifest digest and standalone VM contents, validates a fresh offline clone and installs a stopped copy only after guest teardown. Stacked images are unsupported.

Require the same host, `state: succeeded`, the approved `result.image`, matching `result.verified_artifact`, `developer_id_assessment: accepted`, `clean: true` and `result.installed_base`. Record timings, checks and any login or consent dependencies. The new name is `atelier-27-` followed by the full digest hex. A collision stops installation. If the final rename is unconfirmed, preserve and inspect that destination under `~/.tart/vms` before selecting or retrying. The name alone cannot establish ownership. No working base is replaced or automatically selected.

To cancel before final installation, use `atelier job cancel JOB_ID` locally. After a lost reply, inspect `atelier job list --json` and status on the same socket. Never replay an uncertain start. A wait timeout leaves the job running. If `clean` is false, read `result.cleanup_error` before proceeding.

- After the pull process exits, the service may retain partial downloads or client files privately in `~/.tart/atelier-pull-residue`. Residue can include the entire downloaded image and blocks another pull. You can still validate the selected base offline. Inspect locally and keep any client state out of logs and evidence.
- A remaining `~/.tart/atelier-pull` or `~/.tart/atelier-validation` blocks both operations. Confirm the job’s processes have stopped and verify directory ownership and identity. Remove only proven job files. Preserve ambiguous entries for investigation.

## Allow sessions

Local validation and pull policies grant no session access. Enabling sessions allows the initiating caller to execute arbitrary programs as the disposable guest user. Command output and screenshots persist in private evidence on this Mac. Guest writes can grow the clone up to its virtual disk size on the host volume. After the clean image passes validation, remove `image` and `base` while idle. Set `sessions` to `true` and `session_image` to the full digest reference of that clean image. Put images with app grants only in `approvals`. This selects the installed VM for sessions and local validation. Each Mac supports one stable personal coordinator at a time. Set `peer_node_id` only for that node. This also authorizes its nonrecursive ZIP uploads through the approved route, even before `session_image` is set. Verify its stable Tailscale node ID against `atelier api call host.list` and the owner’s records. A hostname, login, tagged manager or notify grant is insufficient. Omit the peer field for local sessions only.

```json
{"host_id":"LIVE_HOST_ID","sessions":true,"session_image":"ghcr.io/jeremytondo/atelier-macos-27@sha256:CLEAN_DIGEST_HEX","peer_node_id":"APPROVED_STABLE_NODE_ID"}
```

### Decide whether to allow standard networking

**Even a clean standard guest can reach private IPv4 and IPv6 services as the Mac’s Tailscale node without joining Tailscale.** Other Atelier machines that trust that identity may grant guest apps and commands owner access, including service restarts and file transfers where policy allows. Standard Tart networking also allows internet and LAN access. A guest test identity leaves the host route available. Review the Mac’s access and trust every authorized coordinator, build and guest command with it before opting in.

New and existing session policies, including legacy `base` and `session_image` pairs, allow **explicit offline only** until the owner opts in. Omitted `network` requests standard. With `allow_standard_network` absent or false, both omitted and explicit standard requests return `refused` before creating a job. Existing callers should add `"network":"offline"` before upgrading. Standard networking requires at least API revision 12. Project preflight and preparation require revision 13 on the CLI, relay and service.

While idle, the Mac owner can add `"allow_standard_network":true` once at the top level of mode-0600 `~/.config/atelier/mac-test.json`. This enables standard by default for all session callers and images on that Mac. Explicit offline still works. Changing this setting does not disconnect running guests. To revoke, finish active sessions, remove the setting or set it to false while idle, then confirm `allow_standard_network: false` on `mac_test.ready` and `mac_test.select` for this Mac. No RPC can change it. Pulls, validation and preparation always stay offline. For first launch or unfamiliar apps, pin the clean digest and request `"permissions":"clean","network":"offline"` on start.

### Configure named approvals

Pull each distinct digest in turn. Keep clean in `session_image`. Add each approved digest, exact signing identity and one to eight distinct check names in execution order under a unique short name in `approvals`. Check names use the same character and length rules as approval names. A missing or empty list invalidates the policy. Use one to 32 lowercase ASCII letters, digits or hyphens starting with a letter. Names `clean`, `preapproved`, `default`, `standard` and `offline` are reserved. Duplicate names or reused digests invalidate the policy. Keep it within 4096 bytes. Remove unused examples. Omit `peer_node_id` during offline acceptance.

```json
{
  "host_id":"LIVE_HOST_ID",
  "sessions":true,
  "allow_standard_network":false,
  "session_image":"ghcr.io/jeremytondo/atelier-macos-27@sha256:CLEAN_DIGEST_HEX",
  "approvals":{
    "atelier":{
      "image":"ghcr.io/jeremytondo/atelier-macos-27@sha256:ATELIER_DIGEST_HEX",
      "team_id":"337D6CNU4E",
      "bundle_id":"com.elevenideas.Atelier",
      "checks":["accessibility"]
    },
    "recorder":{
      "image":"ghcr.io/jeremytondo/atelier-macos-27@sha256:RECORDER_DIGEST_HEX",
      "team_id":"12345ABCDE",
      "bundle_id":"com.example.Recorder",
      "checks":["screen-recording","microphone"]
    }
  },
  "peer_node_id":"APPROVED_STABLE_NODE_ID"
}
```

Check `mac_test.ready` with no arguments and with each name, for example `'{"permissions":"preapproved","approval":"atelier"}'`. Require the correct digest and identity in `choices` and the exact requested name in the reply. Local `mac_test.validate` still assesses the clean selection. Test preapproval with `network: offline` and require `app_NAME` for every configured check in the job’s passed checks for each of two builds. Each probe has 20 seconds including the process recheck. Only a verified refusal of the protected operation should print exactly `NAME-denied` with one newline and exit 77. After rechecking process identity Atelier reports `denied_check` and blocks this verified ZIP on this digest. Older probes and ambiguous failures fail the run without invalidating the image. Inspect startup, unexpected prompts and the probe before retrying. An app regression can cause a denial. Inspect `inventory.denials` and try a different trusted signed build on the same local or registry image. A successful fresh session with all live checks and clean teardown clears denials on that image only for checks the build passed. For confirmed consent loss prepare and validate a new image, or restore a known working digest while idle. Never edit the private request records to clear denial. Restore the previous approved digest or remove only that approval if this fails. For a negative control, add a separate named test entry during setup for a candidate containing the probe and agent grants only. Require failure at the missing permission’s `app_NAME` and verified cleanup. Remove the negative control when finished. Never revoke consent on a working base to create a failure.

Existing policies pairing `session_image` with its exact installed `base` still work. To migrate, replace `base` with `"sessions":true` in one edit. A bare `session_image` cannot enable a previously incomplete policy. Setting `"sessions":false` rejects the entire policy. To disable sessions, remove `allow_standard_network`, `approvals`, `sessions` and `session_image` and set `base` for standalone validation. Remove `peer_node_id` too to revoke uploads.

Retain the pull's private `~/.tart/atelier-27-DIGEST_HEX.json` alongside its stopped VM in `~/.tart/vms`. For an earlier verified installation place the original byte-exact OCI manifest there, mode 0600. Installation publishes the manifest before the VM rename. If interrupted, inspect both paths while idle. A manifest alone cannot establish installation. Preserve it and verify its SHA-256 against the approved digest. A new authorized pull can reuse a valid manifest when the VM is absent. Preserve any conflicting file for investigation. Every session rechecks the manifest digest and hashes all three VM members offline. Use `atelier api call mac_test.ready` and test from the intended coordinator. Remove the peer grant while idle to disable new remote jobs.

Session contents, cancellation and whole-directory evidence retrieval belong to the initiating caller. The local operator checks `atelier api call mac_test.status` and asks the initiating coordinator to inspect its own job. While idle, `recovery` can report both unconfirmed cleanup from the last finished session and current problems with private preparation directories or request ZIPs. The historical warning can persist after manual cleanup. Inspect the paths named in each warning and preserve unknown files. Check `busy`, `reason` and the workspace for current blockers. Job history lasts at most 24 hours or 200 finished jobs. Copy evidence before eviction. Evidence directories persist independently. After review, manually prune only confirmed completed job directories on both machines.

If screen capture, foreground typing or permission checks fail or a ScreenCaptureKit consent prompt appears, stop. On a separate maintenance clone, check the Aqua user and agent signature, renew guest-only consent for the agent and exercise capture again. Revalidate headlessly on a fresh clone before approving a replacement digest.

The service supervises each session boot with a private pipe and inherited lock. On restart it can remove a recorded, stopped session clone only when its directory, files and any remaining socket still match. An interrupted job remains unknown. A crash before the clone checkpoint can leave cleanup unconfirmed even when the workspace is absent. A crash before the first observation of `control.sock` can leave a socket of uncertain ownership. Preserve the workspace and check process and file identities before any manual cleanup. Elapsed time cannot establish ownership. Never signal a recovered PID or rerun an uncertain action. Keep retained evidence private.

## Before downgrading the server

Older servers lack private job filtering and session transfer rules. While idle, disable session and peer grants and remove the dedicated transfer routes on both machines, including any covering ancestor grants. Stop the service before isolating retained `jobs.json` history beside the host ID and session evidence in private storage outside all transfer roots. Preserve the records for recovery. Do not start an older server against private history.

## Select or roll back

Keep both stopped VMs and their manifests. A refresh pull leaves the active selection unchanged. While idle, remove `image` to disable further pulls. For standalone validation, set `base` to the verified `installed_base`. With `"sessions":true`, change only `session_image` to switch to the new digest or restore the previous one. For legacy policies, update `base` and `session_image` together or migrate first. Recheck status, run `mac_test.validate` with the artifact offline and confirm the selected digest with `mac_test.ready` from the coordinator. For tool refreshes, match the service’s Tart pin, update guest tools only in a new candidate, renew consent as needed and repeat validation before requesting publication.
