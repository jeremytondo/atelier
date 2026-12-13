#!/usr/bin/env bash
# Exercise release planning, core resolution/fetching, release notes, and
# publication against disposable history and fake GitHub/tap commands. No
# network, credentials, or external state are used.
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
sha256_file() {
  if command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print tolower($1)}'
  else
    sha256sum "$1" | awk '{print tolower($1)}'
  fi
}

# Test the real app registration against the contract in each fake core tag.
contract=internal/rpc/schema-keywords.json
registration=Sources/AtelierKit/Provider/provider-register.json
stage_provider() {
  mkdir -p "$1/internal/server" "$1/internal/rpc" "$1/mac/Sources/AtelierKit/Provider"
  cp "$root/../internal/server/provider-access.json" "$1/internal/server/"
  git -C "$1" add internal/server/provider-access.json
  cp "$root/../$contract" "$1/$contract"
  cp "$root/$registration" "$1/mac/$registration"
  git -C "$1" add "$contract" "mac/$registration"
}

# Stable planning uses only final SemVer mac/ tags, commit-count builds, and
# core/v* tags for the bundled core. Every bump starts from the greatest mac/
# tag rather than from whichever tag Git happens to list last.
plan="$temporary/plan"
mkdir -p "$plan/mac/scripts"
cp "$root/scripts/release-plan.sh" "$root/scripts/core-version.sh" \
  "$root/scripts/release-notes.sh" "$plan/mac/scripts/"
git init -q "$plan"
git -C "$plan" config user.name 'Release Test'
git -C "$plan" config user.email 'release-test@example.invalid'
stage_provider "$plan"
git -C "$plan" commit -q -m Initial

# Before any core/v* tag, stable core resolution fails and dev core starts at v0.1.0-dev.<count>+<sha>.
init_sha=$(git -C "$plan" rev-parse --short=7 HEAD)
expect_failure "$plan/mac/scripts/core-version.sh" stable
[[ $("$plan/mac/scripts/core-version.sh" dev) == "v0.1.0-dev.1+$init_sha" ]] ||
  fail 'dev core version before any core tag was wrong'

# Before any mac/ tag, releases start at 0.3.0 (1.0.0 for major).
for tag in v0.1.7 core/v3.0.0 linux/v2.0.0 os/v2.0.0; do
  git -C "$plan" tag "$tag"
done
"$plan/mac/scripts/release-plan.sh" dev >"$temporary/first-plan"
grep -Fxq 'version=0.3.0' "$temporary/first-plan" || fail 'first dev plan did not start at 0.3.0'
grep -Fxq 'build=1' "$temporary/first-plan" || fail 'first dev plan did not use commit count 1'
grep -Fxq 'tag=mac/dev' "$temporary/first-plan" || fail 'dev plan did not use the mac/dev tag'
grep -Fxq 'core_version=v3.0.0' "$temporary/first-plan" || fail 'dev plan on exact core tag did not use exact v3.0.0'

"$plan/mac/scripts/release-plan.sh" patch >"$temporary/first-patch-plan"
grep -Fxq 'version=0.3.0' "$temporary/first-patch-plan" || fail 'first patch plan did not start at 0.3.0'
grep -Fxq 'build=1' "$temporary/first-patch-plan" || fail 'first patch plan did not use commit count 1'
grep -Fxq 'tag=mac/v0.3.0' "$temporary/first-patch-plan" || fail 'first patch plan did not use mac/v0.3.0'
grep -Fxq 'core_version=v3.0.0' "$temporary/first-patch-plan" || fail 'first patch plan did not select core v3.0.0'

"$plan/mac/scripts/release-plan.sh" minor >"$temporary/first-minor-plan"
grep -Fxq 'version=0.3.0' "$temporary/first-minor-plan" || fail 'first minor plan did not start at 0.3.0'
grep -Fxq 'tag=mac/v0.3.0' "$temporary/first-minor-plan" || fail 'stable plan did not use a mac/ tag'
"$plan/mac/scripts/release-plan.sh" major >"$temporary/first-major-plan"
grep -Fxq 'version=1.0.0' "$temporary/first-major-plan" || fail 'first major plan did not start at 1.0.0'
grep -Fxq 'tag=mac/v1.0.0' "$temporary/first-major-plan" || fail 'first major plan did not use mac/v1.0.0'

# While mac/dev exists without any mac/v* tag, dev planning refuses so
# CFBundleVersion cannot regress from timestamp builds to commit counts before
# mac/v0.3.0 is cut.
git -C "$plan" tag mac/dev
expect_failure "$plan/mac/scripts/release-plan.sh" dev
grep -Fq 'mac/v0.3.0' "$temporary/expected-failure.out" || fail 'mac/dev transition guard did not explain mac/v0.3.0'
"$plan/mac/scripts/release-plan.sh" patch >"$temporary/transition-patch-plan"
grep -Fxq 'version=0.3.0' "$temporary/transition-patch-plan" || fail 'stable plan was blocked by mac/dev tag'
git -C "$plan" tag -d mac/dev >/dev/null

