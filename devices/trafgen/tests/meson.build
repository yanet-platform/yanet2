trafgen_leak_test = executable(
  'trafgen_leak_test',
  'leak_test.c',
  dependencies: [
    lib_dev_trafgen_api_dep,
    lib_common_dep,
    lib_logging_dep,
  ],
  include_directories: yanet_rootdir,
)
test('trafgen_leak', trafgen_leak_test, suite: 'devices')

trafgen_frames_test = executable(
  'trafgen_frames_test',
  'frames_test.c',
  dependencies: [
    lib_dataplane_ut_dep,
    lib_dev_trafgen_api_dep,
    lib_logging_dep,
    lib_errors_dep,
    lib_agent_cp_dep,
    lib_dev_trafgen_dp_dep,
    lib_dev_plain_dp_dep,
    libdpdk_test_dep,
  ],
  include_directories: yanet_rootdir,
)
test('trafgen_frames', trafgen_frames_test, suite: 'devices')
