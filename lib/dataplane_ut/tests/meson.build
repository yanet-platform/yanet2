smoke_test_c_args = []
smoke_test_dependencies = [
  lib_dataplane_ut_dep,
  lib_logging_dep,
  lib_dev_plain_dp_dep,
  lib_agent_cp_dep,
  libdpdk_test_dep,
]

if not dataplane_only
  smoke_test_c_args += ['-DYANET_DATAPLANE_UT_CONTROLPLANE']
  smoke_test_dependencies += [
    lib_dev_plain_api_dep,
    lib_decap_dp_dep,
    lib_errors_dep,
    lib_packet_dp_dep,
  ]
endif

smoke_test = executable(
  'dataplane_ut_smoke_test',
  ['smoke_test.c'],
  c_args: smoke_test_c_args,
  dependencies: smoke_test_dependencies,
  include_directories: yanet_rootdir,
)
test('dataplane_ut_smoke', smoke_test, suite: 'dataplane_ut')

if not dataplane_only
  run_module_test = executable(
    'run_module_test',
    ['run_module_test.c'],
    c_args: ['-DYANET_DATAPLANE_UT_CONTROLPLANE'],
    dependencies: [
      lib_dataplane_ut_dep,
      lib_logging_dep,
      lib_dev_plain_dp_dep,
      lib_dev_plain_api_dep,
      lib_agent_cp_dep,
      lib_decap_dp_dep,
      lib_errors_dep,
      lib_packet_dp_dep,
      libdpdk_test_dep,
    ],
    include_directories: yanet_rootdir,
  )
  test('run_module', run_module_test, suite: 'dataplane_ut')
endif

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

if not dataplane_only
  entry_deadline_test = executable(
    'entry_deadline_test',
    ['entry_deadline_test.c'],
    c_args: ['-DYANET_DATAPLANE_UT_CONTROLPLANE'],
    dependencies: [
      lib_dataplane_ut_dep,
      lib_logging_dep,
      lib_dev_plain_dp_dep,
      lib_dev_plain_api_dep,
      lib_dev_trafgen_dp_dep,
      lib_dev_trafgen_api_dep,
      lib_agent_cp_dep,
      lib_errors_dep,
      lib_packet_dp_dep,
      libdpdk_test_dep,
    ],
    include_directories: yanet_rootdir,
    export_dynamic: true,
  )
  test('entry_deadline', entry_deadline_test, suite: 'dataplane_ut')
endif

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
