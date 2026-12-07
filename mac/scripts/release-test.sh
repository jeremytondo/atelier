#!/usr/bin/env bash
# Exercise release planning, dispatch, and publication against disposable
# history and fake GitHub/tap commands. No network, credentials, or external
# state are used.
set -euo pipefail
root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd -P)
temporary=$(mktemp -d "${TMPDIR:-/tmp}/atelier-release-tests.XXXXXX")
temporary=$(cd "$temporary" && pwd -P)
trap 'rm -rf "$temporary"' EXIT
fail() {
  echo "release-test.sh: $*" >&2
  exit 1
}
expect_failure() {
  if "$@" >"$temporary/expected-failure.out" 2>&1; then
    fail "expected failure: $*"
  fi
}

# Stable planning uses only final SemVer mac/ tags, and every bump starts
# from the greatest one rather than from whichever tag Git happens to list
# last. The core's, OS's, and old tags are not the Mac's.
plan="$temporary/plan"
mkdir -p "$plan/mac/scripts"
cp "$root/scripts/release-plan.sh" "$plan/mac/scripts/"
git init -q "$plan"
git -C "$plan" config user.name 'Release Test'
git -C "$plan" config user.email 'release-test@example.invalid'
git -C "$plan" commit -q --allow-empty -m Initial
# Before any mac/ tag, releases start at 0.3.0 (1.0.0 for major).
for tag in v0.1.7 core/v3.0.0 linux/v2.0.0 os/v2.0.0; do
  git -C "$plan" tag "$tag"
done
"$plan/mac/scripts/release-plan.sh" dev >"$temporary/first-plan"
grep -Fxq 'version=0.3.0' "$temporary/first-plan" || fail 'first dev plan did not start at 0.3.0'
grep -Fxq 'tag=mac/dev' "$temporary/first-plan" || fail 'dev plan did not use the mac/dev tag'
"$plan/mac/scripts/release-plan.sh" patch >"$temporary/first-patch-plan"
grep -Fxq 'version=0.3.0' "$temporary/first-patch-plan" || fail 'first patch plan did not start at 0.3.0'
grep -Fxq 'tag=mac/v0.3.0' "$temporary/first-patch-plan" || fail 'first patch plan did not use mac/v0.3.0'
"$plan/mac/scripts/release-plan.sh" minor >"$temporary/first-minor-plan"
grep -Fxq 'version=0.3.0' "$temporary/first-minor-plan" || fail 'first minor plan did not start at 0.3.0'
grep -Fxq 'tag=mac/v0.3.0' "$temporary/first-minor-plan" || fail 'stable plan did not use a mac/ tag'
"$plan/mac/scripts/release-plan.sh" major >"$temporary/first-major-plan"
grep -Fxq 'version=1.0.0' "$temporary/first-major-plan" || fail 'first major plan did not start at 1.0.0'
grep -Fxq 'tag=mac/v1.0.0' "$temporary/first-major-plan" || fail 'first major plan did not use mac/v1.0.0'
for tag in mac/v1.9.0 mac/v1.10.0 mac/v20.0.0-beta.1 mac/v01.20.0 mac/v1.10.1-dev.20260101000000; do
  git -C "$plan" tag "$tag"
done
"$plan/mac/scripts/release-plan.sh" patch >"$temporary/patch-plan"
grep -Fxq 'version=1.10.1' "$temporary/patch-plan" || fail 'patch plan did not follow the greatest stable tag'
"$plan/mac/scripts/release-plan.sh" minor >"$temporary/minor-plan"
grep -Fxq 'version=1.11.0' "$temporary/minor-plan" || fail 'minor plan did not reset the patch'
"$plan/mac/scripts/release-plan.sh" major >"$temporary/major-plan"
grep -Fxq 'version=2.0.0' "$temporary/major-plan" || fail 'major plan did not reset minor and patch'

