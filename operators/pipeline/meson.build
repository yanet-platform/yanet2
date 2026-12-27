install_data(
    'etc/yanet2/yanet-pipeline-operator-default.yaml',
    install_dir: '/etc/yanet2',
)

if yanet_go_binaries
  custom_target(
      'yanet-pipeline-operator',
      output: 'yanet-pipeline-operator',
      command: [
          go,
          'build',
          '-buildvcs=false',
          '-o', '@OUTPUT@',
          join_paths(meson.current_source_dir(), 'cmd', 'yanet-pipeline-operator'),
      ],
      env: yanet_go_nocgo_env,
      build_by_default: true,
      build_always_stale: true,
      depends: go_codegen_targets,
      install: true,
      install_dir: get_option('bindir'),
  )
endif
