// DPDK's filter converter and verifier, as the filter compiler links them.
//
// The sources are DPDK's own, found on its include path.
#include "bpf.c"
#include "bpf_convert.c"
#include "bpf_load.c"
#include "bpf_validate.c"
#if defined(RTE_ARCH_X86_64)
#include "bpf_jit_x86.c"
#elif defined(RTE_ARCH_ARM64)
#include "bpf_jit_arm64.c"
#endif
