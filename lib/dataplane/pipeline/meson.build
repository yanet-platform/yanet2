dependencies = [
  lib_common_dep,
  libdpdk_inc_dep,
]

sources = files(
  'pipeline.c',
)

lib_pipeline_dp = static_library(
  'pipeline',
  sources,
  dependencies: dependencies,
  install: false,
)

lib_pipeline_dp_dep = declare_dependency(
  link_with: [lib_pipeline_dp],
  include_directories: yanet_rootdir,
  dependencies: dependencies,
)
