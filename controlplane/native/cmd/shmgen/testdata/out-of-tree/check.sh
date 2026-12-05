#!/bin/sh
set -eu

arch=${1:-amd64}
example=$(CDPATH= cd -- "$(dirname -- "$0")" && pwd)
root=$(CDPATH= cd -- "$example/../../../../../.." && pwd)
case "$arch" in
    amd64) target=x86_64-unknown-linux-gnu ;;
    arm64) target=aarch64-unknown-linux-gnu ;;
    *) echo 'usage: check.sh [amd64|arm64]' >&2; exit 2 ;;
esac

export CARGO_TARGET_AARCH64_UNKNOWN_LINUX_GNU_LINKER=${CARGO_TARGET_AARCH64_UNKNOWN_LINUX_GNU_LINKER:-aarch64-linux-gnu-gcc}
cargo +1.100.0 build --locked --manifest-path "$example/Cargo.toml" --release --target "$target"
binary="$example/target/$target/release/layout-example"
cd "$root"
go run ./controlplane/native/cmd/shmgen \
    -language rust -binary "$binary" -package view \
    -out "$example/view/layout_$arch.go" \
    -test "$example/view/layout_${arch}_test.go" \
    -import github.com/yanet-platform/yanet2/controlplane/native/cmd/shmgen/testdata/out-of-tree/view \
    layout_example::Config=Config layout_example::Route=Route \
    layout_example::Action=Action layout_example::Limits=Limits

export RUST_LAYOUT_FACTS="$example/view/facts-$arch.json"
if [ "$arch" = arm64 ]; then
    qemu-aarch64 -L /usr/aarch64-linux-gnu "$binary" --facts > "$RUST_LAYOUT_FACTS"
    CGO_ENABLED=0 GOARCH=arm64 go test -count=1 \
        -exec 'qemu-aarch64 -L /usr/aarch64-linux-gnu' \
        ./controlplane/native/cmd/shmgen/testdata/out-of-tree/view
else
    "$binary" --facts > "$RUST_LAYOUT_FACTS"
    CGO_ENABLED=0 GOARCH=amd64 go test -count=1 \
        ./controlplane/native/cmd/shmgen/testdata/out-of-tree/view
fi