for tag in mac/v1.9.0 mac/v1.10.0 mac/v20.0.0-beta.1 mac/v01.20.0 mac/v1.10.1-dev.20260101000000; do
  git -C "$plan" tag "$tag"
done
"$plan/mac/scripts/release-plan.sh" patch >"$temporary/patch-plan"
grep -Fxq 'version=1.10.1' "$temporary/patch-plan" || fail 'patch plan did not follow the greatest stable tag'
"$plan/mac/scripts/release-plan.sh" minor >"$temporary/minor-plan"
grep -Fxq 'version=1.11.0' "$temporary/minor-plan" || fail 'minor plan did not reset the patch'
"$plan/mac/scripts/release-plan.sh" major >"$temporary/major-plan"
grep -Fxq 'version=2.0.0' "$temporary/major-plan" || fail 'major plan did not reset minor and patch'

# Dev core version: exact vX.Y.Z on a core/v* tag vs v<next-patch>-dev.<count>+<sha>
# on untagged HEAD, independent of mac/v* tags, ignoring prereleases and unmerged tags.
core_repo="$temporary/core-repo"
mkdir -p "$core_repo/mac/scripts"
cp "$root/scripts/release-plan.sh" "$root/scripts/core-version.sh" "$core_repo/mac/scripts/"
git init -q "$core_repo"
git -C "$core_repo" config user.name 'Release Test'
git -C "$core_repo" config user.email 'release-test@example.invalid'
git -C "$core_repo" commit -q --allow-empty -m 'Commit 1'
git -C "$core_repo" tag core/v0.4.0
stage_provider "$core_repo"
expect_failure "$core_repo/mac/scripts/release-plan.sh" patch
grep -Fq 'core/v0.4.0 has no provider schema contract' "$temporary/expected-failure.out" ||
  fail 'stable planning accepted a core without a schema contract'
git -C "$core_repo" commit -q -m 'Commit 2'
git -C "$core_repo" tag core/v0.4.1
git -C "$core_repo" tag core/v0.5.0-rc.1
git -C "$core_repo" tag core/v00.9.0
git -C "$core_repo" tag mac/v0.3.0
[[ $("$core_repo/mac/scripts/core-version.sh" dev) == 'v0.4.1' ]] ||
  fail 'dev core on exact core/v0.4.1 tag was not v0.4.1'
[[ $("$core_repo/mac/scripts/core-version.sh" stable) == 'v0.4.1' ]] ||
  fail 'stable core did not select core/v0.4.1'

# The tagged core embeds its own command definitions, even when it supports
# every keyword and access level the newer app uses.
jq 'del(.methods[0])' "$root/$registration" >"$core_repo/mac/$registration"
expect_failure "$core_repo/mac/scripts/core-version.sh" stable
grep -Fq 'different mac.* command contract' "$temporary/expected-failure.out" ||
  fail 'accepted a command missing from the app registration'
cp "$root/$registration" "$core_repo/mac/$registration"

# Unmerged side-branch tag must not confuse dev core version on main.
git -C "$core_repo" checkout -q -b side
jq '. - ["oneOf", "minimum", "maximum"]' "$root/../$contract" >"$core_repo/$contract"
git -C "$core_repo" commit -q -am 'Side commit'
git -C "$core_repo" tag core/v0.9.0
git -C "$core_repo" checkout -q -
[[ $("$core_repo/mac/scripts/core-version.sh" dev) == 'v0.4.1' ]] ||
  fail 'unmerged core tag affected dev core version'
# Never fall back to the older compatible release. Direct local packaging
# must stop at the same check, before consulting a keychain or fetching.
cp "$root/scripts/package.sh" "$core_repo/mac/scripts/"
expect_incompatible_core() {
  expect_failure "$@"
  grep -Fq 'core/v0.9.0 lacks mac.* schema keywords (maximum, minimum, oneOf)' "$temporary/expected-failure.out" ||
    fail "did not reject the incompatible newest core: $*"
}
expect_incompatible_core "$core_repo/mac/scripts/release-plan.sh" patch
expect_incompatible_core env -i PATH="$PATH" ATELIER_SIGN_IDENTITY=fixture \
  "$core_repo/mac/scripts/package.sh" stable 0.0.0 1
git -C "$core_repo" tag -d core/v0.9.0 >/dev/null
git -C "$core_repo" branch -q -D side

