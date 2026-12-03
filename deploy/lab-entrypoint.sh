#!/bin/sh
set -eu

runtime_dir=/tmp/yanet2/tests/functional
source_dir=/opt/yanet2/tests/functional
ready_marker=/tmp/yanet2/lab-ready

mkdir -p "$runtime_dir"
rm -f "$ready_marker" "$runtime_dir"/*.tmp
for source in "$source_dir"/*.qcow2; do
	[ -f "$source" ] || continue
	destination="$runtime_dir/$(basename "$source")"
	temporary="$destination.tmp"
	if [ -f "$destination" ] && qemu-img info "$destination" >/dev/null 2>&1; then
		continue
	fi
	rm -f "$temporary"
	cp --reflink=auto --sparse=always "$source" "$temporary"
	if ! qemu-img info "$temporary" >/dev/null 2>&1; then
		echo "yanet-lab: invalid QCOW2 image $source" >&2
		exit 1
	fi
	mv -f "$temporary" "$destination"
done

image_path="$runtime_dir/yanet-test.qcow2"
if [ ! -r "$image_path" ]; then
	echo "yanet-lab: QEMU image was not staged in $runtime_dir" >&2
	exit 1
fi
if ! qemu-img info "$image_path" >/dev/null 2>&1; then
	echo "yanet-lab: invalid QCOW2 image $image_path" >&2
	exit 1
fi
touch "$ready_marker"

if [ -z "${YANET_QEMU_IMAGE:-}" ]; then
	export YANET_QEMU_IMAGE="$image_path"
fi
exec "$@"
