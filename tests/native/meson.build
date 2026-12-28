# The dataplane test harness as a process, for the native control plane's
# tests.
#
# The Go client in controlplane/native/nativetest starts it on storage it
# creates and drives it through that storage, so those tests need no cgo. The
# helper is built here, never installed, and only where the native layouts
# are generated: it takes its protocol version from there.
if yanet_go_binaries and native_layout_enabled
  native_dataplane_helper = executable(
    'dataplane-helper',
    # Compile dispatch with handler timing only in this executable. Its
    # definitions satisfy the worker before the static pipeline archive.
    files('dataplane_helper/main.c', '../../lib/dataplane/pipeline/pipeline.c'),
    native_layout_gen[1],
    c_args: ['-DYANET_PROFILE_MODULES'],
    dependencies: [
      lib_dataplane_ut_timed_dep,
      lib_logging_dep,
      libdpdk_test_dep,
    ] + dataplane_module_deps + dataplane_object_deps + dataplane_device_deps,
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