for channel in dev stable; do
  cask="$temporary/$channel.rb"
  "$root/scripts/cask.sh" "$channel" 0.3.0 20260918201812 \
    1111111111111111111111111111111111111111111111111111111111111111 >"$cask"
  ruby -c "$cask" >/dev/null
  grep -Fq 'binary "#{appdir}/Atelier.app/Contents/Helpers/atelier-mac"' "$cask" || fail "$channel cask omits atelier-mac"
  grep -Fq 'binary "#{appdir}/Atelier.app/Contents/Helpers/atelier"' "$cask" || fail "$channel cask omits bundled atelier"
  # Homebrew takes the app's server agent out of launchd before it quits the
  # app, as rex-app's cask does for Rex's server.
  grep -Fxq '  uninstall launchctl: "dev.atelier.server",' "$cask" || fail "$channel cask does not unload the server agent"
  grep -Fxq '            quit:      "com.elevenideas.Atelier"' "$cask" || fail "$channel cask does not quit Atelier"
  # The cask is written through an unquoted heredoc, so a backquote that is
  # not escaped would run a command instead of reaching the cask.
  # shellcheck disable=SC2016 # The backquotes are the text looked for.
  grep -Fq 'an earlier `atelier server install` wrote' "$cask" || fail "$channel cask lost a quoted command"
  # shellcheck disable=SC2016
  grep -Fq 'run `atelier server install`' "$cask" || fail "$channel cask caveats omit the Tailscale Serve step"
done

# The server's LaunchAgent that package.sh puts in the app runs the bundled
# atelier, under the label the casks' uninstall stanza and `atelier server`
# name, logging where `atelier server logs` reads.
agent="$root/App/LaunchAgents/dev.atelier.server.plist"
if command -v plutil >/dev/null; then
  plutil -lint -s "$agent" || fail 'the server LaunchAgent is not a valid plist'
fi
grep -Fq '<string>dev.atelier.server</string>' "$agent" || fail 'the server LaunchAgent has another label'
grep -Fq '<key>BundleProgram</key>' "$agent" || fail 'the server LaunchAgent does not run a program in the app'
grep -Fq '<string>Contents/Helpers/atelier</string>' "$agent" || fail 'the server LaunchAgent does not run the bundled atelier'
grep -Fq '<string>~/Library/Logs/Atelier/server.log</string>' "$agent" || fail 'the server LaunchAgent logs elsewhere'
grep -Fq 'App/LaunchAgents/dev.atelier.server.plist' "$root/scripts/package.sh" || fail 'package.sh does not bundle the server LaunchAgent'
grep -Fq 'url "https://github.com/jeremytondo/atelier/releases/download/mac/dev/Atelier-#{version.csv.first}-#{version.csv.second}.zip"' \
  "$temporary/dev.rb" || fail 'dev cask does not download from mac/dev'
grep -Fq 'url "https://github.com/jeremytondo/atelier/releases/download/mac/v#{version.csv.first}/' \
  "$temporary/stable.rb" || fail 'stable cask does not download from its mac/ tag'

