# The dataplane plugins of the fixture modules, alone in this directory.
#
# The dataplane loader maps each lib<name>_dp.so of a directory it scans to the
# module <name>, and finds an object type of a loaded plugin by its type name,
# so the Go tests are handed this directory and nothing else it would load
# lives in it. The plugin of the stash module with the state type is named
# outside that pattern, as it would collide with their plugins of their own; a
# test links it into a directory of its own. The plugins build under their own
# profile: a no_std plugin cannot unwind.
rust_sdk_fixture_plugin_names = [
  'libfixture_dp.so',
  'libtally_dp.so',
  'libfib_dp.so',
  'libassign_dp.so',
  'libhosts_dp.so',
  'libfixture_state_dp.so',
  'libstash_dp.so',
  'libsweep_dp.so',
  'libreplica_dp.so',
  'libpeek_dp.so',
  'libstash_state_plugin.so',
]
rust_sdk_fixture_plugins = custom_target(
  'rust-sdk-fixture-plugins',
  output: rust_sdk_fixture_plugin_names,
  command: [
    'sh', '-c',
    'set -eu; "$1" build --profile plugin --locked --manifest-path "$2" ' +
      '-p yanet-sdk-fixture --features plugin --examples --target "$3"; ' +
      'dir="$CARGO_TARGET_DIR/$3/plugin/examples"; shift 3; ' +
      'for plugin in "$@"; do cp -p "$dir/${plugin##*/}" "$plugin"; done',
    'sh', cargo, rust_manifest, rust_triple, '@OUTPUT@',
  ],
  env: rust_env,
  build_by_default: false,
  build_always_stale: true,
)
