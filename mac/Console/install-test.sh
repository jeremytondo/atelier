#!/bin/bash
set -euo pipefail
export PATH=/usr/bin:/bin:/usr/sbin:/sbin
unset CDPATH
cd -- "$(dirname "$0")"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export HOME="$work/test home"
mkdir -m 700 "$HOME"

pin=$(./install.sh)
config="$HOME/.config/atelier"
helper="$config/mac-test-console"
[[ $(stat -f %Lp "$helper") == 700 ]]
codesign --verify --strict "$helper"
codesign --display --entitlements - --xml "$helper" |
    plutil -convert json -o - - |
    jq -e '. == {"com.apple.security.virtualization": true}' >/dev/null
sum=$(shasum -a 256 "$helper")
[[ $pin == "\"helper_sha256\":\"${sum%% *}\"" ]]
[[ ! -e $config/mac-test.json ]]

# Missing entitlements must stop signing before the final rename.
printf 'previous helper\n' > "$helper"
cp install.sh Console.swift "$work/"
if "$work/install.sh" > "$work/output"; then exit 1; fi
[[ ! -s $work/output && $(cat "$helper") == 'previous helper' ]]
[[ -z $(find "$config" -name '.console.*') ]]

mv "$helper" "$config/mac-test.json"
ln -s mac-test.json "$helper"
if ./install.sh > "$work/output"; then exit 1; fi
[[ ! -s $work/output && -L $helper && $(cat "$config/mac-test.json") == 'previous helper' ]]
