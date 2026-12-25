#!/usr/bin/env bash
# Runs yanet-snapshot, building it first.
#
# Generate the Go bindings once with `make proto-go flatbuffers-go` before
# building the tool. No dataplane build is needed.
set -euo pipefail

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
binary="$root/tools/bin/yanet-snapshot"

mkdir -p "${binary%/*}"
(cd "$root" && CGO_ENABLED=0 go build -o "$binary" ./tools/yanet-snapshot)

exec "$binary" "$@"