# If HEAD itself carries a lower exact core/v* tag than an ancestor, HEAD's
# exact tag still wins for dev builds.
git -C "$core_repo" checkout -q -b exact-lower
git -C "$core_repo" commit -q --allow-empty -m 'Exact lower tag commit'
git -C "$core_repo" tag core/v0.3.9
[[ $("$core_repo/mac/scripts/core-version.sh" dev) == 'v0.3.9' ]] ||
  fail 'exact core tag on HEAD did not take precedence over ancestor tag'
git -C "$core_repo" checkout -q -
git -C "$core_repo" tag -d core/v0.3.9 >/dev/null
git -C "$core_repo" branch -q -D exact-lower

# A core with all schema keywords can still predate access enforcement.
git -C "$core_repo" checkout -q -b no-access
git -C "$core_repo" rm -q internal/server/provider-access.json
git -C "$core_repo" commit -q -m 'Missing provider access contract'
git -C "$core_repo" tag core/v0.8.0
git -C "$core_repo" checkout -q -
expect_failure "$core_repo/mac/scripts/core-version.sh" stable
grep -Fq 'lacks provider access checks' "$temporary/expected-failure.out" ||
  fail 'accepted core without provider access checks'
git -C "$core_repo" tag -d core/v0.8.0 >/dev/null
git -C "$core_repo" branch -q -D no-access

# Add a direct commit plus a merged branch commit (3 commits total since core/v0.4.1,
# 5 commits total on HEAD). Both counts use full rev-list (not --first-parent).
git -C "$core_repo" commit -q --allow-empty -m 'Commit 3'
git -C "$core_repo" checkout -q -b feat
git -C "$core_repo" commit -q --allow-empty -m 'Feat commit'
git -C "$core_repo" checkout -q -
git -C "$core_repo" merge -q --no-ff feat -m 'Merge feat'
core_head_sha=$(git -C "$core_repo" rev-parse --short=7 HEAD)
[[ $("$core_repo/mac/scripts/core-version.sh" dev) == "v0.4.2-dev.3+$core_head_sha" ]] ||
  fail "untagged dev core version was wrong: $("$core_repo/mac/scripts/core-version.sh" dev)"
"$core_repo/mac/scripts/release-plan.sh" dev >"$temporary/core-dev-plan"
grep -Fxq 'version=0.3.1' "$temporary/core-dev-plan" || fail 'dev Mac version did not advance past mac/v0.3.0'
grep -Fxq 'build=5' "$temporary/core-dev-plan" || fail 'commit-count build did not count merged branch commits (expected 5)'
grep -Fxq "core_version=v0.4.2-dev.3+$core_head_sha" "$temporary/core-dev-plan" ||
  fail 'release-plan did not report dev core version'
"$core_repo/mac/scripts/release-plan.sh" patch >"$temporary/core-stable-plan"
grep -Fxq 'version=0.3.1' "$temporary/core-stable-plan" || fail 'stable Mac version did not advance past mac/v0.3.0'
grep -Fxq 'build=5' "$temporary/core-stable-plan" || fail 'stable commit-count build was not 5'
grep -Fxq 'core_version=v0.4.1' "$temporary/core-stable-plan" || fail 'stable release-plan did not keep core v0.4.1'

# Shallow repositories are refused rather than producing wrong commit counts.
git clone -q --depth 1 "file://$core_repo" "$temporary/shallow"
mkdir -p "$temporary/shallow/mac/scripts"
cp "$root/scripts/release-plan.sh" "$root/scripts/core-version.sh" "$temporary/shallow/mac/scripts/"
expect_failure "$temporary/shallow/mac/scripts/release-plan.sh" dev
expect_failure "$temporary/shallow/mac/scripts/core-version.sh" dev
expect_failure "$temporary/shallow/mac/scripts/core-version.sh" stable

for channel in dev stable; do
  cask="$temporary/$channel.rb"
  "$root/scripts/cask.sh" "$channel" 0.3.0 112 \
    1111111111111111111111111111111111111111111111111111111111111111 >"$cask"
  if command -v ruby >/dev/null 2>&1; then
    ruby -c "$cask" >/dev/null
  elif [[ $(uname -s) == Darwin ]]; then
    fail 'ruby is required on macOS to validate cask syntax'
  else
    echo "release-test.sh: note: skipping ruby -c for $channel cask (ruby not installed)" >&2
  fi
  grep -Fq 'version "0.3.0,112"' "$cask" || fail "$channel cask did not record commit-count build"
  [[ $(grep -cE '^[[:space:]]+binary ' "$cask") == 1 ]] || fail "$channel cask must link exactly one command"
  if grep -Fq 'atelier-mac' "$cask"; then fail "$channel cask exposes the private helper"; fi
  grep -Fq 'atelier mac config init' "$cask" || fail "$channel cask lacks setup guidance"
  grep -Fq 'binary "#{appdir}/Atelier.app/Contents/Helpers/atelier"' "$cask" || fail "$channel cask omits bundled atelier"
  # Homebrew takes the app's server out of launchd before it quits the app.
  grep -Fxq '  uninstall launchctl: "dev.atelier.server",' "$cask" || fail "$channel cask does not unload the server agent"
  grep -Fxq '            quit:      "com.elevenideas.Atelier"' "$cask" || fail "$channel cask does not quit Atelier"
