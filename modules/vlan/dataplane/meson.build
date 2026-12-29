dp_dependencies = [
  lib_common_dep,
  libdpdk_inc_dep,
]

dp_sources = files(
  'dataplane.c',
)

lib_vlan_dp = static_library(
  'module_vlan_dp',
  dp_sources,
  dependencies: dp_dependencies,
  install: false,
)

lib_vlan_dp_dep = declare_dependency(
  link_with: lib_vlan_dp,
  link_args: [
    '-Wl,--require-defined=new_module_vlan',
    '-Wl,--export-dynamic-symbol=new_module_vlan',
  ],
  dependencies: dp_dependencies,
)

dataplane_module_deps += lib_vlan_dp_dep
