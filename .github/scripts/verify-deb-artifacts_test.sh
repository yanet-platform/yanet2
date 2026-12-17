#!/bin/bash
set -euo pipefail

export LC_ALL=C

repo_root=$(cd -- "$(dirname -- "$0")/../.." && pwd -P)
verifier=$repo_root/scripts/verify-deb-artifacts.sh
test_root=$(mktemp -d)
trap 'rm -rf "$test_root"' EXIT

fail() {
    echo "deb verifier test failed: $*" >&2
    exit 1
}

fake_bin=$test_root/bin
artifact_dir=$test_root/artifacts
mkdir -p "$fake_bin" "$artifact_dir"
printf '%s\n' '#!/bin/bash' 'exit 0' >"$fake_bin/dscverify"
chmod +x "$fake_bin/dscverify"
export PATH="$fake_bin:$PATH"

runtime=yanet2-controlplane_1.2.3_amd64.deb
meta=yanet2_1.2.3_amd64.deb

# Build a real package so the verifier has to inspect the installed payload.
build_package() {
    local package=$1
    local root=$2
    mkdir -p "$root/DEBIAN"
    cat >"$root/DEBIAN/control" <<EOF
Package: ${package%%_*}
Version: 1.2.3
Architecture: ${3:-amd64}
Maintainer: Test <test@example.org>
Description: Artifact verification fixture
EOF
    dpkg-deb --root-owner-group --build "$root" "$artifact_dir/$package" >/dev/null
}

root=$test_root/runtime
mkdir -p "$root/usr/bin" "$root/usr/lib" "$root/etc"
printf 'enabled: true\n' >"$root/etc/config.yaml"
binary=$root/usr/bin/yanet-controlplane
library=$root/usr/lib/libyanet.so.1
cc -g -O2 -x c -o "$binary" - <<<'int main(void) { return 0; }'
cc -g -O2 -shared -fPIC -x c -o "$library" - <<<'int value(void) { return 42; }'
objcopy --compress-debug-sections=zlib-gnu "$library"
ln -s libyanet.so.1 "$root/usr/lib/libyanet.so"
build_package "$runtime" "$root"
build_package "$meta" "$test_root/meta"

# The fixture starts as a build without the probes, which ships no diagnostic
# package; the diagnostic cases below switch the build and manifest theirs.
build_profiles=pkg.yanet2.nouprobe
extra=

write_changes() {
    local mode=$1
    local package
    {
        printf 'Version: 1.2.3\n\nFiles:\n'
        printf ' 00000000000000000000000000000000 1 misc optional %s\n' "$runtime"
        if [[ $mode == files-duplicate ]]; then
            printf ' 00000000000000000000000000000000 1 misc optional %s\n' "$runtime"
        fi
        printf ' 00000000000000000000000000000000 1 misc optional %s\n' "$meta"
        for package in $extra; do
            printf ' 00000000000000000000000000000000 1 misc optional %s\n' "$package"
        done
        printf '\n'
        [[ -z $build_profiles ]] || printf 'Built-For-Profiles: %s\n' "$build_profiles"
        [[ $mode != missing-checksums ]] || return 0
        printf '\nChecksums-Sha256:\n'
        [[ $mode != empty-checksums ]] || return 0
        printf ' 0000000000000000000000000000000000000000000000000000000000000000 1 %s\n' "$runtime"
        [[ $mode != mismatch ]] || return 0
        if [[ $mode == checksums-duplicate ]]; then
            printf ' 0000000000000000000000000000000000000000000000000000000000000000 1 %s\n' "$runtime"
        else
            printf ' 0000000000000000000000000000000000000000000000000000000000000000 1 %s\n' "$meta"
        fi
        for package in $extra; do
            printf ' 0000000000000000000000000000000000000000000000000000000000000000 1 %s\n' "$package"
        done
    } >"$artifact_dir/test.changes"
}

expect_failure() {
    local mode=$1
    local expected=$2
    write_changes "$mode"
    if "$verifier" "$artifact_dir" amd64 >"$test_root/failure.log" 2>&1; then
        fail "$mode unexpectedly passed"
    fi
    grep -Fq -- "$expected" "$test_root/failure.log" || {
        cat "$test_root/failure.log" >&2
        fail "$mode did not report: $expected"
    }
}

write_changes valid
"$verifier" "$artifact_dir" amd64 >/dev/null
expect_failure missing-checksums 'missing Checksums-Sha256 package manifest'
expect_failure empty-checksums 'empty Checksums-Sha256 package manifest'
expect_failure files-duplicate 'duplicate package files in Files'
expect_failure checksums-duplicate 'duplicate package files in Checksums-Sha256'
expect_failure mismatch 'Files and Checksums-Sha256 package lists differ'

