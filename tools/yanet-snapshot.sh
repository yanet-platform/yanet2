#!/usr/bin/env bash
# Runs yanet-snapshot, building it first.
#
# The tool is plain Go. Beside the toolchain it needs the generated
# protobuf code of the tree, which `make proto-go` writes once.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
binary="$root/tools/bin/yanet-snapshot"

mkdir -p "${binary%/*}"
(cd "$root" && CGO_ENABLED=0 go build -o "$binary" ./tools/yanet-snapshot)

exec "$binary" "$@"
