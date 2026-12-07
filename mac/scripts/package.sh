#!/usr/bin/env bash
# Build the Atelier.app that ships: a Release build with the `atelier-mac` and
# Go `atelier` commands inside it, and the LaunchAgent that runs that `atelier`
# as the Mac's server, signed with Developer ID, notarized, stapled, and zipped
# into mac/dist/. App, both commands, and dist/release.json must name the same
# build, or nothing is produced. Publishing is another step; this uploads
# nothing.
#
# usage: mac/scripts/package.sh dev|stable VERSION BUILD [--skip-notarization]
#   CHANNEL  dev or stable (stamps the bundled `atelier` version accordingly)
#   VERSION  such as 0.3.0
#   BUILD    digits only; a dev release advances it every time
#
# Notarization reads ATELIER_APP_STORE_CONNECT_KEY_PATH, _KEY_ID, and
# _ISSUER_ID, which mac/scripts/with-signing.sh provides on a runner. An archive
# made with --skip-notarization is for looking at locally and must never be
# published; release.json says which kind it is.
set -euo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
die() {
  echo "package.sh: $*" >&2
  exit 1
}

usage='usage: mac/scripts/package.sh dev|stable VERSION BUILD [--skip-notarization]'
# Exactly, so that a mistyped option is refused rather than ignored.
[[ $# -eq 3 || ($# -eq 4 && $4 == --skip-notarization) ]] || die "$usage"
channel=$1
version=$2
build=$3
notarize=true
[[ $# -eq 4 ]] && notarize=false
[[ $version =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || die "VERSION must be like 0.3.0, not $version"
[[ $build =~ ^[0-9]+$ ]] || die "BUILD must be digits, not $build"
case $channel in
  dev) core_version="v$version-dev.$build" ;;
  stable) core_version="v$version" ;;
  *) die "expected dev or stable, not $channel" ;;
esac

identity=${ATELIER_SIGN_IDENTITY:-$(security find-identity -v -p codesigning |
  sed -n 's/.*"\(Developer ID Application: [^"]*\)".*/\1/p' | head -n 1)}
[[ -n $identity ]] || die 'no Developer ID Application identity in the keychain'
if $notarize; then
  for name in ATELIER_APP_STORE_CONNECT_KEY_PATH ATELIER_APP_STORE_CONNECT_KEY_ID ATELIER_APP_STORE_CONNECT_ISSUER_ID; do
    [[ -n ${!name:-} ]] || die "notarization needs $name"
  done
fi

dist="$root/dist"
stage="$dist/stage"
rm -rf "$dist"
mkdir -p "$stage"

# Build the Go binary before mutating Build.swift so Go's VCS metadata records
# a clean tree.
repo=$(cd "$root/.." && pwd -P)
go_built="$stage/atelier"
(
  cd "$repo"
  CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath \
    -ldflags "-s -w -X github.com/jeremytondo/atelier/internal/version.Version=$core_version" \
    -o "$go_built" ./cmd/atelier
)

# The build's name is compiled into the app and the command from this file.
# It is put back afterwards, so packaging leaves the checkout as it was.
identity_file="$root/Sources/Client/Build.swift"
saved=$(mktemp "${TMPDIR:-/tmp}/atelier-build-swift.XXXXXX")
cp "$identity_file" "$saved"
trap 'cp "$saved" "$identity_file"; rm -f "$saved"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
sed -i '' -E \
  -e "s/(static let version = )\"[^\"]*\"/\1\"$version\"/" \
  -e "s/(static let number = )\"[^\"]*\"/\1\"$build\"/" "$identity_file"
grep -q "static let version = \"$version\"" "$identity_file" || die 'could not write the version into Build.swift'
grep -q "static let number = \"$build\"" "$identity_file" || die 'could not write the build into Build.swift'

# Signed below, once the commands are inside, so the build itself signs ad hoc.
# SwiftPM's resource bundle targets, such as AtelierKit's, refuse a named
# certificate, so every target signs manually, as the app does.
xcodebuild build -project "$root/App/Atelier.xcodeproj" -scheme Atelier \
  -configuration Release -arch arm64 -derivedDataPath "$root/.build/xcode-release" \
  MARKETING_VERSION="$version" CURRENT_PROJECT_VERSION="$build" \
  CODE_SIGN_STYLE=Manual CODE_SIGN_IDENTITY=-
swift_build=(swift build --package-path "$root" --configuration release --arch arm64)
"${swift_build[@]}" --product atelier-mac
command_built="$("${swift_build[@]}" --show-bin-path)/atelier-mac"

app="$stage/Atelier.app"
ditto "$root/.build/xcode-release/Build/Products/Release/Atelier.app" "$app"
mkdir -p "$app/Contents/Helpers"
ditto "$command_built" "$app/Contents/Helpers/atelier-mac"
ditto "$go_built" "$app/Contents/Helpers/atelier"
rm -f "$go_built"
# The server's LaunchAgent, which the app registers with SMAppService and
# which runs Contents/Helpers/atelier. Only a build with that inside carries
# it, so the development build has none. Signing the app below seals it.
agent="$app/Contents/Library/LaunchAgents/dev.atelier.server.plist"
mkdir -p "$(dirname "$agent")"
ditto "$root/App/LaunchAgents/dev.atelier.server.plist" "$agent"
plutil -lint -s "$agent" || die 'the server LaunchAgent is not a valid plist'

# Inside out: the bundled commands and AtelierKit's resource bundle first, then
# the app that contains them.
codesign --force --options runtime --timestamp --identifier com.elevenideas.Atelier.cli \
  --sign "$identity" "$app/Contents/Helpers/atelier-mac"
codesign --force --options runtime --timestamp --identifier com.elevenideas.Atelier.core \
  --sign "$identity" "$app/Contents/Helpers/atelier"
while IFS= read -r -d '' bundle; do
  codesign --force --timestamp --sign "$identity" "$bundle"
done < <(find "$app/Contents/Resources" -maxdepth 1 -name '*.bundle' -print0)
codesign --force --options runtime --timestamp --sign "$identity" "$app"
codesign --verify --deep --strict "$app"

# One build, named the same across the app, atelier-mac, and bundled atelier.
plist="$app/Contents/Info.plist"
app_name="$(/usr/libexec/PlistBuddy -c 'Print :CFBundleShortVersionString' "$plist") ($(/usr/libexec/PlistBuddy -c 'Print :CFBundleVersion' "$plist"))"
command_name=$("$app/Contents/Helpers/atelier-mac" --version)
core_name=$("$app/Contents/Helpers/atelier" version | awk '/^Atelier Core / {print $3}')
[[ $app_name == "$version ($build)" ]] || die "the app names itself $app_name, not $version ($build)"
[[ $command_name == "$version ($build)" ]] || die "the command names itself $command_name, not $version ($build)"
[[ $core_name == "$core_version" ]] || die "the bundled atelier names itself $core_name, not $core_version"
[[ $(/usr/libexec/PlistBuddy -c 'Print :CFBundleIdentifier' "$plist") == com.elevenideas.Atelier ]] ||
  die 'the app does not have the released bundle identifier'
# The agent runs the atelier checked above, under the label `atelier server`
# and the cask's `uninstall launchctl:` know.
[[ $(/usr/libexec/PlistBuddy -c 'Print :Label' "$agent") == dev.atelier.server ]] ||
  die 'the server LaunchAgent does not have the label dev.atelier.server'
[[ $(/usr/libexec/PlistBuddy -c 'Print :BundleProgram' "$agent") == Contents/Helpers/atelier ]] ||
  die 'the server LaunchAgent does not run the bundled atelier'

if $notarize; then
  credentials=(--key "$ATELIER_APP_STORE_CONNECT_KEY_PATH" --key-id "$ATELIER_APP_STORE_CONNECT_KEY_ID"
    --issuer "$ATELIER_APP_STORE_CONNECT_ISSUER_ID")
  ditto -c -k --keepParent "$app" "$dist/submission.zip"
  xcrun notarytool submit "$dist/submission.zip" "${credentials[@]}" --wait --timeout 20m \
    --output-format json >"$dist/notarization.json" || {
    cat "$dist/notarization.json" >&2
    die 'notarization failed or timed out'
  }
  grep -q '"status" *: *"Accepted"' "$dist/notarization.json" || {
    cat "$dist/notarization.json" >&2
    die 'notarization was not accepted'
  }
  rm "$dist/submission.zip"
  xcrun stapler staple "$app"
  xcrun stapler validate "$app"
  spctl --assess --type execute --verbose=2 "$app"
fi

# Dev builds of one version differ only by build, so the archive is named by both.
asset="Atelier-$version-$build.zip"
ditto -c -k --keepParent "$app" "$dist/$asset"
sha256=$(shasum -a 256 "$dist/$asset" | cut -d ' ' -f 1)
cat >"$dist/release.json" <<JSON
{
  "version": "$version",
  "build": "$build",
  "asset": "$asset",
  "sha256": "$sha256",
  "notarized": $notarize
}
JSON
rm -rf "$stage"
echo "$dist/$asset"
