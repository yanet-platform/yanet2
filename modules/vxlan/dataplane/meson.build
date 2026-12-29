dp_dependencies = [
  lib_common_dep,
  libdpdk_inc_dep,
]

dp_sources = files(
  'dataplane.c',
)

lib_vxlan_dp = static_library(
  'module_vxlan_dp',
  dp_sources,
  dependencies: dp_dependencies,
  install: false,
)

lib_vxlan_dp_dep = declare_dependency(
  link_with: lib_vxlan_dp,
  link_args: [
    '-Wl,--require-defined=new_module_vxlan',
    '-Wl,--export-dynamic-symbol=new_module_vxlan',
  ],
  dependencies: dp_dependencies,
)

dataplane_module_deps += lib_vxlan_dp_dep
