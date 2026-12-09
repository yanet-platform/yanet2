/*
 * The filter compiler accepts the usual capture filters and refuses broken
 * ones.
 *
 * The control plane loads the compiler built without sanitizers, so this
 * test runs its code, and DPDK's converter and verifier behind it, in the
 * sanitized build: a memory error anywhere on the path fails it. The
 * programs are only compiled, never run.
 */

#include <errno.h>
#include <stdio.h>

#include "modules/pdump/bpf/compile.h"

// The snapshot length the control plane's tests capture with.
#define COMPILE_TEST_SNAPLEN 64

// Filters of every usual shape, which compile into a program.
static const char *const accepted[] = {
	"ip",
	"ip6",
	"arp",
	"not arp",
	"tcp",
	"udp",
	"icmp",
	"icmp6",
	"proto 47",
	"host 192.0.2.1",
	"src host 192.0.2.1",
	"dst host 198.51.100.1",
	"ip6 host 2001:db8::1",
	"ether host 02:00:00:00:00:01",
	"net 10.0.0.0/8",
	"ip6 and src net 2001:db8::/32",
	"port 53",
	"tcp dst port 443",
	"portrange 1000-2000",
	"tcp and not udp",
	"udp or icmp",
	"udp and dst host 192.0.3.1",
	"vlan",
	"vlan 100 and tcp",
	"ip[8] < 64",
	"tcp[13] & 2 != 0",
	"ether[0] & 1 = 0",
};

// Filters libpcap does not compile.
static const char *const refused[] = {
	"tcp port",
	"ip6 and",
	"tcpp",
	"host 300.0.0.1",
	"ip[",
};

// Compiles the filter and reports whether its outcome is the expected one.
static int
compile_filter(const char *filter, int expected) {
	struct pdump_bpf_result result;
	int rc = pdump_bpf_compile(filter, COMPILE_TEST_SNAPLEN, &result);
	int ok = rc == expected && (rc != 0 || result.ins_count != 0);
	if (!ok) {
		fprintf(stderr,
			"filter '%s': got %d, want %d: %s\n",
			filter,
			rc,
			expected,
			result.reason != NULL ? result.reason : "");
	}
	pdump_bpf_result_free(&result);
	return ok ? 0 : 1;
}

static int
run_accepted_filters_test(void) {
	int failed = 0;
	for (size_t idx = 0; idx < sizeof(accepted) / sizeof(*accepted);
	     idx++) {
		failed |= compile_filter(accepted[idx], 0);
	}
	return failed;
}

static int
run_refused_filters_test(void) {
	int failed = 0;
	for (size_t idx = 0; idx < sizeof(refused) / sizeof(*refused); idx++) {
		failed |= compile_filter(refused[idx], -EINVAL);
	}
	return failed;
}

int
main(void) {
	int failed = run_accepted_filters_test();
	failed |= run_refused_filters_test();
	return failed;
}
