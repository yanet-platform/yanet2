l3b_guard_test = executable(
  'l3b_guard_test',
  'l3b_guard_test.c',
  include_directories: yanet_rootdir,
  dependencies: [
    libdpdk_inc_dep,
    lib_common_dep,
    lib_lib_utils_dep,
    lib_logging_dep,
    lib_packet_dp_dep,
  ],
)

test('l3b_guard', l3b_guard_test, suite: 'l3b')
