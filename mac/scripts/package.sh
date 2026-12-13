#!/usr/bin/env bash
# Build the Atelier.app that ships: a Release build with the private update
# helper and Go `atelier` inside it, and the LaunchAgent that runs that `atelier`
# as the Mac's server, signed with Developer ID, notarized, stapled, and zipped
# into mac/dist/.
#
# The Mac app, its helper, and dist/release.json carry the Mac version and
# monotonic commit-count build on the mac/v* line. The bundled `atelier` binary
# carries its own version on the core/v* line, recorded separately in Build.core
# and dist/release.json:
#   - stable: fetches and SHA-256 verifies the newest released core/vX.Y.Z
#     darwin/arm64 binary from GitHub Releases (failing loudly if incomplete).
#   - dev: builds `./cmd/atelier` from HEAD stamped with core-version.sh dev.
#
# Publishing is another step; this uploads nothing.
#
# usage: mac/scripts/package.sh dev|stable VERSION BUILD [--skip-notarization] [--verified-core-sha256 SHA256]
#   CHANNEL  dev or stable (selects how the bundled `atelier` is obtained)
#   VERSION  Mac app version, such as 0.3.0
#   BUILD    digits only (monotonic commit count of HEAD)
#   --verified-core-sha256 SHA256
#            stable only: require the fetched atelier binary to match a SHA-256
#            already verified by running `atelier version` in a credential-free
#            job, so the downloaded binary is never executed with signing
#            credentials in reach.
#
# Notarization reads ATELIER_APP_STORE_CONNECT_KEY_PATH, _KEY_ID, and
# _ISSUER_ID, which mac/scripts/with-signing.sh provides on a runner. An archive
# made with --skip-notarization is for looking at locally and must never be
# published; release.json says which kind it is.
set -euo pipefail
scripts=$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)
root=$(cd "$scripts/.." && pwd -P)
repo=$(cd "$root/.." && pwd -P)
die() {
  echo "package.sh: $*" >&2
  exit 1
}

