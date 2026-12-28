# The dataplane test harness as a process, for the native control plane's
# tests.
#
# The Go client in controlplane/native/nativetest starts it on storage it
# creates and drives it through that storage, so those tests need no cgo. The
# helper is built here, never installed, and only where the native layouts
# are generated: it takes its protocol version from there.
if yanet_go_binaries and native_layout_enabled
  native_module_deps = []
  foreach dep : dataplane_module_deps
    native_module_deps += dep == lib_l3b_dp_dep ? lib_l3b_dp_test_dep : dep
  endforeach
  native_dataplane_helper = executable(
    'dataplane-helper',
    files('dataplane_helper/main.c'),
    native_layout_gen[1],
    dependencies: [
      lib_dataplane_ut_timed_dep,
      lib_logging_dep,
      libdpdk_test_dep,
    ] + native_module_deps + dataplane_object_deps + dataplane_device_deps,
    # Plugins loaded at run time resolve the dataplane symbols they call
    # against the helper.
    export_dynamic: true,
    build_by_default: true,
  )
  native_test_deps += native_dataplane_helper
  # The client's own tests load the harness loader and vmap probe plugins.
  native_test_deps += loader_probe_plugin
  native_test_deps += vmap_probe_plugin
endif
