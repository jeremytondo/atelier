#!/usr/bin/env bash
# Print the Homebrew cask of one channel for one build. The two channels are
# the same app in the same place, so each names the other as a conflict and
# only one is installed at a time; they differ in name, in where the download
# is, and in what the other is called.
#
# The cask runs nothing of Atelier's and leaves quarantine to Homebrew, as
# official casks do. The command waits until the app's first launch is
# confirmed, so the caveats say to open Atelier first.
# Homebrew runs a cask's steps in a sandbox without the network, which counts
# Atelier's socket, so a step could not ask the running app anything.
#
# mise's brew-cask: installs the same cask, without the uninstall stanza or
# the caveats; see mac/docs/releases.md.
#
# usage: mac/scripts/cask.sh dev|stable VERSION BUILD SHA256
set -euo pipefail
[[ $# -eq 4 ]] || {
  echo 'usage: mac/scripts/cask.sh dev|stable VERSION BUILD SHA256' >&2
  exit 1
}
channel=$1 version=$2 build=$3 sha256=$4
[[ $version =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || {
  echo "cask.sh: VERSION must be like 0.3.0, not $version" >&2
  exit 1
}
[[ $build =~ ^[0-9]+$ ]] || {
  echo "cask.sh: BUILD must be digits, not $build" >&2
  exit 1
}
[[ $sha256 =~ ^[0-9a-f]{64}$ ]] || {
  echo "cask.sh: SHA256 must be 64 lowercase hex digits" >&2
  exit 1
}
case $channel in
  dev) token='atelier@dev' other='atelier' tag='mac/dev' ;;
  stable) token='atelier' other='atelier@dev' tag="mac/v#{version.csv.first}" ;;
  *)
    echo "cask.sh: expected dev or stable, not $channel" >&2
    exit 1
    ;;
esac
if [[ $channel == dev ]]; then
  note='This cask follows the newest development build; each one replaces the last.'
else
  note='Stable releases keep their versioned downloads.'
fi
cat <<CASK
cask "$token" do
  version "$version,$build"
  sha256 "$sha256"

  url "https://github.com/jeremytondo/atelier/releases/download/$tag/Atelier-#{version.csv.first}-#{version.csv.second}.zip"
  name "Atelier"
  desc "Keyboard-driven workspace: Desktops, numbered windows, Quick Apps, leader menu"
  homepage "https://github.com/jeremytondo/atelier/tree/main/mac"

  conflicts_with cask: "jeremytondo/tap/$other"
  depends_on arch: :arm64
  depends_on macos: :golden_gate

  app "Atelier.app"
  binary "#{appdir}/Atelier.app/Contents/Helpers/atelier-mac"
  binary "#{appdir}/Atelier.app/Contents/Helpers/atelier"

  # On an upgrade or an uninstall Homebrew takes the app's server out of
  # launchd, then quits a running Atelier, which finishes a command in progress
  # first; on an upgrade it opens the new one afterwards, which loads the new
  # server. See "On a Mac with Atelier.app" in docs/operations.md.
  uninstall launchctl: "dev.atelier.server",
            quit:      "com.elevenideas.Atelier"

  # The configuration in ~/.config/atelier is yours and is never removed.
  zap trash: "~/Library/Application Support/Atelier"

  caveats <<~EOS
    $note
    This cask installs Atelier.app along with the \`atelier\` and \`atelier-mac\` commands.
    Open Atelier once before using \`atelier-mac\`; until macOS confirms the
    app's first launch, the command waits.
    Atelier runs the Atelier server from inside the app, now and at every
    login. It listens on your tailnet itself, on :8443, so your other machines
    reach it. If an earlier Atelier pointed Tailscale Serve's :8443 at it, run
    \`atelier server install\` once, which turns that off.
    Your configuration and the window lists are kept through upgrades, channel
    changes, and uninstalling; \`atelier-mac config open\` opens the configuration.
    Run \`atelier-mac doctor\` after an upgrade. If Homebrew could not quit Atelier,
    it says the old build is still running, and \`atelier-mac restart\` puts that right.
  EOS
end
CASK
