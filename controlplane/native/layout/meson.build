# The Go views of the C structures the native control plane keeps in shared
# memory, for the architecture built.
#
# shmgen generates them into the source tree, as the protobuf packages are,
# from the debug information of a translation unit of the headers that
# define them. The build directories of one checkout share the generated
# files, so only build/ in the top-level source tree writes them; other build
# directories and architectures write none.
#
# The same target generates the views of the dataplane test helper's
# protocol records from their header, into the client's protocol package.

native_layout_archs = {'x86_64': 'amd64', 'aarch64': 'arm64'}
native_layout_gen = []
native_layout_enabled = false

if native_layout_archs.has_key(host_machine.cpu_family()) and import('fs').is_samepath(
    meson.global_build_root(), meson.global_source_root() / 'build')
  native_layout_enabled = true
  native_layout_arch = native_layout_archs[host_machine.cpu_family()]

  native_layout_types = executable(
    'native-layout-types',
    files('c/types.c'),
    include_directories: include_directories('../../..'),
    c_args: ['-g', '-fno-eliminate-unused-debug-types'],
    build_by_default: false,
  )

  # The pointers the dataplane stores as absolute addresses, which the
  # views type as opaque words the control plane never follows.
  #
  # Nothing in the C declarations tells them from relative ones: the
  # workers' counters, the execution contexts' counter handles and current
  # device entry, the intrusive and packet list links, and the flexible
  # arrays only the dataplane fills, which get no accessor. The chain and
  # pipeline maps stay relative pointers: the control plane writes them
  # relative while building a generation, though the dataplane rewrites
  # them absolute in place before publishing. A key no field takes fails.
  native_layout_locals = [
    'dp_worker.iterations',
    'dp_worker.rx_count',
    'dp_worker.rx_size',
    'dp_worker.tx_count',
    'dp_worker.tx_size',
    'dp_worker.remote_rx_count',
    'dp_worker.remote_tx_count',
    'dp_worker.local_tx_drops',
    'dp_worker.remote_tx_drops',
    'dp_worker.rx_chained_drops',
    'dp_worker.disposed_count',
    'dp_worker.rx_mempool',
    'dp_worker.rx_bursts',
    'module_ectx.rx_counter',
    'module_ectx.tx_counter',
    'module_ectx.drop_counter',
    'module_ectx.pending_input_counter',
    'module_ectx.pending_output_counter',
    'device_entry_ectx.counter_packet_rx',
    'device_entry_ectx.counter_packet_entry',
    'device_entry_ectx.counter_packet_tx',
    'device_entry_ectx.counter_packet_drop',
    'device_entry_ectx.counter_packet_recirc_drop',
    'device_entry_ectx.counter_packet_pending_input',
    'device_entry_ectx.counter_packet_pending_output',
    'config_gen_ectx.current_entry',
    'rlist.prev',
    'rlist.next',
    'packet_list.first',
    'packet_list.last',
    'chain_ectx.modules',
    'pipeline_ectx.functions',
    'config_gen_ectx.devices',
  ]
  # The pointers to pointers the control plane stores relative while the
  # dataplane fills their elements with absolute addresses.
  native_layout_relatives = [
    'module_ectx.abs_runtime_counter_storages',
    'function_ectx.chains',
    'device_entry_ectx.pipelines',
  ]
  native_layout_roots = [
    'dp_config',
    'cp_config',
    'cp_config_gen',
    'agent',
    'cp_module',
    'dp_worker',
    'lpm',
    'vline',
    'value_table',
    'rule_table',
    'classify_attr_line',
    'classify_attr_net4',
    'classify_attr_net6',
    'classify_attr_device',
    'classify_attr_port',
    'classify_attr_ipfrag',
    'decap_module_config',
    'dscp_module_config',
    'acl_module_config',
    'acl_target',
    'forward_module_config',
    'fwstate_module_config',
    'fwstate_map_v4_object',
    'fwstate_map_v6_object',
    'fwstate_map_nat64_object',
    'fwmap',
    'fwmap_bucket',
    'fwmap_counter',
    'fwstate_stash_slot',
    'fw4_state_key',
    'fw6_state_key',
    'fw_state_value',
    'nat64state_lan_key',
    'nat64state_wan_key',
    'nat64state_value',
    'l3b_session_table_object',
    'l3b_sample',
    'l3b_binding',
    'l3b_echo_group',
    'set_mss_config',
    'l3b_virtual_service_object',
    'l3s_key',
    'l3s_value',
    'module_config',
    'net4',
    'net6',
    'net4_addr',
    'net6_addr',
    'fw_state_sync_frame',
    'forward_target',
    'mirror_module_config',
    'mirror_target',
    'nat64_module_config',
    'pdump_module_config',
    'pdump_record_hdr',
    'token_bucket',
    'ring_object',
    'ring_worker',
    'route_mpls_module_config',
    'route_mpls_target',
    'route_mpls_nexthop',
    'route_module_config',
    'route_fib_object',
    'unrdup_module_config',
    'cp_device_vlan',
    'cp_device_vxlan',
    'cp_device_trafgen',
    'trafgen_worker_state',
  ]
  # The enumerations of c/types.c that carry the values a native attach
  # expects, the block allocator's geometry, the module configurations'
  # values, those of the state maps and fwstate and the id of no counter.
  native_layout_constants = ['native_layout_u64', 'native_layout_u32', 'native_layout_allocator', 'native_layout_modules', 'native_layout_state', 'native_layout_counters']
  native_layout_dir = meson.current_source_dir()

  native_layout_helperproto_types = executable(
    'native-layout-helperproto-types',
    files('../nativetest/helperproto/c/types.c'),
    include_directories: include_directories('../../..'),
    dependencies: libdpdk_inc_dep,
    c_args: ['-g', '-fno-eliminate-unused-debug-types'],
    build_by_default: false,
  )
  # The protocol's records and values, and the dataplane structures the
  # client builds packets of and reads results from. Their pointers are the
  # helper's addresses, which the client translates itself.
  native_layout_helperproto_locals = [
    'rte_mbuf.buf_addr',
    'rte_mbuf.pool',
    'rte_mbuf.next',
    'rte_mbuf.shinfo',
    'packet.next',
    'packet.mbuf',
    'dataplane_ut_config.devices',
    'dataplane_ut_config.modules',
    'dataplane_ut_config.plugin_dir',
    'dataplane_ut_config.devices_to_load',
    'dataplane_ut_config.objects_to_load',
    'dataplane_ut_config.workers',
    'dataplane_ut_config.storage',
    'dataplane_ut_config.packet_allocator',
  ]
  native_layout_helperproto_roots = [
    'dataplane_helper_channel',
    'dataplane_helper_frame',
    'dataplane_ut_config',
    'dataplane_ut_worker_spec',
    'dataplane_ut_probe_call',
    'rte_mbuf',
    'packet',
  ]
  native_layout_helperproto_constants = ['dataplane_helper_fd', 'dataplane_helper_bits', 'dataplane_helper_request_op', 'dataplane_helper_values']
  native_layout_helperproto_dir = meson.current_source_dir() / '../nativetest/helperproto'
  native_layout_args = [
    '-binary', native_layout_types.full_path(),
    '-package', 'layout',
    '-import', 'github.com/yanet-platform/yanet2/controlplane/native/layout',
    '-out', native_layout_dir / 'layout_' + native_layout_arch + '.go',
    '-test', native_layout_dir / 'layout_' + native_layout_arch + '_test.go',
    '-local', ','.join(native_layout_locals),
    '-relative', ','.join(native_layout_relatives),
    '-constants', ','.join(native_layout_constants),
  ] + native_layout_roots
  native_layout_helperproto_args = [
    '-binary', native_layout_helperproto_types.full_path(),
    '-package', 'helperproto',
    '-import', 'github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto',
    '-out', native_layout_helperproto_dir / 'zz_layout_' + native_layout_arch + '.go',
    '-test', native_layout_helperproto_dir / 'zz_layout_' + native_layout_arch + '_test.go',
    '-local', ','.join(native_layout_helperproto_locals),
    '-constants', ','.join(native_layout_helperproto_constants),
  ] + native_layout_helperproto_roots

  # Always stale: shmgen's own sources and the generated files are outside
  # the build graph, and shmgen leaves a file that holds its output alone.
  #
  # The first count arguments after the stamp are the layout run's, the
  # rest the helper protocol run's: the function keeps the first count of
  # its arguments by moving each behind the others or dropping it.
  #
  # The helper protocol's version is then a hash of its generated views,
  # every size, offset and value among them, written when it changes beside
  # them for the client and into a header for the helper, so a mismatch
  # means a helper built from another layout.
  native_layout_gen = custom_target(
    'native-layout',
    input: [native_layout_types, native_layout_helperproto_types],
    output: ['native-layout.stamp', 'dataplane_helper_version.h'],
    command: [
      'sh', '-c', '; '.join([
        'go="$1" root="$2" stamp="$3" header="$4" views="$5" version="$6" count="$7"; shift 7',
        'shmgen() { "$go" -C "$root" run ./controlplane/native/cmd/shmgen "$@"; }',
        'first() { idx=0; for argument do shift; if [ "$idx" -lt "$count" ]; then set -- "$@" "$argument"; fi; idx=$((idx + 1)); done; shmgen "$@"; }',
        'first "$@" && shift "$count" && shmgen "$@" || exit 1',
        'hash=$(sha256sum "$views" | cut -c1-15)',
        '{ echo "// Code generated by native-layout from ${views##*/}. DO NOT EDIT."; echo; echo "package helperproto"; echo; echo "// ProtocolVersion is a hash of the protocol\'s generated views."; echo "const ProtocolVersion uint64 = 0x$hash"; } > "$version.tmp"',
        'if cmp -s "$version.tmp" "$version"; then rm "$version.tmp"; else mv "$version.tmp" "$version"; fi',
        '{ echo "// Code generated by native-layout from ${views##*/}. DO NOT EDIT."; echo; echo "#define DATAPLANE_HELPER_VERSION 0x${hash}ull"; } > "$header.tmp"',
        'if cmp -s "$header.tmp" "$header"; then rm "$header.tmp"; else mv "$header.tmp" "$header"; fi',
        'touch "$stamp"',
      ]),
      'native-layout',
      go.full_path(),
      meson.project_source_root(),
      '@OUTPUT0@',
      '@OUTPUT1@',
      native_layout_helperproto_dir / 'zz_layout_' + native_layout_arch + '.go',
      native_layout_helperproto_dir / 'zz_layout_version_' + native_layout_arch + '.go',
      native_layout_args.length().to_string(),
    ] + native_layout_args + native_layout_helperproto_args,
    # shmgen is pure Go.
    env: yanet_go_nocgo_env,
    build_always_stale: true,
    build_by_default: true,
  )
  go_proto_targets += native_layout_gen
endif
