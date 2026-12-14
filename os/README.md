# Atelier OS

Atelier OS is a personal, headless, image-based Linux system for workstations and VMs, built on [Fedora bootc](https://docs.fedoraproject.org/en-US/bootc/). Machines run a released image, download new versions in the background, apply them when the developer chooses, and can roll back.

The image carries only the system. Development tools, mise itself, the [Atelier core](../README.md#the-atelier-core) and dotfiles live in the user's mise-managed environment. The one exception is a C toolchain, which mise can't provide. Machine details such as the hostname, user account and SSH keys come from provisioning: cloud-init on VMs, and the installer's questions on bare metal (see [Installing on bare metal](#installing-on-bare-metal)).

The image is public at `ghcr.io/jeremytondo/atelier-os`. It must never contain secrets, user accounts, SSH keys or hostnames.

## What's in the image

On top of `quay.io/fedora/fedora-bootc:44`, which already has openssh-server, podman, toolbox, sudo and NetworkManager:

- **Packages:** git, zsh, libatomic, `xterm-ghostty` terminfo, Tailscale, cloud-init, qemu-guest-agent, distrobox, firewalld and qrencode.
- **Browser libraries:** the system libraries Playwright's Chromium needs, such as nss, at-spi2, cups-libs, libgbm, pango and fontconfig. Playwright downloads the browser itself into the user's home directory, so the image has no browser.
- **C toolchain:** gcc, g++, make and pkg-config, for building native code such as Rust crates. When a build needs a library's headers, add its `-devel` package to the `Containerfile`.
- **Shell:** zsh is the default login shell for new users.
- **First-login setup:** the `atelier-setup` bootstrap, and a login hook that starts it. See [Setting up a new machine](#setting-up-a-new-machine).
- **SSH:** key authentication only. Password authentication and root login are rejected.
- **SELinux:** enforcing, with `virt_qemu_ga_read_nonsecurity_files` on.
- **ptrace:** `kernel.yama.ptrace_scope = 1`.
- **Firewall:** the default zone (`public`) accepts SSH only. The Tailscale interface is in the `trusted` zone. VMs opt out through cloud-init.
- **Updates:** the bootc update timer downloads new versions but never applies them or reboots.
- **Root filesystem:** XFS, for disk images and `bootc install`. In VMs, it grows to fill the disk at boot.

cloud-init and qemu-guest-agent stay inactive on bare metal. Tailscale runs everywhere. First-login setup offers to join the tailnet on bare metal. VMs can join manually.

Check this machine’s OS image and CLI build with `atelier -S local version`.

```console
$ atelier -S local version
Atelier CLI  vX.Y.Z
Atelier OS   vX.Y.Z
```

Production images report `vX.Y.Z`. `dev` images report `dev-<commit>`. `atelier os status` and `bootc status` show it too, and `grep IMAGE_VERSION /etc/os-release` works before setup has installed the core.

## Releases

Releases are cut by one GitHub Actions workflow, `OS release`, dispatched from mise:

| Command | Result |
| -- | -- |
| `mise run os:release:dev` | Builds `main` and pushes it as `:dev`. |
| `mise run os:release:dev --ref <branch>` | Builds a pushed branch as `:dev`. |
| `mise run os:release:patch` | Cuts the next patch release from `main`. |
| `mise run os:release:minor` | Cuts the next minor release. |
| `mise run os:release:major` | Cuts the next major release. |

A production release does the following:

1. It computes the next version from the repository's `os/vX.Y.Z` tags.
2. It builds the image from that commit.
3. It builds a qcow2 disk image from it with [image-builder](https://github.com/osbuild/image-builder) (built from a local `:stable` tag so machines created from it track `:stable`, compressed inside qcow2 so Proxmox can import it directly) and builds the bare-metal installer ISO, `atelier-os-installer-vX.Y.Z.iso`.
4. It checks both the qcow2 and the installer ISO against GitHub's 2 GiB release-asset limit. Over the limit, the run fails before anything is published. From 90% of the limit, it warns. The run summary shows both sizes either way.
5. It tags the commit `os/vX.Y.Z` and pushes the image as `:vX.Y.Z`.
6. It moves `:stable` to the new image.
7. It creates a GitHub Release with the qcow2, the installer ISO, and their `.sha256` checksums.

`dev` builds produce no qcow2, installer ISO, git tag or GitHub Release.

Git tags carry the `os/` prefix because each part of Atelier is released separately. Image tags and the version a machine reports don't, so they read `vX.Y.Z`.

Up to v0.1.7, this image was called AtelierOS (`ghcr.io/jeremytondo/atelieros`, plain `vX.Y.Z` tags); from v0.2.0 to v0.2.10 it was Atelier for Linux (`ghcr.io/jeremytondo/atelier-linux`, `linux/vX.Y.Z` tags). Those earlier releases stay as they were, and `os/v*` continues the version chain from there.

A production release rebuilds the image from its commit rather than retagging `:dev`, so it may include Fedora updates newer than the last `dev` build.

Production tags, images and releases are never moved, edited or deleted. If a production run fails, re-run it: it resumes the same version rather than skipping to the next one.

Every Monday the workflow cuts a patch release from `main`, so Fedora's updates reach `:stable` without anyone remembering. GitHub disables scheduled workflows after 60 days without repository activity. If the weekly releases stop, re-enable `OS release` in the Actions tab.

To check the image locally before releasing, run `mise run os:build`. It builds with podman or docker and runs `bootc container lint`.

To check a qcow2, run `mise run os:boot-test <qcow2>`. It boots a throwaway copy in qemu the way Proxmox would, then checks over SSH that it tracks `:stable`, that cloud-init finished cleanly, that the root grew to fill the disk, and the image's settings. It also checks that SSH commands and scp never start first-login setup, while a login with a terminal does. It needs qemu with KVM, xorriso and jq.

The default test works offline. In a temporary home in the VM, it runs `atelier-setup --token-stdin` with stand-ins for mise and the core. It checks that setup clears `ATELIER_HOST` and `ATELIER_SERVER` and passes the arguments and test token through unchanged.

To run first-login setup for real as well, name the dotfiles repository (setup's default, here spelled out):

```sh
BOOT_TEST_DOTFILES=jeremytondo/dotfiles mise run os:boot-test <qcow2>
```

The VM's user then has the host's user name, since the dotfiles declare their owner's account. It logs in with the host's gh login, adopts the dotfiles, and checks that `atelier version` runs from the tools they list and names the image, and that `atelier os status --direct` reads bootc and names the booted version. These use the core release the dotfiles list, so a new core command is checked once it's released. The dotfiles' history watcher may push from the VM until it stops.

## Installing on bare metal

Each release includes an installer ISO, `atelier-os-installer-vX.Y.Z.iso`. It's Fedora's netinstall ISO with a short kickstart built in. The kickstart only names the image, so Fedora's installer, Anaconda, installs Atelier OS and asks for everything else on its usual screens. Its screens say Fedora 44, since it's Fedora's installer.

1. Download the installer from the latest release. Write it to a USB stick, or attach it as virtual media through the machine's remote management.
2. Connect the machine to a wired network, and boot the installer with UEFI. After 10 seconds it starts **Install Atelier OS** on its own.
3. Choose a language, then fill in the summary:
   - **Installation Destination:** choose the disk. Automatic partitioning makes an EFI partition, `/boot` and one XFS root, like the qcow2. A disk that's already in use needs **Free up space** to make room.
   - **User Creation:** your user and password. Leave it an administrator, so it can use sudo.
   - **Network & Host Name:** the hostname. Otherwise it's `fedora`.
   - **Time & Date:** the timezone.

   Root stays disabled. Choose **Begin Installation**. The installer downloads `:stable`, about 1.3 GB, and installs it.
4. Choose **Reboot System**, and remove the stick or detach the ISO.
5. Log in at the console with your password and complete [first-login setup](#setting-up-a-new-machine).

The installed machine tracks `:stable`, like one made from the qcow2.

### Installing with no questions

For a machine installed by script, write a complete kickstart for it and build it into an installer ISO of its own:

```sh
mise run os:kickstart --hostname ws1 --disk nvme0n1 --output ws1.ks
mise run os:installer --kickstart ws1.ks --output ws1.iso
```

- `--disk` is the disk to erase, as the installer names it. No other disk is touched. A name from `/dev/disk/by-id`, such as `disk/by-id/nvme-Samsung_SSD_990_PRO_2TB_S7KHNJ0X123456`, can't pick the wrong disk.
- `os:kickstart` asks twice for the user's password, which is for sudo and the console. SSH takes keys only.
- The user is the one running the task. `--user` names another.
- The SSH keys are the ones on the GitHub account gh is logged in as. `--github LOGIN` names another account, and `--ssh-keys FILE` reads them from a file.
- The timezone is this machine's. `--timezone` names another.

The ISO installs as soon as it boots: it erases the disk, installs `:stable` and powers off. Detach it, then power on. Keep it to the machine it was made for. Both files hold the password's hash, so keep them out of the repository, and delete them once the machine is installed.

### Building the installer

A production release builds the installer by running `sudo os/scripts/installer --output <file>` directly; locally, run `mise run os:installer --output <file>`. The script downloads Fedora's netinstall ISO once into `~/.cache/atelier` and checks it against its pinned checksum. `--fedora-iso` uses one already downloaded. It runs Fedora's `mkksiso` in a privileged container, so it needs podman or docker.

The installer adds two things to Fedora's ISO:

- **`os/installer/atelier.ks`**, the kickstart. It installs the image with Anaconda's `ostreecontainer` command, as [Fedora's bootc docs](https://docs.fedoraproject.org/en-US/bootc/bare-metal/) and Universal Blue's installers do. Fedora 44's newer `bootc` command writes no `/etc/fstab`, so `/boot` and `/home` aren't mounted, and it leaves the users' homes without SELinux labels.
- **`os/installer/updates/`**, Anaconda's settings, added as an updates image. They make automatic partitioning lay out an EFI partition, `/boot` and one XFS root, the layout of Fedora's bootc docs and the qcow2. Fedora's default is btrfs, whose root options can't be applied to the image's composefs root, so `systemd-remount-fs` fails at every boot. Universal Blue sets the same Anaconda storage settings for its installers, in its own profile.

To check a change, run `mise run os:install-test`. It builds an installer with a kickstart from `os:kickstart`, and in qemu under UEFI, boots it with nothing else attached, the way a real machine does. It then boots the installed disk and checks it over SSH:

- that it tracks `:stable` and can check it for updates;
- the hostname, timezone and user;
- the home directory's SELinux labels, the sudo password and the locked root account;
- the XFS root on the named disk, `/boot` on its own partition and the EFI partition at `/boot/efi`;
- that no units failed, and that a second disk is left untouched.

It needs qemu with KVM, edk2's OVMF firmware, podman or docker, jq and openssl. Set `OVMF_CODE` and `OVMF_VARS` if the firmware isn't in `/usr/share/edk2/x64/`. The interactive screens aren't tested automatically. Check them by hand after changing `atelier.ks` or Anaconda's settings.

## Setting up a new machine

The first interactive login at the console or over SSH starts `atelier-setup`. It installs mise in your home directory, installs gh and the core through mise, then runs `atelier setup`. The core updates independently of the image with `mise upgrade`.

Follow [Atelier OS setup](../docs/setup.md#on-atelier-os) for GitHub login, SSH keys and Tailscale enrollment. For an unattended VM, see [sharing a GitHub login](../docs/setup.md#github-scopes). SSH commands, scp, sftp and remote editors skip the login hook.

An interrupted setup leaves you in a plain shell. Run `atelier-setup` to retry or log in interactively again.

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

The examples below assume `ATELIER_SERVER` is unset. Use `-S local` to override a configured peer.

Machines follow `:stable`. Every 8 hours or so, the update timer downloads any newer version without applying it. To see what the machine runs, use `atelier os status`.

```console
$ atelier os status
Channel          stable
Booted           vX.Y.Z
Downloaded       vX.Y.(Z+1)
Rollback         vX.Y.(Z-1)
Reboot required  false
```

Both local and remote commands use the selected server, which needs the sudoers rule in [OS updates over the API](../docs/setup.md#os-updates-over-the-api). Use `atelier -S <host> os status` to check another machine.

Run `atelier os update` to stage the downloaded update for the next boot. If no update is waiting, it downloads one first. A download left unapplied is discarded at reboot and downloaded again afterwards. Once staged, the new version appears under `Staged` and `Reboot required` becomes `true`.

Updates, switches and rollbacks stage by default. Add `reboot=true` to reboot into a change immediately, or use `atelier os reboot` to request a reboot now, even if nothing is staged. These commands never ask for confirmation.

The CLI waits for the job unless you pass `--no-wait`. After a disconnect, use `atelier -S "$host" job wait job_id="$id" timeout=24h --json` on the original machine for updates, switches and rollbacks. For a standalone reboot, use `timeout=15m`. Inspect the boot IDs, deployment digests and channel in `verification`. A version label alone cannot verify a reboot. See [job recovery](../docs/jobs.md) for lost replies and partial effects.

### Local recovery

If the server is stopped or lacks sudo access, run `atelier -S local os status --direct` to inspect this machine. All five OS commands accept `--direct` for local use only. Direct mode runs bootc through sudo without contacting a server. It can prompt for a password on an interactive terminal. With `--json` or noninteractive input it uses `sudo -n` and fails if a password is needed. Check for work still in progress before making another change.

Updates and rollbacks never touch home directories, mise tools or project files.

## Rolling back

To return to the previous version, run:

```sh
atelier os rollback
```

The rollback takes effect at the next boot unless you pass `reboot=true`. The update timer then downloads the newer version again, and `atelier os update` would bring it back.

bootc keeps one previous version. To go back further, or to stay on an older version, switch to a specific release:

```sh
atelier os switch channel=v1.2.3
```

That machine then stays on `v1.2.3`. Switch back to `stable` to resume updates.

## Switching channels

To test a `dev` build on one machine, run:

```sh
atelier os switch channel=dev
```

To return to `:stable`, run:

```sh
atelier os switch channel=stable
```

`atelier os status` shows the channel. A switch downloads and stages the channel's image for the next boot.

## Without the core

If the core is missing or broken, you can use bootc directly. The commands with `--apply` request a reboot.

| Task | Command |
| -- | -- |
| See what the machine runs | `sudo bootc status` |
| Apply the downloaded update | `sudo bootc upgrade --from-downloaded --apply` |
| Download and apply an update | `sudo bootc upgrade --apply` |
| Roll back | `sudo bootc rollback --apply` |
| Switch channels | `sudo bootc switch --apply ghcr.io/jeremytondo/atelier-os:<channel>` |

## Adding a system package

System packages are never installed on a running machine. dnf refuses to install on bootc anyway.

1. Add the package to the `dnf -y install` list in the `Containerfile`.
2. Run `mise run os:build` to check that it builds and lints.
3. Commit and push, then run `mise run os:release:dev`.
4. Switch a machine to `:dev` with `atelier os switch channel=dev`, and check the change.
5. Run `mise run os:release:patch`, and switch the test machine back to `:stable`.

Weak dependencies are left out of the image, since on a headless machine they're desktop pieces such as PipeWire and Vulkan drivers. If a package needs one of them, add it to the `Containerfile` by name. Watch the qcow2 size in the release summary: GitHub refuses release assets over 2 GiB.

For a one-off tool, use a distrobox container instead, for example an Arch container with the AUR. For a temporary experiment, `sudo bootc usr-overlay` makes `/usr` writable until the next reboot.

## Upgrading Fedora

A new Fedora major version is a change to the base tag in the `Containerfile`, for example from `fedora-bootc:44` to `fedora-bootc:45`.

1. Change the tag, and run `mise run os:build`.
2. Release it to `:dev` and test it on one machine.
3. Point `os/scripts/installer` at the new release's netinstall ISO: its Fedora version, name and checksum. Run `mise run os:install-test`, and check the interactive install by hand.
4. Cut a production release. `mise run os:release:minor` makes the jump visible in the version number.

Machines receive it through the normal update path. If the new version misbehaves, `atelier os rollback` returns to the previous Fedora.

## Files

Paths are from the repository root.

| Path | Purpose |
| -- | -- |
| `os/Containerfile` | The image: packages, configuration and the release marker |
| `os/system_files/` | Files copied into the image's root, including the `atelier-setup` bootstrap and its login hook |
| `os/scripts/boot-test` | The qemu boot test behind `mise run os:boot-test` |
| `os/installer/` | The installer's kickstart and Anaconda's settings |
| `os/scripts/installer` | Builds the installer ISO, behind `mise run os:installer` |
| `os/scripts/kickstart` | Writes a complete kickstart for one machine, behind `mise run os:kickstart` |
| `os/scripts/install-test` | The qemu install test behind `mise run os:install-test` |
| `mise.toml` | The `os:` build, test, installer and release tasks |
| `.github/workflows/os-release.yml` | The release workflow and its weekly schedule |
