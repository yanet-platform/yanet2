mirror_filter_lookup_test = executable(
  'mirror_filter_lookup_test',
  'filter_lookup_test.c',
  c_args: yanet_test_c_args,
  include_directories: yanet_rootdir,
  dependencies: [
    libdpdk_inc_dep,
    lib_common_dep,
    lib_lib_utils_dep,
    lib_logging_dep,
    lib_packet_dp_dep,
  ],
)

test('mirror_filter_lookup', mirror_filter_lookup_test, suite: 'mirror')
