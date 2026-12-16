# Atelier OS

Headless [Fedora bootc](https://docs.fedoraproject.org/en-US/bootc/) image (`ghcr.io/jeremytondo/atelier-os`) for workstations and VMs. Keep credentials, user accounts, SSH keys and hostnames out of the image; supply them via the installer or cloud-init, then log in interactively to run `atelier-setup`.

## Install

- **Bare metal:** Download an `os/v*` installer ISO + SHA-256 checksum from GitHub Releases and boot with UEFI.
- **VM:** Import the release qcow2 disk and supply hostname, admin account and SSH keys via cloud-init.
- **Unattended ISO (erases the target disk on boot — verify hardware and prefer `disk/by-id/...`):**

```sh
mise run os:kickstart --hostname ws1 --disk nvme0n1 --output ws1.ks
mise run os:installer --kickstart ws1.ks --output ws1.iso
```

Both generated files contain the password hash; never commit them and delete after use.

## OS updates over the API

Granting this lets local callers, personal peers and authorized managers change the OS and reboot the machine. With sudo 1.9.10+, run `sudo visudo -f /etc/sudoers.d/atelier-os` (replace `<user>`, keep on one line):

```
<user> ALL=(root) NOPASSWD: /usr/bin/bootc status --json, /usr/bin/bootc upgrade --download-only, /usr/bin/bootc upgrade --from-downloaded, /usr/bin/bootc upgrade --from-downloaded --apply, /usr/bin/bootc rollback, /usr/bin/bootc rollback --apply, /usr/bin/systemctl reboot, /usr/bin/bootc ^switch --download-only ghcr\.io/jeremytondo/atelier-os:(stable|dev|v[0-9]+\.[0-9]+\.[0-9]+)$
```

See `atelier os --help` for update, switch, rollback and `--direct` commands.

## Without the core

Break-glass `bootc` commands when `atelier` is missing or broken (`--apply` reboots immediately):

| Task | Command |
| --- | --- |
| Status | `sudo bootc status` |
| Apply downloaded update | `sudo bootc upgrade --from-downloaded --apply` |
| Download and apply | `sudo bootc upgrade --apply` |
| Roll back | `sudo bootc rollback --apply` |
| Switch channels | `sudo bootc switch --apply ghcr.io/jeremytondo/atelier-os:<channel>` |

## Revoking GitHub access

`gh auth logout` only removes the local copy. To revoke one token (invalidates all `--token-stdin` copies of that token):

```sh
gh auth token | jq -Rc '{credentials: [.]}' |
  curl -fsS -X POST https://api.github.com/credentials/revoke \
    -H 'Accept: application/vnd.github+json' --data @-
```
