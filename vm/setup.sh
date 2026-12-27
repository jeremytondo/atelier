#!/bin/bash
# Prepare a throwaway macOS VM for testing Atelier. Run it inside the VM with
# vm.exec, then follow vm/README.md for what has to be done on screen.
set -euo pipefail
[[ $(id -un) == admin && $(sysctl -n kern.hv_vmm_present) == 1 ]] ||
  { echo 'Run this only inside a throwaway VM.' >&2; exit 1; }

# The published dev build. Its signature is what macOS ties the permission to,
# so later released builds keep it.
url=$(curl -fsSL https://api.github.com/repos/jeremytondo/atelier/releases/tags/mac/dev |
  plutil -extract assets.0.browser_download_url raw -o - -)
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
curl -fsSL -o "$work/Atelier.zip" "$url"
ditto -xk "$work/Atelier.zip" "$work"
codesign --verify --deep --strict "$work/Atelier.app"
rm -rf /Applications/Atelier.app
mv "$work/Atelier.app" /Applications/
sudo mkdir -p /usr/local/bin
sudo ln -sf /Applications/Atelier.app/Contents/Helpers/atelier /usr/local/bin/atelier

# Atelier needs Spaces to stay in Mission Control order.
defaults write com.apple.dock mru-spaces -bool false
killall Dock || true