fakebin="$temporary/bin"
events="$temporary/events"
mkdir -p "$fakebin"
export FAKE_RELEASE_EVENTS="$events"
export FAKE_RELEASE_NOTES="$temporary/notes.md"
cat >"$fakebin/gh" <<'FAKE_GH'
#!/usr/bin/env bash
set -euo pipefail
printf 'gh %s\n' "$*" >>"$FAKE_RELEASE_EVENTS"
args=("$@")
for ((i = 0; i < $#; i++)); do
  if [[ ${args[i]} == --notes-file ]]; then
    cp "${args[i + 1]}" "$FAKE_RELEASE_NOTES"
  fi
done
if [[ $1 == release && $2 == view ]]; then
  [[ ${FAKE_RELEASE_EXISTS:-false} == true ]] || exit 1
  printf '%s\n' "${FAKE_RELEASE_ASSETS:-}"
  exit 0
fi
if [[ $1 == release && $2 == upload ]]; then
  [[ ${FAKE_UPLOAD_FAIL:-false} != true ]] || exit 1
  exit 0
fi
if [[ $1 == api && $2 == *'/pulls?'* ]]; then
  [[ ${FAKE_NOTES_FAIL:-false} != true ]] || exit 1
  cat "$FAKE_PULLS"
  exit 0
fi
if [[ $1 == api && "$*" == *'/git/ref/tags/'* && "$*" != *'--method PATCH'* ]]; then
  [[ ${FAKE_TAG_EXISTS:-false} == true ]] || exit 1
  printf 'refs/tags/%s\n' "${2#repos/jeremytondo/atelier/git/ref/tags/}"
  exit 0
fi
exit 0
FAKE_GH
cat >"$fakebin/git" <<'FAKE_GIT'
#!/usr/bin/env bash
set -euo pipefail
if [[ $1 == check-ref-format ]]; then
  exec /usr/bin/git "$@"
fi
if [[ $1 == -C && ($2 == "$FAKE_REAL_REPO" || $2 == "$FAKE_REAL_REPO"/*) ]]; then
  exec /usr/bin/git "$@"
fi
printf 'git %s\n' "$*" >>"$FAKE_RELEASE_EVENTS"
args=" $* "
if [[ $1 == clone ]]; then
  mkdir -p "${!#}"
elif [[ $args == *' diff --cached --quiet '* ]]; then
  exit 1
elif [[ $args == *' push '* && ${FAKE_PUSH_FAIL:-false} == true ]]; then
  exit 1
elif [[ $args == *' rev-parse --abbrev-ref HEAD '* ]]; then
  echo main
elif [[ $args == *' ls-remote '* ]]; then
  printf '0000000000000000000000000000000000000000\trefs/heads/main\n'
elif [[ $args == *' rev-parse HEAD '* ]]; then
  echo 1111111111111111111111111111111111111111
elif [[ $args == *' rev-parse --is-shallow-repository '* ]]; then
  echo false
elif [[ $args == *' tag --merged '* ]]; then
  printf '%s\n' "${FAKE_STABLE_TAGS:-}"
elif [[ $args == *' rev-list '* ]]; then
  echo 1111111111111111111111111111111111111111
fi
FAKE_GIT
cat >"$fakebin/curl" <<'FAKE_CURL'
#!/usr/bin/env bash
set -euo pipefail
printf 'curl %s\n' "$*" >>"$FAKE_RELEASE_EVENTS"
output=''
while [[ $# -gt 0 ]]; do
  if [[ $1 == --output ]]; then
    output=$2
    shift 2
  else
    shift
  fi
done
[[ -n $output ]]
cp "$FAKE_RELEASE_ARCHIVE" "$output"
FAKE_CURL
chmod +x "$fakebin/gh" "$fakebin/git" "$fakebin/curl"
export PATH="$fakebin:$PATH"
export FAKE_REAL_REPO="$plan" FAKE_PULLS="$temporary/pulls.tsv"

# Notes use actual ancestry, not merge dates or PR titles. Include two PRs
# sharing a merge commit, PRs merged with a merge commit, and core PRs (since
# atelier is bundled in Atelier.app); exclude an old PR, a PR from another
# branch, and PRs that only changed os/.
cp "$root/scripts/release-notes.sh" "$plan/mac/scripts/"
change() {
  mkdir -p "$(dirname "$plan/$1")"
  echo "$2" >>"$plan/$1"
  git -C "$plan" add -A
  git -C "$plan" commit -q -m "$2"
}
change mac/file 'Already released'
base=$(git -C "$plan" rev-parse HEAD)
change cmd/file 'A core change'
core=$(git -C "$plan" rev-parse HEAD)
change os/file 'An OS change'
os_only=$(git -C "$plan" rev-parse HEAD)
git -C "$plan" checkout -q -b topic
change mac/file 'A Mac change on a branch'
git -C "$plan" checkout -q -
git -C "$plan" merge -q --no-ff topic -m 'Merge the Mac branch'
merged=$(git -C "$plan" rev-parse HEAD)
git -C "$plan" checkout -q -b core-topic
change cmd/file 'A core change on a branch'
git -C "$plan" checkout -q -
git -C "$plan" merge -q --no-ff core-topic -m 'Merge the core branch'
core_merged=$(git -C "$plan" rev-parse HEAD)
git -C "$plan" checkout -q -b os-topic
change os/file 'An OS change on a branch'
git -C "$plan" checkout -q -
git -C "$plan" merge -q --no-ff os-topic -m 'Merge the OS branch'
os_merged=$(git -C "$plan" rev-parse HEAD)
change mac/file 'A change without a PR number'
head=$(git -C "$plan" rev-parse HEAD)
{
  printf '%s\t10\tFirst change\thttps://example.invalid/pull/10\n' "$head"
  printf '%s\t11\tSecond change\thttps://example.invalid/pull/11\n' "$head"
  printf '%s\t13\tMerged change\thttps://example.invalid/pull/13\n' "$merged"
  printf '%s\t9\tAlready released\thttps://example.invalid/pull/9\n' "$base"
  printf '%s\t12\tAnother branch\thttps://example.invalid/pull/12\n' other
  printf '%s\t14\tCore change\thttps://example.invalid/pull/14\n' "$core"
  printf '%s\t15\tMerged core change\thttps://example.invalid/pull/15\n' "$core_merged"
  printf '%s\t16\tOS change\thttps://example.invalid/pull/16\n' "$os_only"
  printf '%s\t17\tMerged OS change\thttps://example.invalid/pull/17\n' "$os_merged"
} >"$FAKE_PULLS"
"$plan/mac/scripts/release-notes.sh" dev "$head" "$base" >"$temporary/range-notes"
grep -Fq -- '- First change ([#10](https://example.invalid/pull/10))' "$temporary/range-notes" || fail 'notes missed a PR'
grep -Fq -- '- Second change ([#11](https://example.invalid/pull/11))' "$temporary/range-notes" || fail 'notes lost a PR sharing a commit'
grep -Fq -- '- Merged change ([#13](https://example.invalid/pull/13))' "$temporary/range-notes" || fail 'notes missed a merged PR'
grep -Fq -- '- Core change ([#14](https://example.invalid/pull/14))' "$temporary/range-notes" || fail 'notes missed a bundled core PR'
grep -Fq -- '- Merged core change ([#15](https://example.invalid/pull/15))' "$temporary/range-notes" || fail 'notes missed a merged bundled core PR'
! grep -Eq 'Already released|Another branch' "$temporary/range-notes" || fail 'notes included a PR outside the range'
! grep -Eq 'OS change|Merged OS change' "$temporary/range-notes" || fail 'notes included an OS-only PR'
"$plan/mac/scripts/release-notes.sh" stable "$head" >"$temporary/first-notes"
grep -Fq 'Already released' "$temporary/first-notes" || fail 'first release omitted earlier history'
"$plan/mac/scripts/release-notes.sh" dev "$head" "$head" >"$temporary/empty-notes"
grep -Fq 'No pull requests changed the Mac app or core' "$temporary/empty-notes" || fail 'empty range was not explained'
printf '%s\t45\tMake the CLI runnable\thttps://example.invalid/pull/45\n' \
  1111111111111111111111111111111111111111 >"$FAKE_PULLS"

dist="$temporary/dist"
mkdir -p "$dist"
asset='Atelier-0.3.0-20260918201812.zip'
printf 'notarized archive fixture\n' >"$dist/$asset"
sha256=$(shasum -a 256 "$dist/$asset" | cut -d ' ' -f 1)
cat >"$dist/release.json" <<JSON
{"version":"0.3.0","build":"20260918201812","asset":"$asset","sha256":"$sha256","notarized":true}
JSON
export FAKE_RELEASE_ARCHIVE="$dist/$asset"
export FAKE_RELEASE_EXISTS=true FAKE_TAG_EXISTS=true ATELIER_TAP_TOKEN=fixture
earlier='Atelier-0.3.0-20260917000000.zip'
export FAKE_RELEASE_ASSETS="$earlier"
publish() { "$root/scripts/publish.sh" "$dist" "$@"; }

# A dev release keeps the earlier archive until the new one is verified and
# the tap moves, then removes exactly that file. It is never the latest release
# of the repository, whose releases are the core's and OS's too.
: >"$events"
publish dev mac/dev >"$temporary/publish.out"
grep -Fq "gh release delete-asset mac/dev $earlier --repo jeremytondo/atelier --yes" "$events" ||
  fail 'the earlier archive was not retired'
upload_line=$(grep -nF "gh release upload mac/dev --repo jeremytondo/atelier $dist/$asset" "$events" | cut -d: -f1)
push_line=$(grep -n 'git .* push ' "$events" | cut -d: -f1)
delete_line=$(grep -nF "gh release delete-asset mac/dev $earlier" "$events" | cut -d: -f1)
[[ $upload_line -lt $push_line && $push_line -lt $delete_line ]] || fail 'the earlier archive went before the tap moved'
grep -Fq 'gh api --method PATCH repos/jeremytondo/atelier/git/refs/tags/mac/dev ' "$events" || fail 'the mac/dev tag was not moved'
grep -Fq "gh release edit mac/dev --repo jeremytondo/atelier --title Atelier for Mac Dev 0.3.0-dev.20260918201812 --prerelease --latest=false" "$events" ||
  fail 'rolling release metadata was not brought up to date'
grep -Fxq 'brew install --cask jeremytondo/tap/atelier@dev' "$FAKE_RELEASE_NOTES" || fail 'dev install command missing'
grep -Fxq 'brew upgrade --cask atelier@dev' "$FAKE_RELEASE_NOTES" || fail 'dev upgrade command missing'
grep -Fxq "## What's Changed" "$FAKE_RELEASE_NOTES" || fail 'changes heading missing'
grep -Fq 'Make the CLI runnable ([#45]' "$FAKE_RELEASE_NOTES" || fail 'published notes omitted the PR'

# Updating a rolling release uses stable mac/ history, regardless of the dev tag.
: >"$events"
export FAKE_STABLE_TAGS=$'mac/v0.0.0\nmac/v0.0.1-dev.123'
export FAKE_RELEASE_ASSETS="$asset"
publish dev mac/dev >"$temporary/retry.out"
grep -Fq 'rev-list --full-history 1111111111111111111111111111111111111111 ^mac/v0.0.0' "$events" ||
  fail 'rolling release did not use the stable baseline'
unset FAKE_STABLE_TAGS
export FAKE_RELEASE_ASSETS="$earlier"

# Tags that are not the Mac's are refused.
expect_failure publish dev dev
expect_failure publish stable v0.3.0
expect_failure publish stable core/v0.3.0
expect_failure publish stable mac/v0.3.1

# A failed PR lookup stops publication before any external state changes.
: >"$events"
export FAKE_NOTES_FAIL=true
expect_failure publish dev mac/dev
! grep -Eq '^gh release (create|upload|edit|delete)' "$events" || fail 'failed notes lookup mutated a release'
! grep -Eq '^git .* push ' "$events" || fail 'failed notes lookup reached the tap'
unset FAKE_NOTES_FAIL

# Dry runs preview the full title and notes without writing to GitHub.
: >"$events"
publish dev mac/dev --dry-run >"$temporary/dry.out"
grep -Fxq 'Title: Atelier for Mac Dev 0.3.0-dev.20260918201812' "$temporary/dry.out" || fail 'dry run omitted the title'
grep -Fxq "## What's Changed" "$temporary/dry.out" || fail 'dry run omitted the notes'
! grep -Eq '^gh release (create|upload|edit|delete)' "$events" || fail 'dry run mutated a release'

# A failed tap push removes only the new upload and keeps the earlier archive,
# so what people install still works and the next run can retry.
: >"$events"
export FAKE_PUSH_FAIL=true
expect_failure publish dev mac/dev
grep -Fq "gh release delete-asset mac/dev $asset --repo jeremytondo/atelier --yes" "$events" ||
  fail 'failed publication did not roll back its upload'
! grep -Fq "gh release delete-asset mac/dev $earlier" "$events" || fail 'failed publication removed the earlier archive'
unset FAKE_PUSH_FAIL

# An unknown file refuses the run before an upload, tap push, or deletion.
: >"$events"
export FAKE_RELEASE_ASSETS="$earlier"$'\nnotes-from-someone.txt'
expect_failure publish dev mac/dev
! grep -Eq '^gh release (upload|delete-asset)' "$events" || fail 'unknown release asset was mutated'
! grep -Eq '^git .* push ' "$events" || fail 'unknown release asset reached the tap'

# Stable publication uses a fresh versioned release, never the latest one, and
# does not touch dev.
: >"$events"
export FAKE_RELEASE_EXISTS=false FAKE_TAG_EXISTS=false FAKE_RELEASE_ASSETS=''
publish stable mac/v0.3.0 >"$temporary/stable-publish.out"
grep -Eq '^gh release create mac/v0\.3\.0 .* --title Atelier for Mac 0\.3\.0 --notes-file .* --latest=false --draft$' "$events" ||
  fail 'stable release was not created as a draft'
grep -Fxq "gh release upload mac/v0.3.0 --repo jeremytondo/atelier $dist/$asset" "$events" ||
  fail 'stable archive was not uploaded before publishing'
grep -Fxq 'gh release edit mac/v0.3.0 --repo jeremytondo/atelier --draft=false --latest=false' "$events" ||
  fail 'stable release was published as the latest'
! grep -Eq '^gh release delete-asset ' "$events" || fail 'stable publication deleted an asset'
grep -Fxq 'brew install --cask jeremytondo/tap/atelier' "$FAKE_RELEASE_NOTES" || fail 'stable install command missing'
grep -Fxq 'brew upgrade --cask atelier' "$FAKE_RELEASE_NOTES" || fail 'stable upgrade command missing'

# A pre-existing stable tag without a release is refused before mutating anything.
: >"$events"
export FAKE_RELEASE_EXISTS=false FAKE_TAG_EXISTS=true FAKE_RELEASE_ASSETS=''
expect_failure publish stable mac/v0.3.0
! grep -Eq '^gh release (create|upload|edit|delete)' "$events" || fail 'pre-existing stable tag mutated a release'
export FAKE_TAG_EXISTS=false

# If draft upload fails, rollback deletes the draft without --cleanup-tag.
: >"$events"
export FAKE_UPLOAD_FAIL=true
expect_failure publish stable mac/v0.3.0
grep -Fxq 'gh release delete mac/v0.3.0 --repo jeremytondo/atelier --yes' "$events" ||
  fail 'failed draft upload did not delete the draft release cleanly'
unset FAKE_UPLOAD_FAIL

# If tap push fails after publishing a new stable release, rollback deletes both
# the release and the newly created tag.
: >"$events"
export FAKE_PUSH_FAIL=true
expect_failure publish stable mac/v0.3.0
grep -Fxq 'gh release delete mac/v0.3.0 --repo jeremytondo/atelier --yes --cleanup-tag' "$events" ||
  fail 'failed stable tap push did not clean up release and tag'
unset FAKE_PUSH_FAIL

# Stable boundaries ignore dev tags and choose the greatest final mac/ version.
: >"$events"
export FAKE_STABLE_TAGS=$'mac/v0.0.0\nmac/v0.3.0\nmac/v0.3.0-dev.123\nmac/v00.1.0'
publish stable mac/v0.3.0 >"$temporary/stable-range.out"
grep -Fq 'rev-list --full-history 1111111111111111111111111111111111111111 ^mac/v0.0.0' "$events" || fail 'stable range used the wrong tag'

# Creating a new rolling release uses the same title and notes as updating it.
: >"$events"
export FAKE_STABLE_TAGS=mac/v0.0.0
publish dev mac/dev >"$temporary/first-dev.out"
grep -Fq -- '--title Atelier for Mac Dev 0.3.0-dev.20260918201812 --notes-file' "$events" || fail 'first dev release used the wrong title'
grep -Fq -- '--prerelease --latest=false' "$events" || fail 'first dev release could become the latest'
grep -Fq 'rev-list --full-history 1111111111111111111111111111111111111111 ^mac/v0.0.0' "$events" || fail 'first dev did not fall back to stable'

echo 'Release behavior tests passed.'
