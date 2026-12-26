ownership_deps = [
  lib_common_dep,
  lib_packet_dp_dep,
  lib_l3state_dep,
  lib_statemap_dep,
  libdpdk_inc_dep,
]

lib_l3b_ownership = static_library(
  'l3b_ownership',
  'ownership.c',
  dependencies: ownership_deps,
  install: false,
)

lib_l3b_ownership_dep = declare_dependency(
  link_with: lib_l3b_ownership,
  dependencies: ownership_deps,
  link_args: [
    '-Wl,--require-defined=new_object_l3b_ownership',
    '-Wl,--export-dynamic-symbol=new_object_l3b_ownership',
  ],
)

dataplane_module_deps += lib_l3b_ownership_dep
