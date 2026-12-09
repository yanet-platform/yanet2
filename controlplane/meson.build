subdir('ynpb')

install_data(
    'etc/yanet2/controlplane.d/default.yaml',
    install_dir: '/etc/yanet2/controlplane.d',
)

# Keep the build-tree compiler beside the director, including in VM mirrors.
#
# It is built without sanitizers, so the director loads it without a sanitizer
# runtime of its own.
lib_pdump_bpf = shared_library(
    'yanet_pdump_bpf',
    pdump_bpf_sources,
    dependencies: [libdpdk_inc_dep, libpcap_dep],
    link_with: pdump_rte_bpf,
    gnu_symbol_visibility: 'hidden',
    link_args: ['-Wl,--exclude-libs,ALL'],
    override_options: ['b_sanitize=none'],
    soversion: '1',
    install: yanet_go_binaries,
)

controlplane_ld_flags = '-r $ORIGIN -X github.com/yanet-platform/yanet2/controlplane/internal/version.version=' + yanet_version

if yanet_go_binaries
  custom_target(
      'yanet-controlplane',
      output: 'yanet-controlplane',
      command: [
          go,
          'build',
          '-tags=netgo',
          '-ldflags=' + controlplane_ld_flags,
          '-buildvcs=false',
          '-o', '@OUTPUT@',
          join_paths(meson.current_source_dir(), 'cmd', 'yncp-director'),
      ],
      env: yanet_go_nocgo_env,
      build_by_default: true,
      build_always_stale: true,
      depends: go_proto_targets + [lib_pdump_bpf],
      install: true,
      install_dir: get_option('bindir'),
  )
endif
