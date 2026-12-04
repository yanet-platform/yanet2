smoke_test = executable(
  'dataplane_ut_smoke_test',
  ['smoke_test.c'],
  dependencies: [
    lib_dataplane_ut_dep,
    lib_logging_dep,
    lib_dev_plain_dp_dep,
    lib_agent_cp_dep,
    libdpdk_test_dep,
  ],
  include_directories: yanet_rootdir,
)
test('dataplane_ut_smoke', smoke_test, suite: 'dataplane_ut')

worker_counters_test = executable(
  'worker_counters_test',
  ['worker_counters_test.c'],
  dependencies: [
    lib_dataplane_ut_dep,
    lib_logging_dep,
    lib_agent_cp_dep,
    lib_worker_dp_dep,
    libdpdk_test_dep,
  ],
  include_directories: yanet_rootdir,
)
test('worker_counters', worker_counters_test, suite: 'dataplane_ut')

subdir('loader_plugin')

loader_test = executable(
  'loader_test',
  ['loader_test.c'],
  c_args: [
    '-DLOADER_PLUGIN_DIR="@0@"'.format(loader_probe_plugin_dir),
  ],
  dependencies: [
    lib_dataplane_ut_dep,
    lib_logging_dep,
    lib_agent_cp_dep,
    lib_config_dp_dep,
    lib_dp_zone_dep,
    libdpdk_test_dep,
  ],
  include_directories: [yanet_rootdir, loader_probe_include],
)
test(
  'loader_plugin_types',
  loader_test,
  depends: loader_probe_plugin,
  suite: 'dataplane_ut',
)

nat64state_ops_test = executable(
  'nat64state_ops_test',
  ['nat64state_ops_test.c'],
  dependencies: [
    lib_dataplane_ut_dep,
    lib_fwstate_registry_dep,
    libdpdk_test_dep,
  ],
  include_directories: yanet_rootdir,
)
test('nat64state_ops', nat64state_ops_test, suite: 'dataplane_ut')

storage_layout_test = executable(
  'storage_layout_test',
  ['storage_layout_test.c'],
  dependencies: [
    lib_config_dp_dep,
    lib_dp_zone_dep,
    lib_logging_dep,
    libdpdk_test_dep,
  ],
  include_directories: yanet_rootdir,
)
test('storage_layout', storage_layout_test, suite: 'dataplane_ut')

packet_run_test = executable(
  'packet_run_test',
  ['packet_run_test.c'],
  dependencies: [
    lib_common_dep,
    lib_logging_dep,
    libdpdk_test_dep,
  ],
  include_directories: yanet_rootdir,
)
test('packet_run', packet_run_test, suite: 'dataplane_ut')
