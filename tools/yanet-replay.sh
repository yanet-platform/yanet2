#!/usr/bin/env bash
# Runs yanet-replay: reproduces a captured configuration on the dataplane
# of this build and sends a capture through it.
#
#	usage: tools/yanet-replay.sh SNAPSHOT [PCAP] [flags]         in capture order
#	       tools/yanet-replay.sh SNAPSHOT PCAP --bench [flags]   benchmark
#	       tools/yanet-replay.sh SNAPSHOT --serve ADDR [flags]   served for clients
#
# The replay is a test of the tree: the dataplane runs on the harness of
# the tests, in a helper process that only test code drives. The tree has
# to be built once, and built again when its C layout changes:
#
#	meson setup build && make go-test-prepare
#
# The flags of the replay go through as they are, and -h lists them. After
# --bench the flags of a benchmark go through to go test as well: -count 6,
# -benchtime 1s and -cpu 1. A benchmark prints its rows to the standard
# output and its report to the error output, so the rows can be saved.
set -euo pipefail

usage() {
	sed -n '/^#\tusage:/,/^#$/p' "${BASH_SOURCE[0]}" | sed 's/^#\t\?//' >&2
}

root=$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)
cd "$root"
export CGO_ENABLED=0

helper="${YANET_NATIVE_DATAPLANE:-build/tests/native/dataplane-helper}"
if [ ! -x "$helper" ]; then
	echo "yanet-replay: $helper is missing; run: meson setup build && make go-test-prepare" >&2
	exit 1
fi

binary="$root/tools/bin/yanet-replay"
mkdir -p "${binary%/*}"
go test -c -o "$binary" ./tools/yanet-replay

[ $# -ge 1 ] || { usage; exit 2; }
arguments=()
if [ $# -ge 1 ] && [ -n "$1" ] && [[ "$1" != -* ]]; then
	arguments=(-snapshot "$1")
	shift
	if [ $# -ge 1 ] && [ -n "$1" ] && [[ "$1" != -* ]]; then
		arguments+=(-pcap "$1")
		shift
	fi
fi
selected=(-test.run '^Test_Replay_CaptureOrder$')
verbose=(-test.v)
for argument in "$@"; do
	case "$argument" in
	--bench) selected=(-test.run '^$' -test.bench '^Benchmark_Replay_Windows$'); verbose=() ;;
	-count | -count=* | -benchtime | -benchtime=* | -cpu | -cpu=*)
		arguments+=("-test.${argument#-}") ;;
	*) arguments+=("$argument") ;;
	esac
done

exec "$binary" ${verbose[@]+"${verbose[@]}"} "${selected[@]}" "${arguments[@]}"
