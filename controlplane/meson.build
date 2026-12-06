subdir('ynpb')

install_data(
    'etc/yanet2/controlplane.d/default.yaml',
    install_dir: '/etc/yanet2/controlplane.d',
)

controlplane_ld_flags = '-X github.com/yanet-platform/yanet2/controlplane/internal/version.version=' + yanet_version

if yanet_go_binaries
  custom_target(
      'l3b-supervisor',
      output: 'l3b-supervisor',
      command: [
          go, 'build', '-buildvcs=false', '-o', '@OUTPUT@',
          join_paths(meson.project_source_root(), 'modules', 'l3b', 'cmd', 'l3b-supervisor'),
      ],
      env: yanet_go_env,
      depends: go_proto_targets + cgo_controlplane_deps,
      build_by_default: true,
      build_always_stale: true,
      install: false,
  )

  custom_target(
      'yanet-controlplane',
      output: 'yanet-controlplane',
      # The native Go allocator shares free lists with the C one, so it must
      # poison blocks as C does: an AddressSanitizer build builds it with -asan.
      command: [
          go,
          'build',
          '-tags=netgo',
      ] + (b_sanitize.contains('address') ? ['-asan'] : []) + [
          '-ldflags=' + controlplane_ld_flags,
          '-buildvcs=false',
          '-o', '@OUTPUT@',
          join_paths(meson.current_source_dir(), 'cmd', 'yncp-director'),
      ],
      env: yanet_go_env,
      build_by_default: true,
      build_always_stale: true,
      # Every proto generator and every native library the director links
      # must be ready first; the cgo stamps take those libraries as inputs.
      depends: go_proto_targets + cgo_controlplane_deps,
      install: true,
      install_dir: get_option('bindir'),
  )
endif
