# Use a throwaway Mac VM

The VM holds no personal data or accounts and Atelier deletes it when it expires. Inside it, run anything and grant any permission without asking. This never extends to a real Mac, where only its user grants permissions. Don't sign in to accounts or copy secrets into a VM.

Networking is on by default. The VM can then reach the Mac's network, including its tailnet as that Mac. For software you don't trust, create it with `"network":"offline"`.

## Run one

Replace HOST with an Apple silicon Mac from `atelier hosts`. `atelier --host HOST api describe METHOD` has every parameter.

```sh
atelier --host HOST api call vm.list --json
atelier --host HOST api call vm.create '{"name":"try-273","macos":"27.3"}' --json
atelier --host HOST job wait JOB_ID --timeout 60m --json
```

A new macOS version downloads about 31 GB first. A Mac runs two macOS VMs at most, counting any that Atelier didn't start.

## Work in it

- `vm.exec` runs commands as `admin`, with passwordless `sudo`. Set `--request-timeout` above `timeout_seconds`. If the reply is lost, so is the output, so send long work to a file.
- Commands run outside the desktop session. For anything that needs the window server, prefix `sudo launchctl asuser 501 sudo -u admin`.
- `vm.write` and `vm.read` copy files in 512 KiB chunks. Pass large parameters from a file with `@params.json`. For anything big, `atelier cp` it to the Mac or have the VM download it.
- Open apps on the desktop with `vm.exec` and `/usr/bin/open`.
- `vm.screenshot` returns a JPEG. Save it with `jq -r .jpeg | base64 -d > screen.jpg` and look at it.
- `vm.input` clicks and types at screenshot coordinates. It works on permission prompts and System Settings. The password is `admin`. Take a screenshot after each step that changes the screen.
- Typing runs at about 20 characters a second, so set `--request-timeout` for more than a few words or for long waits. Paste long text instead: send it to `pbcopy` with `vm.exec`, then press `cmd+v`.
- Screenshots and input use the VM's own Screen Sharing, so leave it on. If Atelier restarts, the VM shows a notice that takes the keyboard focus. Click the window again before typing.

## Compare or repeat

Create one VM per macOS version, side by side.

When an app needs the same setup for every test, reuse a saved image that already has it. Keep the setup steps in the app's repository, so any agent can rebuild the image:

- `vm/setup.sh` installs what the app needs, run with `vm.exec`. Leave out the build under test.
- `vm/README.md` names the current image, such as `example-27.3-v1`, and lists the permissions to grant on screen and how to check them.

1. If `vm.list` has the image the README names, pass it as `image` to `vm.create`.
2. Otherwise create a VM from `macos`, follow `vm/`, then `vm.save` it under that name. Installed apps and the permissions you granted come along.
3. Install the build under test in the new VM, and `vm.delete` the VM when finished.

When the setup changes, change the name in the README to `v2` instead of replacing the image.

## Cleaning up

A VM expires after 24 hours unless `vm.extend` changes that. Atelier deletes downloaded and saved images that go unused for 14 days, so never keep the only copy of anything in one. A restart of Atelier leaves running VMs alone.
