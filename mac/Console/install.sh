#!/bin/bash
# Owner setup only. Keep the previous helper until the replacement is ready.
set -euo pipefail
umask 077
export PATH=/usr/bin:/bin:/usr/sbin:/sbin
unset CDPATH
cd -- "$(dirname "$0")"

refuse() {
    echo "Unsafe console install path: $1" >&2
    exit 1
}

[[ ${HOME:-} == /* && $HOME != */ ]] || refuse HOME
config="$HOME/.config/atelier"
for dir in "$HOME" "$HOME/.config" "$config"; do
    [[ ! -L $dir ]] || refuse "$dir"
    if [[ ! -e $dir && $dir != "$HOME" ]]; then
        mkdir "$dir"
    fi
    [[ -d $dir && -O $dir ]] || refuse "$dir"
    mode=$(stat -f %Lp "$dir")
    (( (8#$mode & 022) == 0 )) || refuse "$dir"
done
dest="$config/mac-test-console"
if [[ -L $dest || -e $dest ]]; then
    [[ ! -L $dest && -f $dest && -O $dest && $(stat -f %l "$dest") == 1 ]] || refuse "$dest"
fi

work=$(mktemp -d "$config/.console.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
helper="$work/mac-test-console"
xcrun swiftc -swift-version 5 -parse-as-library -O Console.swift -o "$helper"
chmod 700 "$helper"
codesign --force --sign - --entitlements Console.entitlements.plist "$helper"
codesign --verify --strict "$helper"
sum=$(shasum -a 256 < "$helper")
pin=${sum%% *}
[[ $pin =~ ^[0-9a-f]{64}$ ]] || { echo 'Invalid helper digest' >&2; exit 1; }

mv -f "$helper" "$dest"
printf '"helper_sha256":"%s"\n' "$pin"
