# Atelier's test VM

Current image: `atelier-273-v1`. `atelier skill show mac-vm` explains how to use or rebuild it.

After `setup.sh`, on screen:

1. Open Atelier with `/usr/bin/open`. In System Settings → Privacy & Security → System & App Protection Override, press **+**, choose Atelier under Recently Requested, then **Override System Protections**. Choosing single apps isn't enough to switch Desktops.
2. Do the same for a signed branch build, which macOS treats as a different app (`com.elevenideas.Atelier.dev`). `mac/scripts/build-app.sh` makes one on a Mac with the development certificate. Run `atelier mac quit` before opening it, and remove it afterwards.
3. Add two Desktops in Mission Control, for three in total.

Before saving, `atelier doctor` should show Accessibility, Login Items and Space order as ok, and `atelier mac space focus --desktop 2` should switch. Missing Tailscale and `gh` are expected.

To test a branch build, quit the installed app and open the build from the home folder. The installed app's server keeps running for the `atelier` command.
