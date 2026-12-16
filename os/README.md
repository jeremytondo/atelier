# Atelier OS

Atelier OS is a headless [Fedora bootc](https://docs.fedoraproject.org/en-US/bootc/) image for workstations and VMs. It downloads updates in the background. You decide when to stage them and reboot.

The public image at `ghcr.io/jeremytondo/atelier-os` supplies the base system. **Keep credentials, user accounts, SSH keys and hostnames out of the image.** Use cloud-init on VMs or the installer on bare metal. First-login setup installs mise, the [Atelier core](../README.md#the-atelier-core) and personal tools in the user's home.

[Install](#installing-on-bare-metal) · [First login](#setting-up-a-new-machine) · [Update](#updating-a-machine) · [Roll back](#rolling-back) · [Build and test](#building-and-testing)

## Installing on bare metal

Choose an `os/v*` [release](https://github.com/jeremytondo/atelier/releases). Download its installer ISO and matching SHA-256 checksum. Verify the download before writing it to USB or attaching it as virtual media. The ISO starts Fedora's interactive installer and downloads the current `:stable` image over the network.

1. Connect a wired network and boot the installer with UEFI. Select **Install Atelier OS**.
2. Choose the language and timezone. In **Installation Destination**, check the target disk carefully. Automatic partitioning creates EFI, `/boot` and an XFS root. Back up existing data before reclaiming space.
3. Create an administrator account and console password, leave root disabled and set the hostname under **Network & Host Name**.
4. Begin installation. When it finishes, reboot, remove the installation media and log in at the console.

### Installing with no questions

**An unattended ISO erases the selected disk as soon as it boots.** Verify the destination against the machine's hardware. Prefer a stable disk identifier such as `disk/by-id/...` over a device name that can change between boots.

```sh
mise run os:kickstart --hostname ws1 --disk nvme0n1 --output ws1.ks
mise run os:installer --kickstart ws1.ks --output ws1.iso
```

By default the kickstart uses your local username, timezone and the public SSH keys of the account signed into gh. Override with `--user`, `--timezone`, `--github LOGIN` or `--ssh-keys FILE`. Enter the password for console access and sudo. SSH accepts keys only.

Both files contain the password hash. Keep them private, never commit them and delete them after use. The installer powers off on completion. Detach the ISO before powering on.

## Setting up a new machine

For VMs, import the release's qcow2 disk and supply a hostname, administrator account and SSH keys through cloud-init. Like a bare-metal install, the disk tracks `:stable`.

Log in interactively at the console or over SSH. Remote commands, file transfers and editors skip the login hook. Follow [Atelier OS setup](../docs/setup.md#on-atelier-os) for GitHub authorization and Tailscale enrollment. If interrupted, run `atelier-setup` again. Check the machine with `atelier --host @self doctor`.

### Revoking GitHub access

Setup uses gh's login. Revoking a shared token invalidates it on every machine that received a copy through `--token-stdin`. A machine can get its own token with `gh auth login`.

- `gh auth logout` only removes the token from that machine. GitHub still accepts it.
- To revoke one token, run this on a machine that has it:

  ```sh
  gh auth token | jq -Rc '{credentials: [.]}' |
      curl -fsS -X POST https://api.github.com/credentials/revoke \
          -H 'Accept: application/vnd.github+json' --data @-
  ```

  GitHub's [credential-revocation endpoint](https://docs.github.com/en/rest/credentials/revoke) takes the token itself and no other authentication.
- To revoke every machine at once, revoke **GitHub CLI** in GitHub's settings, under **Applications** > **Authorized OAuth Apps**.

## Updating a machine

Both local and remote operations use the selected server and require [OS permissions](../docs/setup.md#os-updates-over-the-api). Commands default to this machine. For another machine, replace `@self` with its name and verify the host ID first.

```sh
atelier --host @self whoami --json
atelier --host @self os status
atelier --host @self os update
```

An update stages the downloaded version for the next boot, downloading it first if needed. A download alone does not survive a reboot. Check `os status` for the staged version before restarting.

**Reboot requests do not prompt.** Add `--reboot` to update, switch or rollback only when ready to restart immediately. A separate `atelier --host @self os reboot` reboots even if nothing is staged. A bootc change cannot be canceled once underway.

Save the original selector, host ID and job ID. After a disconnect, follow [job recovery](../docs/setup.md#job-recovery). Confirm the boot ID changed and compare the requested digest and channel to the booted image. A matching version label alone cannot prove the deployment.

### Local recovery

When the server is down or lacks sudo access, start with `atelier --host @self os status --direct`. Direct commands run bootc on this machine and bypass server jobs. An interactive terminal can prompt for sudo. JSON and noninteractive runs require passwordless access. Check for unfinished work before making any changes.

## Rolling back

Stage the previous version for the next boot with

```sh
atelier --host @self os rollback
```

The rollback takes effect at the next boot unless you pass `--reboot`. The update timer then downloads the newer version again, and `atelier --host @self os update` would bring it back.

bootc keeps one previous version. To go back further, replace the example version with a published release.

```sh
atelier --host @self os switch v1.2.3
```

That machine then stays on `v1.2.3`. Switch back to `stable` to resume updates.

## Switching channels

Switch this machine to the development channel with

```sh
atelier --host @self os switch dev
```

Return to the stable channel with

```sh
atelier --host @self os switch stable
```

`atelier --host @self os status` shows the channel. A switch downloads and stages the channel's image for the next boot.

## Without the core

If the core is missing or broken, you can use bootc directly. The commands with `--apply` request a reboot.

| Task | Command |
| -- | -- |
| See what the machine runs | `sudo bootc status` |
| Apply the downloaded update | `sudo bootc upgrade --from-downloaded --apply` |
| Download and apply an update | `sudo bootc upgrade --apply` |
| Roll back | `sudo bootc rollback --apply` |
| Switch channels | `sudo bootc switch --apply ghcr.io/jeremytondo/atelier-os:<channel>` |

## Building and testing

Run `mise run os:build` with Podman or Docker to build and lint the image. Edit the [Containerfile](Containerfile) for system dependencies. Use a distrobox for one-off tools. The image omits weak dependencies to keep headless machines small, so list required libraries explicitly.

### Boot and installer checks

- Run `mise run os:boot-test <qcow2>` to boot a disposable copy with cloud-init and check the first-login hook offline. It needs QEMU with KVM, xorriso and jq. For an intentional live setup, set `BOOT_TEST_DOTFILES=jeremytondo/dotfiles`. This gives the VM the host's GitHub login and the dotfiles history watcher may push from the VM.
- Run `mise run os:installer --output <file>` to build an installer locally. It uses a privileged container. Pass `--fedora-iso` to reuse a downloaded netinstall ISO.
- Run `mise run os:install-test` to install on disposable QEMU disks and verify the resulting boot, partitions, account, SELinux labels and untouched second disk. It needs KVM, OVMF, Podman or Docker, jq and OpenSSL. Set `OVMF_CODE` and `OVMF_VARS` for nonstandard firmware paths. Check the interactive screens separately after installer changes.

### Verify reboot recovery on a disposable VM

Use a test-owned VM with a planned update, [OS permissions](../docs/setup.md#os-updates-over-the-api) and an authorized second machine. Never perform this check on a personal machine. Keep the VM process handle and record the expected image digest and channel.

1. From the second machine check `atelier --host "$vm" status --json` and `atelier --host "$vm" os status --json`. On the VM record `cat /proc/sys/kernel/random/boot_id` and `sudo -n bootc status --json`.
2. Submit exactly one `atelier --host "$vm" os update --reboot --no-wait --json`. Save the host and job IDs. Start `atelier --host "$vm" job wait "$id" --timeout 15m --json` and interrupt only that wait.
3. After reconnecting, verify the same host and read the original job. Compare CLI results with an independent `job.wait` RPC read on that machine. Stop if identity changes or history is missing.
4. On the console compare the new boot ID, booted digest and channel with the job's verification evidence. Record mismatches and unknown outcomes without submitting another change. Stop only the retained VM and remove test-owned disks. Keep sanitized live evidence separate from automated test results.

### Upgrading Fedora

Change the base tag in the Containerfile and update the version, ISO name and checksum in the [installer script](scripts/installer). Run the image and installation tests, then check interactive installation. Revisit these choices when upgrading Anaconda.

- The [kickstart](installer/atelier.ks) uses `ostreecontainer`. Fedora 44's newer `bootc` command omitted fstab entries and left user homes without SELinux labels.
- The [installer settings](installer/updates/) select XFS because Fedora's default btrfs root options fail with the image's composefs root.

## Releases

Publish only from `main` through the [OS release workflow](../.github/workflows/os-release.yml). The Monday schedule cuts a patch release. For an explicitly requested release, use `mise run os:release:dev` to refresh the test image or the appropriate patch, minor or major task for production. Try a Fedora upgrade on a disposable machine tracking `dev` before promoting it.

Production builds fetch packages again and can differ from the last dev build. Check both asset sizes against the release limit and verify the published qcow2, installer and checksums. Never move a production tag. Rerun a failed production workflow to resume the same version.
