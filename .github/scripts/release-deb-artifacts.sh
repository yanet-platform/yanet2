#!/bin/bash
set -euo pipefail
export LC_ALL=C
shopt -s nullglob

fail() {
    echo "Debian release: $*" >&2
    exit 1
}

[[ $# == 3 || ( $# == 4 && $4 == --include-2204 ) ]] ||
    fail "usage: $0 <artifacts> <output> <version> [--include-2204]"
artifacts=$(realpath "$1")
output=$2
version=${3:?expected release version}
sets=(debs-24.04-amd64 debs-24.04-arm64)
if [[ ${4:-} == --include-2204 ]]; then
    sets=(debs-22.04-amd64 "${sets[@]}")
fi
actual=("$artifacts"/debs-*)
diff -u <(printf '%s\n' "${sets[@]}") <(printf '%s\n' "${actual[@]##*/}") ||
    fail 'unexpected artifact sets'

for set in "${sets[@]}"; do
    dir=$artifacts/$set
    arch=${set##*-}
    manifests=("$dir"/*.changes)
    (( ${#manifests[@]} == 1 )) || fail "expected one .changes in $set"
    changes=${manifests[0]}
    # dscverify only reads SHA256 records on lines following a standalone header.
    grep -q '^Checksums-Sha256:[[:blank:]]*$' "$changes" || fail "missing SHA256 header in $changes"
    [[ $(grep-dctrl -n -s Version -F Checksums-Sha256 -r . "$changes") == "$version" ]] ||
        fail "expected version $version and SHA256 checksums in $changes"

    # dscverify skips absent files. Require the exact download before checking hashes.
    declared=$(dcmd printf '%s\n' "$changes" | sort)
    diff -u <(printf '%s\n' "$dir"/*) - <<<"$declared" || fail "incomplete or unexpected files in $set"
    dscverify --nosigcheck "$changes"

    # The source tag and its build profiles determine which components must exist.
    profiles=$(grep-dctrl -n -s Built-For-Profiles '' "$changes")
    expected=$(DEB_HOST_ARCH="$arch" DEB_BUILD_PROFILES="$profiles" dh_listpackages | sort)
    packages=()
    for file in "$dir"/*.deb "$dir"/*.ddeb; do
        id=$(dpkg-deb --show --showformat="\${Package}_\${Version}_\${Architecture}" "$file")
        name=${id%%_*}
        [[ $id == "${name}_${version}_${arch}" && ${file##*/} == "$id.${file##*.}" ]] ||
            fail "unexpected package identity $id in $file"
        if [[ $name == *-dbgsym ]]; then
            # Historical tags also ship symbols for the corresponding runtime package.
            [[ -f $dir/${name%-dbgsym}_${version}_${arch}.deb ]] || fail "orphan symbols: $file"
            [[ $file != *.ddeb || ! -f $dir/$id.deb ]] || fail "duplicate symbols: $name"
        else
            [[ $file == *.deb ]] || fail "unexpected debug archive: $file"
            packages+=("$name")
        fi
    done
    diff -u <(printf '%s\n' "${packages[@]}" | sort) - <<<"$expected" ||
        fail "package inventory mismatch in $set"
done

mkdir -- "$output"
cp -- "$artifacts"/debs-24.04-*/*.{deb,ddeb} "$output/"
