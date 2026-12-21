#!/bin/bash
set -euo pipefail
cd "$(dirname "$0")"
work=$(mktemp -d)
trap 'rm -rf "$work"' EXIT
export HOME="$work/test home"
mkdir -m 700 "$HOME"

pin=$(./install.sh)
config="$HOME/.config/atelier"
helper="$config/mac-test-console"
[[ $(stat -f %Lp "$helper") == 700 ]]
codesign --verify --strict "$helper"
sum=$(shasum -a 256 "$helper")
[[ $pin == "\"helper_sha256\":\"${sum%% *}\"" ]]
[[ ! -e $config/mac-test.json ]]

# Fail after signing and verification, before the final rename.
printf 'previous helper\n' > "$helper"
cat > "$work/shasum" <<'EOF'
#!/bin/bash
touch "$HOME/hash-attempted"
exit 1
EOF
chmod +x "$work/shasum"
if PATH="$work:$PATH" ./install.sh > "$work/output"; then exit 1; fi
[[ -f $HOME/hash-attempted && ! -s $work/output && $(cat "$helper") == 'previous helper' ]]
[[ -z $(find "$config" -name '.console.*') ]]

mv "$helper" "$config/mac-test.json"
ln -s mac-test.json "$helper"
if ./install.sh > "$work/output"; then exit 1; fi
[[ ! -s $work/output && -L $helper && $(cat "$config/mac-test.json") == 'previous helper' ]]
