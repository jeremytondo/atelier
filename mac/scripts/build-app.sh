#!/usr/bin/env bash
# Build the Debug Atelier.app into mac/.build/xcode. macOS ties the
# Accessibility permission to the app's signature, so a development
# certificate is used when the keychain has one; an ad hoc build, as in CI,
# loses the permission on every rebuild.
#
# Only a release carries the Go `atelier` and the LaunchAgent that runs it.
set -euo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
identity=$(security find-identity -v -p codesigning |
  sed -n 's/.*"\(Apple Development: [^"]*\)".*/\1/p' | head -n 1)
# SwiftPM's resource bundle targets, such as AtelierKit's, sign automatically
# and refuse a named certificate, so every target signs manually, as the app
# does.
xcodebuild build -project "$root/App/Atelier.xcodeproj" -scheme Atelier \
  -configuration Debug -arch arm64 -derivedDataPath "$root/.build/xcode" \
  CODE_SIGN_STYLE=Manual CODE_SIGN_IDENTITY="${identity:--}"
