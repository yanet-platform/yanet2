# DPDK builds its converter only when it finds the system's libpcap, and
# swaps in a stub that refuses every filter otherwise.
if not libdpdk.get_variable('dpdk_conf').has('RTE_HAS_LIBPCAP')
  error('pdump\'s filter compiler needs DPDK\'s converter: install the libpcap headers (libpcap-dev) and set up the build again')
endif

# Static libpcap from subprojects/libpcap submodule (built via Meson's CMake module).
cmake = import('cmake')
pcap_opts = cmake.subproject_options()
pcap_opts.add_cmake_defines({
  'BUILD_SHARED_LIBS': 'OFF',
  'CMAKE_POSITION_INDEPENDENT_CODE': 'ON',
  'DISABLE_BLUETOOTH': 'ON',
  'DISABLE_NETMAP': 'ON',
  'DISABLE_DPDK': 'ON',
  'DISABLE_DBUS': 'ON',
  'DISABLE_RDMA': 'ON',
  'DISABLE_DAG': 'ON',
  'DISABLE_SEPTEL': 'ON',
  'DISABLE_SNF': 'ON',
  'DISABLE_TC': 'ON',
  'BUILD_WITH_LIBNL': 'OFF',
  'DISABLE_LINUX_USBMON': 'ON',
  'CMAKE_MESSAGE_LOG_LEVEL': 'WARNING',
  'CMAKE_SUPPRESS_DEVELOPER_WARNINGS': 'ON',
})
# Don't propagate -Werror/-Wall/-Wextra into the third-party subproject.
pcap_opts.set_override_option('werror', 'false')
pcap_opts.set_override_option('warning_level', '0')
# The filter compiler is built without sanitizers, so the control plane that
# loads it needs no sanitizer runtime.
pcap_opts.set_override_option('b_sanitize', 'none')
libpcap_project = cmake.subproject('libpcap', options: pcap_opts)
libpcap_dep = libpcap_project.dependency('pcap_static')

if yanet_go_binaries
  # DPDK's converter and verifier for the filter compiler, built here without
  # sanitizers.
  #
  # Meson cannot override options on a target the DPDK subproject declares, so
  # its sources are built again, only for the compiler, with DPDK's own flags.
  pdump_rte_bpf = static_library(
    'pdump_rte_bpf',
    'rte_bpf.c',
    c_args: libdpdk.get_variable('default_cflags') + ['-DRTE_LOG_DEFAULT_LOGTYPE=lib.bpf'],
    dependencies: [libdpdk_inc_dep, libpcap_dep],
    override_options: ['b_sanitize=none', 'warning_level=0', 'werror=false'],
    pic: true,
  )

  # The control plane builds the compiler beside its director.
  pdump_bpf_sources = files('compile.c')
endif

# The compiler on a set of filters, linked with DPDK's own converter and
# verifier, so a sanitized build runs all of them instrumented.
#
# DPDK names its libraries in a list alone: its per-library dependencies
# carry their headers but not the library.
foreach library : libdpdk.get_variable('dpdk_static_libraries')
  if library.name() == 'rte_bpf'
    dpdk_rte_bpf = library
  endif
endforeach
test(
  'pdump_bpf_compile',
  executable(
    'pdump_bpf_compile_test',
    'compile.c',
    'tests/compile_test.c',
    dependencies: [libdpdk_inc_dep, libpcap_dep],
    link_with: dpdk_rte_bpf,
    include_directories: yanet_rootdir,
  ),
  suite: 'pdump',
)