usage='usage: mac/scripts/package.sh dev|stable VERSION BUILD [--skip-notarization] [--verified-core-sha256 SHA256]'
[[ $# -ge 3 ]] || die "$usage"
channel=$1
version=$2
build=$3
shift 3
notarize=true
verified_core_sha256=''
while [[ $# -gt 0 ]]; do
  case $1 in
    --skip-notarization)
      notarize=false
      shift
      ;;
    --verified-core-sha256)
      [[ $# -ge 2 ]] || die "$usage"
      verified_core_sha256=$2
      shift 2
      ;;
    *)
      die "$usage"
      ;;
  esac
done
[[ $version =~ ^(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] || die "VERSION must be like 0.3.0, not $version"
[[ $build =~ ^[0-9]+$ ]] || die "BUILD must be digits, not $build"
[[ $channel == dev || $channel == stable ]] || die "expected dev or stable, not $channel"
if [[ -n $verified_core_sha256 ]]; then
  [[ $channel == stable ]] || die '--verified-core-sha256 is only valid for stable releases'
  [[ $verified_core_sha256 =~ ^[0-9a-f]{64}$ ]] || die "invalid --verified-core-sha256: $verified_core_sha256"
fi

core_version=$("$scripts/core-version.sh" "$channel")
if [[ $channel == stable ]]; then
  [[ $core_version =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$ ]] ||
    die "unexpected stable core version: $core_version"
else
  [[ $core_version =~ ^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)(-dev\.[1-9][0-9]*\+[0-9a-f]{7,40})?$ ]] ||
    die "unexpected dev core version: $core_version"
fi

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

# Obtain the bundled Go binary before mutating Build.swift so Go's VCS metadata
# on dev builds records a clean tree, and verify its identity before building,
# signing, or notarizing.
go_built="$stage/atelier"
if [[ $channel == stable ]]; then
  "$scripts/fetch-core.sh" "$core_version" "$go_built"
else
  if ! git -C "$repo" diff --quiet || ! git -C "$repo" diff --cached --quiet; then
    echo 'package.sh: warning: building local dev core from a dirty working tree' >&2
  fi
  (
    cd "$repo"
    CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 go build -trimpath \
      -ldflags "-s -w -X github.com/jeremytondo/atelier/internal/version.Version=$core_version" \
      -o "$go_built" ./cmd/atelier
  )
fi
if [[ -n $verified_core_sha256 ]]; then
  actual_core_sha256=$(shasum -a 256 "$go_built" | awk '{print tolower($1)}')
  [[ $actual_core_sha256 == "$verified_core_sha256" ]] ||
    die "fetched atelier SHA-256 ($actual_core_sha256) does not match pre-verified digest ($verified_core_sha256)"
else
  core_name=$("$scripts/binary-version.sh" "$go_built")
  [[ $core_name == "$core_version" ]] || die "the bundled atelier names itself $core_name, not $core_version"
fi

# The team that signs with $identity, as codesign records it: the
# certificate's OU, which an identity's name does not always give (an Apple
# Development name ends with the person's ID, not the team's). The app runs
# an update only when that team signed it. The probe is a copy of the
# atelier just built, signed without a timestamp, so nothing leaves the Mac.
probe="$stage/atelier-team-probe"
cp "$go_built" "$probe"
if ! signed=$(codesign --force --timestamp=none --sign "$identity" "$probe" 2>&1); then
  rm -f "$probe"
  die "could not sign with $identity: $signed"
fi
details=$(codesign -dv "$probe" 2>&1) || true
rm -f "$probe"
team=$(sed -n 's/^TeamIdentifier=//p' <<<"$details")
[[ $team =~ ^[A-Z0-9]{10}$ ]] || die "could not tell which team $identity signs for: $details"
# What the app holds an update to, Developer ID by that team; see
# InstalledBuild.requirement.
developer_id='certificate 1[field.1.2.840.113635.100.6.2.6] exists and certificate leaf[field.1.2.840.113635.100.6.1.13] exists'

# The build's name, bundled core version and signing team are compiled into
# the app and the command from this file. It is put back afterwards, so packaging leaves the
# checkout as it was.
identity_file="$root/Sources/Client/Build.swift"
saved=$(mktemp "${TMPDIR:-/tmp}/atelier-build-swift.XXXXXX")
cp "$identity_file" "$saved"
trap 'cp "$saved" "$identity_file"; rm -f "$saved"' EXIT
trap 'exit 130' INT
trap 'exit 143' TERM
sed -i '' -E \
  -e "s/(static let version = )\"[^\"]*\"/\1\"$version\"/" \
  -e "s/(static let number = )\"[^\"]*\"/\1\"$build\"/" \
  -e "s/(static let core = )\"[^\"]*\"/\1\"$core_version\"/" \
  -e "s/(static let team = )\"[^\"]*\"/\1\"$team\"/" "$identity_file"
grep -Fq "static let version = \"$version\"" "$identity_file" || die 'could not write the version into Build.swift'
grep -Fq "static let number = \"$build\"" "$identity_file" || die 'could not write the build into Build.swift'
grep -Fq "static let core = \"$core_version\"" "$identity_file" || die 'could not write the core version into Build.swift'
grep -Fq "static let team = \"$team\"" "$identity_file" || die 'could not write the team into Build.swift'

# Signed below, once the commands are inside, so the build itself signs ad hoc.
# SwiftPM's resource bundle targets, such as AtelierKit's, refuse a named
# certificate, so every target signs manually, as the app does.
xcodebuild build -project "$root/App/Atelier.xcodeproj" -scheme Atelier \
  -configuration Release -arch arm64 -derivedDataPath "$root/.build/xcode-release" \
  MARKETING_VERSION="$version" CURRENT_PROJECT_VERSION="$build" \
  CODE_SIGN_STYLE=Manual CODE_SIGN_IDENTITY=-
swift_build=(swift build --package-path "$root" --configuration release --arch arm64)
"${swift_build[@]}" --product AtelierSupport
helper_built="$("${swift_build[@]}" --show-bin-path)/AtelierSupport"

app="$stage/Atelier.app"
ditto "$root/.build/xcode-release/Build/Products/Release/Atelier.app" "$app"
mkdir -p "$app/Contents/Helpers" "$app/Contents/Resources"
# Older apps verify this exact path and signing identifier before "restart".
# Only the core is linked onto PATH by the cask.
ditto "$helper_built" "$app/Contents/Helpers/atelier-mac"
ditto "$go_built" "$app/Contents/Helpers/atelier"
rm -f "$go_built"
# Check the actual bundled manifest before signing, including SwiftPM's
# resource copy. A stale or missing registration loses the whole namespace.
manifest=$(find "$app/Contents/Resources" -name provider-register.json -type f)
[[ -f $manifest ]] && cmp -s "$manifest" "$root/Sources/AtelierKit/Provider/provider-register.json" ||
  die 'missing, duplicate or stale Mac provider registration'

# Seal the verified Build.core stamp in the app for service.list to read
# without launching either bundled command.
printf '%s\n' "$core_version" >"$app/Contents/Resources/atelier-core-version"
# The server's LaunchAgent, which runs Contents/Helpers/atelier; see "On a Mac
# with Atelier.app" in docs/setup.md.
agent="$app/Contents/Library/LaunchAgents/dev.atelier.server.plist"
mkdir -p "$(dirname "$agent")"
ditto "$root/App/LaunchAgents/dev.atelier.server.plist" "$agent"
plutil -lint -s "$agent" || die 'the server LaunchAgent is not a valid plist'

# Inside out: the bundled commands (re-signing the bundled atelier with our
# Developer ID identity) and AtelierKit's resource bundle first, then the app
# that contains them.
codesign --force --options runtime --timestamp --identifier com.elevenideas.Atelier.cli \
  --sign "$identity" "$app/Contents/Helpers/atelier-mac"
codesign --force --options runtime --timestamp --identifier com.elevenideas.Atelier.core \
  --sign "$identity" "$app/Contents/Helpers/atelier"
while IFS= read -r -d '' bundle; do
  codesign --force --timestamp --sign "$identity" "$bundle"
done < <(find "$app/Contents/Resources" -maxdepth 1 -name '*.bundle' -print0)
codesign --force --options runtime --timestamp --sign "$identity" "$app"
codesign --verify --deep --strict "$app"
# The requirements the app checks an update and its atelier-mac against,
# which this app must meet itself.
codesign --verify --deep --strict \
  -R="anchor apple generic and identifier \"com.elevenideas.Atelier\" and certificate leaf[subject.OU] = \"$team\" and $developer_id" \
  "$app" || die "the app does not meet its own update requirement for team $team"
codesign --verify --strict \
  -R="anchor apple generic and identifier \"com.elevenideas.Atelier.cli\" and certificate leaf[subject.OU] = \"$team\" and $developer_id" \
  "$app/Contents/Helpers/atelier-mac" || die "atelier-mac does not meet its update requirement for team $team"
codesign --verify --strict \
  -R="anchor apple generic and identifier \"com.elevenideas.Atelier.core\" and certificate leaf[subject.OU] = \"$team\" and $developer_id" \
  "$app/Contents/Helpers/atelier" || die "atelier does not meet the helper launch requirement for team $team"

# Confirm the signed app, atelier-mac, and bundled atelier report their expected
# Mac build and Atelier Core versions before notarizing. When a stable binary
# was pre-verified in a credential-free job, avoid executing it while signing
# credentials are in reach.
plist="$app/Contents/Info.plist"
app_name="$(/usr/libexec/PlistBuddy -c 'Print :CFBundleShortVersionString' "$plist") ($(/usr/libexec/PlistBuddy -c 'Print :CFBundleVersion' "$plist"))"
helper_name=$("$app/Contents/Helpers/atelier-mac" --version)
[[ $app_name == "$version ($build)" ]] || die "the app names itself $app_name, not $version ($build)"
[[ $helper_name == "$version ($build)" ]] || die "the helper names itself $helper_name, not $version ($build)"
if [[ -z $verified_core_sha256 ]]; then
  core_name=$("$scripts/binary-version.sh" "$app/Contents/Helpers/atelier")
  [[ $core_name == "$core_version" ]] || die "the bundled atelier names itself $core_name, not $core_version"
fi
[[ $(/usr/libexec/PlistBuddy -c 'Print :CFBundleIdentifier' "$plist") == com.elevenideas.Atelier ]] ||
  die 'the app does not have the released bundle identifier'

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
  "channel": "$channel",
  "version": "$version",
  "build": "$build",
  "core": "$core_version",
  "asset": "$asset",
  "sha256": "$sha256",
  "notarized": $notarize
}
JSON
rm -rf "$stage"
echo "$dist/$asset"
