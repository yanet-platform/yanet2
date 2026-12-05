dependencies = [
  lib_common_dep,
  lib_errors_dep,
]

sources = files(
  'counters.c',
)

lib_counters = static_library(
  'counters',
  sources,
  dependencies: dependencies,
  install: false,
)

lib_counters_dep = declare_dependency(
  link_with: [lib_counters],
  include_directories: yanet_rootdir,
  dependencies: dependencies,
)

# Name filtering is used only by the control-plane reader.
if not dataplane_only
  lib_counter_pattern = static_library(
    'counter_pattern',
    files('counter_pattern.c'),
    dependencies: [lib_common_dep],
    install: false,
  )

  lib_counter_pattern_dep = declare_dependency(
    link_with: [lib_counter_pattern],
    include_directories: yanet_rootdir,
    dependencies: [lib_common_dep],
  )

  test_counter_pattern = executable(
    'counter_pattern_test',
    'counter_pattern_test.c',
    dependencies: [lib_counter_pattern_dep, lib_common_dep, lib_logging_dep],
    include_directories: yanet_rootdir,
  )
  test('counter_pattern', test_counter_pattern, suite: ['lib'])
endif

# Tests
counter_storage_test = executable(
  'counter_storage_test',
  'storage_test.c',
  dependencies: [lib_counters_dep, lib_common_dep, lib_logging_dep, lib_errors_dep],
  include_directories: yanet_rootdir,
)
test('counter_storage_oom', counter_storage_test, suite: ['lib'])

counter_registry_test = executable(
  'counter_registry_test',
  'registry_test.c',
  dependencies: [lib_counters_dep, lib_common_dep, lib_logging_dep, lib_errors_dep],
  include_directories: yanet_rootdir,
)
test('counter_registry_lifecycle', counter_registry_test, suite: ['lib'])
