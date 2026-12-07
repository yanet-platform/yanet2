subdir('ynpb')

install_data(
    'etc/yanet2/controlplane.d/default.yaml',
    install_dir: '/etc/yanet2/controlplane.d',
)

# Keep the build-tree compiler beside the director, including in VM mirrors.
lib_pdump_bpf = shared_library(
    'yanet_pdump_bpf',
    pdump_bpf_sources,
    dependencies: [libdpdk_inc_dep, libpcap_dep],
    link_with: lib_rte_bpf,
    gnu_symbol_visibility: 'hidden',
    link_args: ['-Wl,--exclude-libs,ALL'],
    # Clang's instrumented calls resolve against the executable's runtime.
    override_options: cc.get_id() == 'clang' and yanet_sanitizers.length() > 0 ? ['b_lundef=false'] : [],
    soversion: '1',
    install: yanet_go_binaries,
)

controlplane_ld_flags = '-r $ORIGIN -X github.com/yanet-platform/yanet2/controlplane/internal/version.version=' + yanet_version

if yanet_go_binaries
  # The instrumented compiler resolves sanitizer symbols in the director.
  sanitized_director = b_sanitize.contains('address') or b_sanitize.contains('undefined')
  director_go_env = sanitized_director ? yanet_go_env + {'CGO_ENABLED': '1'} : yanet_go_nocgo_env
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
      # The l3b module brings a cgo package into the director, so it keeps cgo.
      env: yanet_go_env,
      build_by_default: true,
      build_always_stale: true,
      depends: go_proto_targets + [lib_pdump_bpf] + cgo_controlplane_deps,
      install: true,
      install_dir: get_option('bindir'),
  )
endif
