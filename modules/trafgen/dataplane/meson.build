dp_dependencies = [
  lib_common_dep,
  libdpdk_inc_dep,
]

dp_sources = files(
  'dataplane.c',
)

lib_trafgen_dp = static_library(
  'module_trafgen_dp',
  dp_sources,
  dependencies: dp_dependencies,
  install: false,
)

lib_trafgen_dp_dep = declare_dependency(
  link_with: lib_trafgen_dp,
  link_args: [
    '-Wl,--require-defined=new_module_trafgen',
    '-Wl,--export-dynamic-symbol=new_module_trafgen',
  ],
  dependencies: dp_dependencies,
)

dataplane_module_deps += lib_trafgen_dp_dep
