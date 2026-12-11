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

l3b_layout_header_test = executable(
  'l3b_layout_header_test',
  'l3b_layout_header_test.c',
  c_args: yanet_test_c_args,
  include_directories: yanet_rootdir,
)
test('l3b_layout_header', l3b_layout_header_test, suite: 'l3b')

l3b_layout_test = executable(
  'l3b_layout_test',
  'l3b_layout_test.c',
  c_args: yanet_test_c_args,
  include_directories: yanet_rootdir,
)
test('l3b_layout', l3b_layout_test, suite: 'l3b')

l3b_snapshot_test = executable(
  'l3b_accepted_snapshot_test',
  'l3b_accepted_snapshot_test.c',
  c_args: yanet_test_c_args,
  include_directories: yanet_rootdir,
  dependencies: [lib_dataplane_ut_dep, libdpdk_test_dep],
)
test('l3b_accepted_snapshot', l3b_snapshot_test, suite: 'l3b')
