if yanet_go_binaries and native_layout_enabled and host_machine.cpu_family() == 'x86_64'
  l3b_guest_env = yanet_go_nocgo_env + {'GOOS': 'linux', 'GOARCH': 'amd64'}
  custom_target(
    'l3b-functional-guest',
    output: 'l3b-functional-guest',
    command: [
      go, 'test', '-c', '-buildvcs=false', '-o', '@OUTPUT@',
      meson.current_source_dir() / 'main/testdata/l3bv2',
    ],
    env: l3b_guest_env,
    build_by_default: true,
    build_always_stale: true,
    depends: go_codegen_targets,
  )
endif
