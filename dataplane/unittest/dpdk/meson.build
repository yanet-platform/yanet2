dp_port_test = executable(
  'dataplane-port-name-test',
  'main.c',
  c_args: yanet_test_c_args,
  include_directories: yanet_rootdir,
  dependencies: [lib_dataplane_dep, libdpdk_dep],
)
test('dataplane_port_name', dp_port_test)
