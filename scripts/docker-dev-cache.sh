# Sourced by the development Docker launchers when a persistent cache is selected.
dev_cache_args() {
    local checkout=$1 root=$2 key path
    local cargo=${YANET_DOCKER_CARGO_CACHE:-$root/cargo}
    if [[ $root != /* || $cargo != /* ]]; then
        echo 'Docker and Cargo cache directories must be absolute paths' >&2
        return 1
    fi
    case "$root$cargo" in
        *,*|*\"*) echo 'Cache paths cannot contain commas or double quotes' >&2; return 1 ;;
    esac
    key=$(printf '%s' "$checkout" | shasum -a 256 | cut -d ' ' -f1) || return
    for path in "$root/gomodcache" "$root/gocache/$key" "$root/ccache" "$cargo/registry" "$cargo/git"; do
        if ! mkdir -p -- "$path" || [ ! -w "$path" ] || [ ! -x "$path" ]; then
            printf 'Cannot use Docker cache directory: %s\n' "$path" >&2
            return 1
        fi
    done
    # Cargo coordinates downloads through locks at CARGO_HOME, not under registry/.
    for path in .package-cache .package-cache-mutate; do
        touch -- "$cargo/$path" || return
    done
    cache_args=(
        --mount "type=bind,source=$root/gomodcache,target=/tmp/gomodcache"
        --mount "type=bind,source=$root/gocache/$key,target=/tmp/gocache"
        --mount "type=bind,source=$root/ccache,target=/ccache"
        --mount "type=bind,source=$cargo/registry,target=/root/.cargo/registry"
        --mount "type=bind,source=$cargo/git,target=/root/.cargo/git"
        --mount "type=bind,source=$cargo/.package-cache,target=/root/.cargo/.package-cache"
        --mount "type=bind,source=$cargo/.package-cache-mutate,target=/root/.cargo/.package-cache-mutate"
        -e GOMODCACHE=/tmp/gomodcache -e GOCACHE=/tmp/gocache
        -e CARGO_HOME=/root/.cargo -e CARGO_CACHE_AUTO_CLEAN_FREQUENCY=never -e CCACHE_DIR=/ccache
        -e CCACHE_COMPILERCHECK=content -e CCACHE_MAXSIZE=20G
    )
}
