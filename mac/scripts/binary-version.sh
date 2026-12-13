#!/usr/bin/env bash
# Verify the binary itself without asking the server or Mac helper. Older
# releases ignore the environment switch and label the build "Atelier Core".
set -euo pipefail
env -u ATELIER_SERVER -u ATELIER_HOST ATELIER_PACKAGE_BUILD_ONLY=1 "$1" version |
  awk 'NR == 1 && /^Atelier (Core|CLI) / && NF == 3 { version = $3 }
       END { if (!version) exit 1; print version }'
