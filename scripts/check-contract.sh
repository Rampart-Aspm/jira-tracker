#!/usr/bin/env bash
# api/tracker/v1 is a copy of Rampart's contract for ticket trackers (pkg/api/tracker/v1/tracker.proto in the Rampart repository, which owns it).
# This fails when the copy differs from Rampart's, apart from the go_package line. RAMPART_REF picks the branch or tag (default main).
set -euo pipefail
here=$(cd "$(dirname "$0")/.." && pwd)
ref=${RAMPART_REF:-main}
url="https://raw.githubusercontent.com/taha2samy-3/Rampart/${ref}/pkg/api/tracker/v1/tracker.proto"
norm() { sed 's#^option go_package = .*#option go_package = "-";#'; }
diff <(curl -fsSL "$url" | norm) <(norm < "$here/api/tracker/v1/tracker.proto") \
  || { echo "the vendored contract differs from $url" >&2; exit 1; }
echo "the vendored contract is Rampart's ($ref)"
