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

## Compare or repeat

Create one VM per macOS version, side by side. To reuse a prepared VM, `vm.save` it as an image and pass `image` to `vm.create`. Installed apps and the permissions you granted come along.

`vm.delete` it when finished. Otherwise it expires after 24 hours. `vm.extend` changes that. A restart of Atelier leaves running VMs alone.