touch "$artifact_dir/extra.ddeb"
expect_failure extra-symbols 'unexpected debug package: extra.ddeb'
rm "$artifact_dir/extra.ddeb"
rm "$artifact_dir/$meta"
meta=yanet2-controlplane-dbgsym_1.2.3_amd64.deb
build_package "$meta" "$test_root/meta"
expect_failure split-symbols 'unexpected debug package: yanet2-controlplane-dbgsym'
rm "$artifact_dir/$meta"

meta=yanet2-cli_1.2.3_amd64.deb
mkdir -p "$test_root/cli/usr/bin"
strip -o "$test_root/cli/usr/bin/yanet-cli" "$binary"
build_package "$meta" "$test_root/cli"
write_changes valid
"$verifier" "$artifact_dir" amd64 >/dev/null

for member in "$library" "$binary"; do
    strip --strip-debug -o "$test_root/stripped" "$member"
    mv "$member" "$test_root/original"
    mv "$test_root/stripped" "$member"
    build_package "$runtime" "$root"
    expect_failure "stripped ${member##*/}" "missing embedded DWARF in yanet2-controlplane: ${member#"$root"}"
    mv "$test_root/original" "$member"
done

mv "$binary" "$test_root/original"
for section in .debug_info .debug_abbrev .debug_line; do
    objcopy --remove-section="$section" "$test_root/original" "$binary"
    build_package "$runtime" "$root"
    expect_failure "missing $section" 'missing embedded DWARF in yanet2-controlplane: /usr/bin/yanet-controlplane'
done
mv "$test_root/original" "$binary"

# The diagnostic package is mandatory whenever the build includes the probes.
# $1: the unversioned dependency it declares, $2: the setup binary to ship.
build_uprobe() {
    local root=$test_root/uprobe
    local runtime_file
    rm -rf "$root"
    mkdir -p "$root/DEBIAN" "$root/usr/bin" "$root/usr/lib/yanet2/uprobe/bpftime"
    cat >"$root/DEBIAN/control" <<EOF
Package: yanet2-uprobe
Version: 1.2.3
Architecture: amd64
Maintainer: Test <test@example.org>
Depends: $1
Description: Diagnostic package fixture
EOF
    cp -- "$binary" "$root/usr/bin/yanet-uprobe"
    cp -- "${2:-$binary}" "$root/usr/lib/yanet2/uprobe/setup"
    : >"$root/usr/lib/yanet2/uprobe/cp_lock.bpf.o"
    for runtime_file in bpftime libbpftime-agent.so libbpftime-syscall-server.so; do
        cp -- "$binary" "$root/usr/lib/yanet2/uprobe/bpftime/$runtime_file"
    done
    dpkg-deb --root-owner-group --build "$root" "$artifact_dir/yanet2-uprobe_1.2.3_amd64.deb" >/dev/null
}

build_package "$runtime" "$root"
build_profiles=
write_changes valid
expect_failure missing-uprobe 'missing yanet2-uprobe'
extra=yanet2-uprobe_1.2.3_amd64.deb
build_uprobe unrelated
expect_failure uprobe-target 'yanet2-uprobe must depend on unversioned yanet2-controlplane'
build_uprobe yanet2-controlplane
write_changes valid
"$verifier" "$artifact_dir" amd64 >/dev/null
strip -o "$test_root/stripped" "$binary"
build_uprobe yanet2-controlplane "$test_root/stripped"
expect_failure stripped-setup 'missing embedded DWARF in yanet2-uprobe: /usr/lib/yanet2/uprobe/setup'
build_profiles=pkg.yanet2.nouprobe
extra=
rm "$artifact_dir/yanet2-uprobe_1.2.3_amd64.deb"

build_package "$runtime" "$test_root/meta"
expect_failure data-only 'no non-CLI ELF files found'

for arch in amd64 arm64; do
    artifact_dir=$test_root/sets/debs-24.04-$arch
    mkdir -p "$artifact_dir"
    runtime=yanet2-controlplane_1.2.3_$arch.deb
    meta=yanet2-cli_1.2.3_$arch.deb
    build_package "$runtime" "$root" "$arch"
    build_package "$meta" "$test_root/cli" "$arch"
    write_changes valid
    touch "$artifact_dir/test.buildinfo"
    printf '%s\n' "$runtime" "$meta" >>"$test_root/expected"
done
"$repo_root/.github/scripts/release-deb-artifacts.sh" "$test_root/sets" "$test_root/release" --expected-version 1.2.3
diff -u <(sort "$test_root/expected") <(find "$test_root/release" -type f -printf '%f\n' | sort)

echo 'deb artifact verifier tests passed'
