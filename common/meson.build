lib_common_dep = declare_dependency(
  include_directories: [yanet_rootdir],
)

if not dataplane_only
  # Make tracks both the Go source in the checkout and the binary schema in
  # the build tree. Either can be removed independently.
  go_proto_targets += custom_target(
    'common-flatbuffers',
    output: 'all.bfbs',
    command: [
      find_program('make'), '-C', meson.project_source_root(),
      meson.current_build_dir() / 'all.bfbs',
    ],
    build_always_stale: true,
    build_by_default: true,
  )
  subdir('commonpb')
  subdir('filterpb')
  subdir('readinesspb')
endif

