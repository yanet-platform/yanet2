# The vmap probe plugin: exports a vmap_probe object type so nativetest
# verifies slice mounting, reload retention and retirement across the plugin
# boundary.
vmap_probe_plugin = shared_module(
  'vmap_probe_dp',
  ['vmap_plugin.c'] + lib_module_abi_export_sources,
  name_prefix: 'lib',
  c_args: ['-fvisibility=hidden'],
  include_directories: yanet_rootdir,
  install: false,
)

vmap_probe_plugin_dir = meson.current_build_dir()
