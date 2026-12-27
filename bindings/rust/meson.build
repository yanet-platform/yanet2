# The Rust module SDK fixtures: the plugins the Go tests of the SDK load and
# the Go views their native builders write.
#
# Off by default: only the SDK's Go tests need them, and they put cargo runs
# into every meson build that enables them. Enabled, the targets run cargo each
# time they are built and cargo decides whether there is work. The alias
# sdk-rust-fixtures builds the plugins and their matching Go views.
sdk_rust_fixtures = get_option('sdk_rust_fixtures')

if sdk_rust_fixtures.enabled()
  cargo = find_program('cargo', required: true)

  # An explicit target keeps the build scripts and the procedural macros
  # uninstrumented in a sanitized build, and fixes the path of the artefact.
  rust_triples = {
    'x86_64': 'x86_64-unknown-linux-gnu',
    'aarch64': 'aarch64-unknown-linux-gnu',
  }
  if host_machine.system() != 'linux' or not rust_triples.has_key(host_machine.cpu_family())
    error('no Rust target for @0@/@1@'.format(host_machine.system(), host_machine.cpu_family()))
  endif
  rust_triple = rust_triples[host_machine.cpu_family()]
  rust_goarch = {'x86_64': 'amd64', 'aarch64': 'arm64'}[host_machine.cpu_family()]

  rust_manifest = meson.current_source_dir() / 'Cargo.toml'
  rust_target_dir = meson.current_build_dir() / 'cargo-target'

  # The C flags of the dataplane come from the compilation database of the
  # meson build root.
  rust_env = {
    'CARGO_TARGET_DIR': rust_target_dir,
    'YANET_BUILD_DIR': meson.global_build_root(),
  }

  # An ASan C build instruments the Rust code too, so the plugins' reads of
  # shared memory are checked against the freed blocks and the tails past
  # requests the instrumented C allocator poisons.
  #
  # That needs a nightly toolchain, which the environment names with
  # RUSTUP_TOOLCHAIN.
  if yanet_sanitizers.contains('address')
    rust_env += {'RUSTFLAGS': '-Zsanitizer=address -Cforce-frame-pointers=yes'}
  endif

  subdir('plugins')

  # The Go views of the fixture modules' configurations, which shmgen
  # writes from the DWARF of the fixture's layout target.
  #
  # The layout target builds with the profile and target of the plugins, so
  # its DWARF holds the layouts they were compiled with; only its own crate
  # gets full debug info, and its dependencies are the plugins'. The Rust
  # types that mirror C structures take the C views, which the views pin to
  # their DWARF sizes, so views written against C layouts of other sizes
  # fail to compile. An LPM is named by each of its instances: by its path
  # alone the pages it holds would make its view generic.
  rust_sdk_fixture_layout_dir = meson.project_source_root() / 'controlplane/native/sdk/sdkfixture'
  rust_sdk_fixture_layout_binary = rust_target_dir / rust_triple / 'plugin/yanet-sdk-fixture-layout'
  rust_sdk_fixture_layout_externs = [
    'yanet_sys::common::lpm::Lpm<4>=Lpm',
    'yanet_sys::common::lpm::Lpm<16>=Lpm',
    'yanet_sys::classify::Net4Attr=ClassifyAttrNet4',
    'yanet_sys::classify::Net6Attr=ClassifyAttrNet6',
    'yanet_sys::classify::PortAttr=ClassifyAttrPort',
    'yanet_sys::classify::LineAttr=ClassifyAttrLine',
    'yanet_sys::classify::Joint=ValueTable',
    'yanet_sys::classify::RuleTable=RuleTable',
    'yanet_sys::classify::RuleMap=Vline',
    'yanet_shm::opaque::Opaque<yanet_sys::bindings::cp_module>=CpModule',
    'yanet_shm::opaque::Opaque<yanet_sys::bindings::cp_object>=CpObject',
    'yanet_shm::opaque::Opaque<yanet_sys::bindings::memory_context>=MemoryContext',
  ]
  rust_sdk_fixture_layout_roots = [
    '-tag', 'sdk_rust_fixtures',
    '-module', 'fixture_type=FixtureModule,FixtureHandle',
    '-module', 'tally_type=TallyModule,TallyHandle',
    '-module', 'fib_type=FibModule,FibHandle',
    '-module', 'assign_type=AssignModule,AssignHandle',
    '-module', 'hosts_type=HostsModule,HostsHandle',
    '-module', 'stash_type=StashModule,StashHandle',
    '-module', 'sweep_type=SweepModule,SweepHandle',
    '-module', 'replica_type=ReplicaModule,ReplicaHandle',
    '-module', 'peek_type=PeekModule,PeekHandle',
    '-object', 'state_type=StateObject,StateHandle',
    '-object', 'shelf_type=ShelfObject,ShelfHandle',
    '-release', 'tally_type',
    '-release', 'sweep_type',
    '-release', 'replica_type',
    '-release', 'peek_type',
    '-release', 'shelf_type',
    '-release', 'state_type',
  ]
  rust_sdk_fixture_layout = custom_target(
    'sdk-fixture-layout',
    output: 'sdk-fixture-layout.stamp',
    depends: rust_sdk_fixture_plugins,
    command: [
      'sh', '-ec',
      'cargo="$1" manifest="$2" triple="$3" go="$4" root="$5" stamp="$6"; shift 6; ' +
      'YANET_SDK_PLUGIN_HASHES=$(cd "$YANET_SDK_PLUGIN_DIR" && sha256sum -- ' + ' '.join(rust_sdk_fixture_plugin_names) + '); export YANET_SDK_PLUGIN_HASHES; ' +
      '"$cargo" rustc --profile plugin --locked --manifest-path "$manifest" -p yanet-sdk-fixture-layout --bin yanet-sdk-fixture-layout --target "$triple" -- -C debuginfo=2 -C strip=none; ' +
      '"$go" -C "$root" run ./controlplane/native/cmd/shmgen "$@"; touch "$stamp"',
      'sdk-fixture-layout', cargo, rust_manifest, rust_triple, go.full_path(), meson.project_source_root(), '@OUTPUT@',
      '-language', 'rust',
      '-binary', rust_sdk_fixture_layout_binary,
      '-package', 'sdkfixture',
      '-constants', 'yanet_sdk_fixture_layout::CONSTANTS',
      '-import', 'github.com/yanet-platform/yanet2/controlplane/native/sdk/sdkfixture',
      '-out', rust_sdk_fixture_layout_dir / 'zz_layout_' + rust_goarch + '.go',
      '-test', rust_sdk_fixture_layout_dir / 'zz_layout_' + rust_goarch + '_test.go',
      '-extern', 'github.com/yanet-platform/yanet2/controlplane/native/layout:' + ','.join(rust_sdk_fixture_layout_externs),
    ] + rust_sdk_fixture_layout_roots,
    env: rust_env + yanet_go_nocgo_env + {'YANET_SDK_PLUGIN_DIR': meson.current_build_dir() / 'plugins'},
    build_always_stale: true,
    build_by_default: false,
  )
  go_codegen_targets += rust_sdk_fixture_layout

  alias_target('sdk-rust-fixtures', rust_sdk_fixture_layout)
endif
