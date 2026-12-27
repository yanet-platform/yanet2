install_data(
    'etc/yanet2/generic-operator.d/forward-default.yaml',
    'etc/yanet2/generic-operator.d/decap-default.yaml',
    'etc/yanet2/generic-operator.d/pdump-default.yaml',
    install_dir: '/etc/yanet2/generic-operator.d',
)

install_data(
    'etc/yanet2/forward.d/vlan-phy-default.yaml',
    'etc/yanet2/forward.d/phy-vlan-default.yaml',
    install_dir: '/etc/yanet2/forward.d',
)

install_data(
    'etc/yanet2/decap.d/default.yaml',
    install_dir: '/etc/yanet2/decap.d',
)

install_data(
    'etc/yanet2/pdump.d/ring-in-default.yaml',
    'etc/yanet2/pdump.d/ring-out-default.yaml',
    'etc/yanet2/pdump.d/capture-in-default.yaml',
    'etc/yanet2/pdump.d/capture-out-default.yaml',
    install_dir: '/etc/yanet2/pdump.d',
)

if yanet_go_binaries
  custom_target(
      'yanet-generic-operator',
      output: 'yanet-generic-operator',
      command: [
          go,
          'build',
          '-buildvcs=false',
          '-o', '@OUTPUT@',
          join_paths(meson.current_source_dir(), 'cmd', 'yanet-generic-operator'),
      ],
      env: yanet_go_nocgo_env,
      build_by_default: true,
      build_always_stale: true,
      depends: go_codegen_targets,
      install: true,
      install_dir: get_option('bindir'),
  )
endif
