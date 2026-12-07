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
libpcap_project = cmake.subproject('libpcap', options: pcap_opts)
libpcap_dep = libpcap_project.dependency('pcap_static')
# The control plane builds the compiler beside its director.
pdump_bpf_sources = files('compile.c')
