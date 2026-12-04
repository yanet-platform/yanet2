classify_smoke = executable(
  'classify_smoke',
  ['smoke.c'],
  dependencies: [lib_common_dep, libdpdk_inc_dep],
  include_directories: yanet_rootdir,
)

test('classify_smoke', classify_smoke, suite: ['filter'])

# The allocation failure injector lets the net6 tests refuse any one
# allocation of a compile; classes stored four to a chunk make the class
# store cross chunks.
classify_net6 = executable(
  'classify_net6',
  ['net6.c'],
  c_args: yanet_test_c_args + ['-include', meson.project_source_root() / 'lib/classify/tests/oom_shim.h', '-DFILTER_NET6_CLASS_CHUNK_BITS=2'],
  dependencies: [lib_common_dep, lib_classify_compiler_dep, lib_lib_utils_dep, libdpdk_inc_dep],
  include_directories: yanet_rootdir,
)

test('classify_net6', classify_net6, suite: ['filter'])

classify_core = executable(
  'classify_core',
  ['core.c'],
  c_args: yanet_test_c_args,
  dependencies: [lib_common_dep, lib_classify_compiler_dep, lib_lib_utils_dep, libdpdk_inc_dep],
  include_directories: yanet_rootdir,
)

test('classify_core', classify_core, suite: ['filter'])

classify_fragment = executable(
  'classify_fragment',
  ['fragment.c'],
  c_args: yanet_test_c_args,
  dependencies: [lib_common_dep, lib_classify_compiler_dep, libdpdk_inc_dep],
  include_directories: yanet_rootdir,
)

test('classify_fragment', classify_fragment, suite: ['filter'])

classify_context_names = executable(
  'classify_context_names',
  ['context_names.c'],
  c_args: yanet_test_c_args,
  dependencies: [lib_common_dep, lib_classify_compiler_dep, lib_logging_dep, libdpdk_inc_dep],
  include_directories: yanet_rootdir,
)

test('classify_context_names', classify_context_names, suite: ['filter'])

# The join is built in with colliding class hashes and a count of the cells
# it interns.
classify_join_test = executable(
  'classify_join_test',
  ['join.c', '../compiler/helper.c'],
  c_args: yanet_test_c_args + ['-DJOIN_TEST'],
  link_args: ['-Wl,--wrap=malloc'],
  dependencies: [lib_common_dep, libdpdk_inc_dep],
  include_directories: yanet_rootdir,
)
test('classify_join_test', classify_join_test, suite: ['filter'])

classify_net_hash = executable(
  'classify_net_hash',
  ['net_hash.c'],
  c_args: yanet_test_c_args,
  dependencies: [lib_common_dep, lib_classify_compiler_dep, libdpdk_inc_dep],
  include_directories: yanet_rootdir,
)
test('classify_net_hash', classify_net_hash, suite: ['filter'])
