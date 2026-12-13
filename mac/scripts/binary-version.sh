#!/usr/bin/env bash
# Read the local build of a bundled or downloaded atelier. Older releases
# print text even with --json and label the CLI build "Atelier Core".
set -euo pipefail
env -u ATELIER_SERVER -u ATELIER_HOST "$1" version |
  awk 'NR == 1 && /^Atelier (Core|CLI) / && NF == 3 { version = $3 }
       END { if (!version) exit 1; print version }'
