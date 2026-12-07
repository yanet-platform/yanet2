dependencies = [
  lib_common_dep,
  lib_config_cp_dep,
  lib_dp_zone_dep,
  lib_errors_dep,
]

sources = files(
  'agent.c',
)

lib_agent_cp = static_library(
  'agent',
  sources,
  dependencies: dependencies,
  install: false,
)

lib_agent_cp_dep = declare_dependency(
  link_with: lib_agent_cp,
  dependencies: dependencies,
  include_directories: yanet_rootdir,
)

# Dataplane-only builds do not need control-plane counter snapshots.
if not dataplane_only
  agent_counters_deps = [
    lib_common_dep,
    lib_config_cp_dep,
    lib_errors_dep,
    lib_counter_pattern_dep,
  ]

  lib_agent_counters = static_library(
    'agent_counters',
    files('counters.c'),
    dependencies: agent_counters_deps,
    install: false,
  )

  lib_agent_counters_dep = declare_dependency(
    link_with: lib_agent_counters,
    dependencies: agent_counters_deps,
    include_directories: yanet_rootdir,
  )

  test_agent_attach = executable(
    'agent_attach_test',
    'agent_test.c',
    dependencies: [
      lib_agent_counters_dep,
      lib_agent_cp_dep,
      lib_config_dp_dep,
      lib_config_cp_dep,
      lib_logging_dep,
      lib_errors_dep,
    ],
    include_directories: yanet_rootdir,
  )
  test('agent_attach', test_agent_attach, suite: ['lib'])
endif