done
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
  tag=$3
  if [[ $tag == core/* ]]; then
    [[ ${FAKE_CORE_RELEASE_EXISTS:-false} == true ]] || exit 1
    printf 'draft=%s\n' "${FAKE_CORE_DRAFT:-false}"
    printf 'prerelease=%s\n' "${FAKE_CORE_PRERELEASE:-false}"
    if [[ -n ${FAKE_CORE_ASSETS:-} ]]; then
      while IFS= read -r asset; do
        [[ -z $asset ]] || printf 'asset=%s\n' "$asset"
      done <<<"$FAKE_CORE_ASSETS"
    fi
    exit 0
  fi
  [[ ${FAKE_RELEASE_EXISTS:-false} == true ]] || exit 1
  printf '%s\n' "${FAKE_RELEASE_ASSETS:-}"
  exit 0
fi
if [[ $1 == release && $2 == download ]]; then
  dir=''
  for ((i = 0; i < $#; i++)); do
    if [[ ${args[i]} == --dir ]]; then
      dir="${args[i + 1]}"
    fi
  done
  [[ -n $dir ]] || exit 1
  [[ ${FAKE_CORE_DOWNLOAD_FAIL:-false} != true ]] || exit 1
  cp "$FAKE_CORE_ARCHIVE_FILE" "$dir/atelier_darwin_arm64.tar.gz"
  cp "$FAKE_CORE_CHECKSUMS_FILE" "$dir/checksums.txt"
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

# Stable core fetching and SHA-256 verification (fetch-core.sh).
core_fixtures="$temporary/core-fixtures"
mkdir -p "$core_fixtures/bin"
cat >"$core_fixtures/bin/atelier" <<'CORE_BIN'
#!/usr/bin/env bash
[[ $* == version && -z $ATELIER_SERVER$ATELIER_HOST ]] || exit 1
echo 'Atelier Core  v0.4.1'
CORE_BIN
chmod 755 "$core_fixtures/bin/atelier"
tar -czf "$core_fixtures/atelier_darwin_arm64.tar.gz" -C "$core_fixtures/bin" atelier
core_archive_sha=$(sha256_file "$core_fixtures/atelier_darwin_arm64.tar.gz")
cat >"$core_fixtures/checksums.txt" <<CHECKSUMS
aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  atelier_darwin_amd64.tar.gz
$core_archive_sha  atelier_darwin_arm64.tar.gz
bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb  atelier_linux_arm64.tar.gz
CHECKSUMS

export FAKE_CORE_RELEASE_EXISTS=true
export FAKE_CORE_DRAFT=false
export FAKE_CORE_PRERELEASE=false
export FAKE_CORE_ASSETS=$'atelier_darwin_amd64.tar.gz\natelier_darwin_arm64.tar.gz\natelier_linux_arm64.tar.gz\nchecksums.txt'
export FAKE_CORE_ARCHIVE_FILE="$core_fixtures/atelier_darwin_arm64.tar.gz"
export FAKE_CORE_CHECKSUMS_FILE="$core_fixtures/checksums.txt"

fetched="$temporary/fetched/atelier"
"$root/scripts/fetch-core.sh" v0.4.1 "$fetched"
[[ -x $fetched ]] || fail 'fetch-core.sh did not produce an executable atelier binary'
[[ $(ATELIER_SERVER=peer ATELIER_HOST=old "$root/scripts/binary-version.sh" "$fetched") == v0.4.1 ]] ||
  fail 'fetched atelier binary did not report v0.4.1'

# A dev build uses the CLI label. A server answer must never pass this check.
cat >"$core_fixtures/bin/dev" <<'CORE_BIN'
#!/usr/bin/env bash
[[ $* == version && -z $ATELIER_SERVER$ATELIER_HOST ]] || exit 1
[[ $ATELIER_PACKAGE_BUILD_ONLY == 1 ]] || exit 1
echo 'Atelier CLI  v0.5.1-dev.2+abc1234'
CORE_BIN
chmod 755 "$core_fixtures/bin/dev"
[[ $(ATELIER_SERVER=peer ATELIER_HOST=old "$root/scripts/binary-version.sh" "$core_fixtures/bin/dev") == v0.5.1-dev.2+abc1234 ]] ||
  fail 'development atelier binary did not report its CLI version'
printf '#!/usr/bin/env bash\necho "Atelier server  v0.4.1"\n' >"$core_fixtures/bin/server"
chmod 755 "$core_fixtures/bin/server"
expect_failure "$root/scripts/binary-version.sh" "$core_fixtures/bin/server"

# Missing, draft, prerelease, or incomplete core releases must fail loudly.
FAKE_CORE_RELEASE_EXISTS=false expect_failure "$root/scripts/fetch-core.sh" v0.4.1 "$temporary/bad/missing"
[[ ! -e $temporary/bad/missing ]] || fail 'missing core release left an output file'

FAKE_CORE_DRAFT=true expect_failure "$root/scripts/fetch-core.sh" v0.4.1 "$temporary/bad/draft"
FAKE_CORE_PRERELEASE=true expect_failure "$root/scripts/fetch-core.sh" v0.4.1 "$temporary/bad/prerelease"
FAKE_CORE_ASSETS='checksums.txt' expect_failure "$root/scripts/fetch-core.sh" v0.4.1 "$temporary/bad/no-archive"
FAKE_CORE_ASSETS='atelier_darwin_arm64.tar.gz' expect_failure "$root/scripts/fetch-core.sh" v0.4.1 "$temporary/bad/no-checksums"

# Checksum mismatch, missing entry, duplicate entry, or invalid hash must fail loudly.
printf 'cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc  atelier_darwin_arm64.tar.gz\n' \
  >"$core_fixtures/checksums-wrong.txt"
FAKE_CORE_CHECKSUMS_FILE="$core_fixtures/checksums-wrong.txt" \
  expect_failure "$root/scripts/fetch-core.sh" v0.4.1 "$temporary/bad/mismatch"
[[ ! -e $temporary/bad/mismatch ]] || fail 'checksum mismatch left an output file'

printf 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa  atelier_linux_arm64.tar.gz\n' \
  >"$core_fixtures/checksums-missing.txt"
FAKE_CORE_CHECKSUMS_FILE="$core_fixtures/checksums-missing.txt" \
  expect_failure "$root/scripts/fetch-core.sh" v0.4.1 "$temporary/bad/missing-entry"

printf '%s  atelier_darwin_arm64.tar.gz\n%s  atelier_darwin_arm64.tar.gz\n' \
  "$core_archive_sha" "$core_archive_sha" >"$core_fixtures/checksums-dup.txt"
FAKE_CORE_CHECKSUMS_FILE="$core_fixtures/checksums-dup.txt" \
  expect_failure "$root/scripts/fetch-core.sh" v0.4.1 "$temporary/bad/dup-entry"

printf 'not-a-sha  atelier_darwin_arm64.tar.gz\n' >"$core_fixtures/checksums-invalid.txt"
FAKE_CORE_CHECKSUMS_FILE="$core_fixtures/checksums-invalid.txt" \
  expect_failure "$root/scripts/fetch-core.sh" v0.4.1 "$temporary/bad/invalid-sha"

# Dev version strings are refused by fetch-core.sh.
expect_failure "$root/scripts/fetch-core.sh" v0.4.2-dev.8+afc9184 "$temporary/bad/dev-ver"

# Duplicate or symlink atelier members in the archive must be refused.
mkdir -p "$core_fixtures/dup-a" "$core_fixtures/dup-b" "$core_fixtures/symlink"
printf '#!/usr/bin/env bash\necho "Atelier CLI  v0.4.1"\n' >"$core_fixtures/dup-a/atelier"
printf '#!/usr/bin/env bash\necho "Atelier CLI  v9.9.9"\n' >"$core_fixtures/dup-b/atelier"
tar -cf "$core_fixtures/dup.tar" -C "$core_fixtures/dup-a" atelier
tar -rf "$core_fixtures/dup.tar" -C "$core_fixtures/dup-b" atelier
gzip -c "$core_fixtures/dup.tar" >"$core_fixtures/dup.tar.gz"
dup_sha=$(sha256_file "$core_fixtures/dup.tar.gz")
printf '%s  atelier_darwin_arm64.tar.gz\n' "$dup_sha" >"$core_fixtures/checksums-dup-tar.txt"
FAKE_CORE_ARCHIVE_FILE="$core_fixtures/dup.tar.gz" \
  FAKE_CORE_CHECKSUMS_FILE="$core_fixtures/checksums-dup-tar.txt" \
  expect_failure "$root/scripts/fetch-core.sh" v0.4.1 "$temporary/bad/dup-member"
[[ ! -e $temporary/bad/dup-member ]] || fail 'duplicate archive member left an output file'

ln -s /bin/sh "$core_fixtures/symlink/atelier"
tar -czf "$core_fixtures/symlink.tar.gz" -C "$core_fixtures/symlink" atelier
sym_sha=$(sha256_file "$core_fixtures/symlink.tar.gz")
printf '%s  atelier_darwin_arm64.tar.gz\n' "$sym_sha" >"$core_fixtures/checksums-sym-tar.txt"
FAKE_CORE_ARCHIVE_FILE="$core_fixtures/symlink.tar.gz" \
  FAKE_CORE_CHECKSUMS_FILE="$core_fixtures/checksums-sym-tar.txt" \
  expect_failure "$root/scripts/fetch-core.sh" v0.4.1 "$temporary/bad/sym-member"
[[ ! -e $temporary/bad/sym-member ]] || fail 'symlink archive member left an output file'

# Notes use actual ancestry, not merge dates or PR titles. Dev notes include
# Mac and core PRs (excluding OS-only PRs) and state the dev core stamp; stable
# notes link to the bundled core/vX.Y.Z release and list only Mac-side PRs
# (excluding unreleased core PRs and OS-only PRs).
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
change .github/workflows/mac-release.yml 'A Mac workflow change'
mac_workflow=$(git -C "$plan" rev-parse HEAD)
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
# Divergent parents: a core-only branch and an OS-only branch created BEFORE a
# Mac commit lands on main, then merged after it. Neither merge changes mac/
# relative to main (first parent), so stable notes must exclude both and dev
# notes must exclude the OS-only merge.
git -C "$plan" checkout -q -b core-divergent "$base"
change cmd/divergent 'A divergent core change'
git -C "$plan" checkout -q -b os-divergent "$base"
change os/divergent 'A divergent OS change'
git -C "$plan" checkout -q -
git -C "$plan" checkout -q master 2>/dev/null || git -C "$plan" checkout -q main
change mac/file 'Mac change before divergent merges'
git -C "$plan" merge -q --no-ff core-divergent -m 'Merge divergent core branch'
core_divergent_merged=$(git -C "$plan" rev-parse HEAD)
git -C "$plan" merge -q --no-ff os-divergent -m 'Merge divergent OS branch'
os_divergent_merged=$(git -C "$plan" rev-parse HEAD)
change mac/file 'A change without a PR number'
head=$(git -C "$plan" rev-parse HEAD)
{
  printf '%s\t10\tFirst change\thttps://example.invalid/pull/10\n' "$head"
  printf '%s\t11\tSecond change\thttps://example.invalid/pull/11\n' "$head"
  printf '%s\t13\tMerged change\thttps://example.invalid/pull/13\n' "$merged"
  printf '%s\t18\tMac workflow change\thttps://example.invalid/pull/18\n' "$mac_workflow"
  printf '%s\t9\tAlready released\thttps://example.invalid/pull/9\n' "$base"
  printf '%s\t12\tAnother branch\thttps://example.invalid/pull/12\n' other
  printf '%s\t14\tCore change\thttps://example.invalid/pull/14\n' "$core"
  printf '%s\t15\tMerged core change\thttps://example.invalid/pull/15\n' "$core_merged"
  printf '%s\t16\tOS change\thttps://example.invalid/pull/16\n' "$os_only"
  printf '%s\t17\tMerged OS change\thttps://example.invalid/pull/17\n' "$os_merged"
  printf '%s\t19\tDivergent core change\thttps://example.invalid/pull/19\n' "$core_divergent_merged"
  printf '%s\t20\tDivergent OS change\thttps://example.invalid/pull/20\n' "$os_divergent_merged"
} >"$FAKE_PULLS"

"$plan/mac/scripts/release-notes.sh" dev v0.4.2-dev.8+afc9184 "$head" "$base" >"$temporary/dev-range-notes"
# shellcheck disable=SC2016 # markdown inline code
grep -Fq 'Bundles Atelier Core `v0.4.2-dev.8+afc9184` (built from `main`).' "$temporary/dev-range-notes" ||
  fail 'dev notes omitted the dev core stamp'
grep -Fq -- '- First change ([#10](https://example.invalid/pull/10))' "$temporary/dev-range-notes" || fail 'dev notes missed a PR'
grep -Fq -- '- Second change ([#11](https://example.invalid/pull/11))' "$temporary/dev-range-notes" || fail 'dev notes lost a PR sharing a commit'
grep -Fq -- '- Merged change ([#13](https://example.invalid/pull/13))' "$temporary/dev-range-notes" || fail 'dev notes missed a merged PR'
grep -Fq -- '- Mac workflow change ([#18](https://example.invalid/pull/18))' "$temporary/dev-range-notes" || fail 'dev notes missed a Mac workflow PR'
grep -Fq -- '- Core change ([#14](https://example.invalid/pull/14))' "$temporary/dev-range-notes" || fail 'dev notes missed a bundled core PR'
grep -Fq -- '- Merged core change ([#15](https://example.invalid/pull/15))' "$temporary/dev-range-notes" || fail 'dev notes missed a merged bundled core PR'
grep -Fq -- '- Divergent core change ([#19](https://example.invalid/pull/19))' "$temporary/dev-range-notes" || fail 'dev notes missed a divergent core PR'
! grep -Eq 'Already released|Another branch' "$temporary/dev-range-notes" || fail 'dev notes included a PR outside the range'
! grep -Eq 'OS change|Merged OS change|Divergent OS change' "$temporary/dev-range-notes" || fail 'dev notes included an OS-only PR'

"$plan/mac/scripts/release-notes.sh" stable v0.4.1 "$head" "$base" >"$temporary/stable-range-notes"
# shellcheck disable=SC2016 # markdown inline code
grep -Fq 'Bundles Atelier Core [`v0.4.1`](https://github.com/jeremytondo/atelier/releases/tag/core/v0.4.1).' "$temporary/stable-range-notes" ||
  fail 'stable notes omitted the linked core release'
grep -Fq -- '- First change ([#10](https://example.invalid/pull/10))' "$temporary/stable-range-notes" || fail 'stable notes missed a Mac PR'
grep -Fq -- '- Merged change ([#13](https://example.invalid/pull/13))' "$temporary/stable-range-notes" || fail 'stable notes missed a merged Mac PR'
grep -Fq -- '- Mac workflow change ([#18](https://example.invalid/pull/18))' "$temporary/stable-range-notes" || fail 'stable notes missed a Mac workflow PR'
! grep -Eq 'Core change|Merged core change|Divergent core change' "$temporary/stable-range-notes" || fail 'stable notes included unreleased core PRs'
! grep -Eq 'OS change|Merged OS change|Divergent OS change' "$temporary/stable-range-notes" || fail 'stable notes included OS-only PRs'
! grep -Eq 'Already released|Another branch' "$temporary/stable-range-notes" || fail 'stable notes included a PR outside the range'

"$plan/mac/scripts/release-notes.sh" stable v0.4.1 "$head" >"$temporary/first-notes"
grep -Fq 'Already released' "$temporary/first-notes" || fail 'first stable release omitted earlier Mac history'
! grep -Eq 'Core change|Merged core change' "$temporary/first-notes" || fail 'first stable release included core PRs'

"$plan/mac/scripts/release-notes.sh" dev v0.4.2-dev.8+afc9184 "$head" "$head" >"$temporary/dev-empty-notes"
grep -Fq 'No pull requests changed the Mac app or core' "$temporary/dev-empty-notes" || fail 'empty dev range was not explained'
"$plan/mac/scripts/release-notes.sh" stable v0.4.1 "$head" "$head" >"$temporary/stable-empty-notes"
grep -Fq 'No pull requests changed the Mac app since the previous stable release.' "$temporary/stable-empty-notes" ||
  fail 'empty stable range was not explained'
expect_failure "$plan/mac/scripts/release-notes.sh" stable v0.4.2-dev.8+afc9184 "$head" "$base"

printf '%s\t45\tMake the CLI runnable\thttps://example.invalid/pull/45\n' \
  1111111111111111111111111111111111111111 >"$FAKE_PULLS"

dist="$temporary/dist"
mkdir -p "$dist"
asset='Atelier-0.3.0-112.zip'
printf 'notarized archive fixture\n' >"$dist/$asset"
sha256=$(sha256_file "$dist/$asset")
write_release_json() {
  cat >"$dist/release.json" <<JSON
{"channel":"$1","version":"0.3.0","build":"112","core":"$2","asset":"$asset","sha256":"$sha256","notarized":true}
JSON
}
write_release_json dev 'v0.4.2-dev.8+afc9184'
export FAKE_RELEASE_ARCHIVE="$dist/$asset"
export FAKE_RELEASE_EXISTS=true FAKE_TAG_EXISTS=true ATELIER_TAP_TOKEN=fixture
earlier='Atelier-0.3.0-111.zip'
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
grep -Fq "gh release edit mac/dev --repo jeremytondo/atelier --title Atelier for Mac Dev 0.3.0-dev.112 --prerelease --latest=false" "$events" ||
  fail 'rolling release metadata was not brought up to date'
# shellcheck disable=SC2016 # markdown inline code
grep -Fq 'Bundles Atelier Core `v0.4.2-dev.8+afc9184` (built from `main`).' "$FAKE_RELEASE_NOTES" ||
  fail 'published dev notes omitted the dev core version'
grep -Fxq 'brew install --cask jeremytondo/tap/atelier@dev' "$FAKE_RELEASE_NOTES" || fail 'dev install command missing'
grep -Fxq 'brew upgrade --cask atelier@dev' "$FAKE_RELEASE_NOTES" || fail 'dev upgrade command missing'
grep -Fxq "## What's Changed" "$FAKE_RELEASE_NOTES" || fail 'changes heading missing'
grep -Fq 'Make the CLI runnable ([#45]' "$FAKE_RELEASE_NOTES" || fail 'published notes omitted the PR'

# Updating a rolling release uses stable mac/ history, regardless of the dev tag.
: >"$events"
export FAKE_STABLE_TAGS=$'mac/v0.0.0\nmac/v0.0.1-dev.123'
export FAKE_RELEASE_ASSETS="$asset"
publish dev mac/dev >"$temporary/retry.out"
grep -Fq 'rev-list --first-parent 1111111111111111111111111111111111111111 ^mac/v0.0.0' "$events" ||
  fail 'rolling release did not use the stable baseline'
unset FAKE_STABLE_TAGS

# If the same commit-count asset name is already published with different bytes
# (for example, re-running dev on the same commit), publication fails closed
# before touching the tap or deleting any assets.
printf 'previously published archive bytes\n' >"$temporary/different-published.zip"
: >"$events"
FAKE_RELEASE_ARCHIVE="$temporary/different-published.zip" expect_failure publish dev mac/dev
grep -Fq 'merge a new commit on main' "$temporary/expected-failure.out" ||
  fail 'same-commit asset collision did not explain why it failed'
! grep -Eq '^git .* push ' "$events" || fail 'same-commit asset collision touched the tap'
! grep -Eq '^gh release delete-asset ' "$events" || fail 'same-commit asset collision deleted an asset'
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
grep -Fxq 'Title: Atelier for Mac Dev 0.3.0-dev.112' "$temporary/dry.out" || fail 'dry run omitted the title'
grep -Fq 'core v0.4.2-dev.8+afc9184' "$temporary/dry.out" || fail 'dry run omitted the core version'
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

# Stable publication refuses a dev manifest (even with an exact vX.Y.Z core
# version) and refuses a dev core stamp in a stable manifest before mutating anything.
: >"$events"
export FAKE_RELEASE_EXISTS=false FAKE_TAG_EXISTS=false FAKE_RELEASE_ASSETS=''
write_release_json dev 'v0.4.1'
expect_failure publish stable mac/v0.3.0
! grep -Eq '^gh release (create|upload|edit|delete)' "$events" || fail 'dev manifest with exact core mutated stable release'
write_release_json stable 'v0.4.2-dev.8+afc9184'
expect_failure publish stable mac/v0.3.0
! grep -Eq '^gh release (create|upload|edit|delete)' "$events" || fail 'stable release with dev core mutated a release'

# Stable publication uses a fresh versioned release, never the latest one, and
# links to the bundled core/vX.Y.Z release.
write_release_json stable 'v0.4.1'
: >"$events"
publish stable mac/v0.3.0 >"$temporary/stable-publish.out"
grep -Eq '^gh release create mac/v0\.3\.0 .* --title Atelier for Mac 0\.3\.0 --notes-file .* --latest=false --draft$' "$events" ||
  fail 'stable release was not created as a draft'
grep -Fxq "gh release upload mac/v0.3.0 --repo jeremytondo/atelier $dist/$asset" "$events" ||
  fail 'stable archive was not uploaded before publishing'
grep -Fxq 'gh release edit mac/v0.3.0 --repo jeremytondo/atelier --draft=false --latest=false' "$events" ||
  fail 'stable release was published as the latest'
! grep -Eq '^gh release delete-asset ' "$events" || fail 'stable publication deleted an asset'
# shellcheck disable=SC2016 # markdown inline code
grep -Fq 'Bundles Atelier Core [`v0.4.1`](https://github.com/jeremytondo/atelier/releases/tag/core/v0.4.1).' "$FAKE_RELEASE_NOTES" ||
  fail 'stable release notes omitted the linked core release'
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
grep -Fq 'rev-list --first-parent 1111111111111111111111111111111111111111 ^mac/v0.0.0' "$events" || fail 'stable range used the wrong tag'

# Creating a new rolling release uses the same title and notes as updating it.
write_release_json dev 'v0.4.2-dev.8+afc9184'
: >"$events"
export FAKE_STABLE_TAGS=mac/v0.0.0
publish dev mac/dev >"$temporary/first-dev.out"
grep -Fq -- '--title Atelier for Mac Dev 0.3.0-dev.112 --notes-file' "$events" || fail 'first dev release used the wrong title'
grep -Fq -- '--prerelease --latest=false' "$events" || fail 'first dev release could become the latest'
grep -Fq 'rev-list --first-parent 1111111111111111111111111111111111111111 ^mac/v0.0.0' "$events" || fail 'first dev did not fall back to stable'

echo 'Release behavior tests passed.'
