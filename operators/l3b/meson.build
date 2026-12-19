if yanet_go_binaries
  foreach binary : ['yanet-l3b-operator', 'yanet-l3b-adapter']
    custom_target(
      binary,
      output: binary,
      command: [
          go, 'build', '-buildvcs=false', '-o', '@OUTPUT@',
          join_paths(meson.current_source_dir(), 'cmd', binary),
      ],
      env: yanet_go_nocgo_env,
      build_by_default: true,
      build_always_stale: true,
      depends: go_proto_targets,
      install: true,
      install_dir: get_option('bindir'),
    )
  endforeach
endif
