#!/bin/bash
# Run only inside the disposable offline preparation guest.
set -euo pipefail
/usr/bin/jq --version >/dev/null
/usr/bin/sudo /usr/bin/install -d -o root -g wheel -m 755 /usr/local/libexec /usr/local/share/atelier-test
/usr/bin/sudo /bin/ln -s /usr/bin/jq /usr/local/share/atelier-test/jq
/usr/bin/defaults write com.apple.dock mru-spaces -bool false
/bin/cat > accessibility <<'PROBE'
# INSERT_PROBE
PROBE
/usr/bin/sudo /usr/bin/install -o root -g wheel -m 755 accessibility /usr/local/libexec/atelier-test-accessibility
