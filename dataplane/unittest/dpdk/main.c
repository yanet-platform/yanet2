#include "dataplane/dpdk.h"

#include <rte_pci.h>

#include <assert.h>
#include <stddef.h>
#include <string.h>

// A device of the PCI bus is looked up by its address in full, whichever
// form names it.
static void
test_pci_port_takes_its_full_address(void) {
	char canonical[PCI_PRI_STR_SIZE];

	assert(strcmp(dpdk_port_lookup_name(
			      "01:00.0", canonical, sizeof(canonical)
		      ),
		      "0000:01:00.0") == 0);
	assert(strcmp(dpdk_port_lookup_name(
			      "0000:01:00.0", canonical, sizeof(canonical)
		      ),
		      "0000:01:00.0") == 0);
	assert(strcmp(dpdk_port_lookup_name(
			      "0000:7f:0d.7", canonical, sizeof(canonical)
		      ),
		      "0000:7f:0d.7") == 0);
}

// A virtual port is looked up by the name the configuration gave it.
static void
test_virtual_port_keeps_its_name(void) {
	char canonical[PCI_PRI_STR_SIZE];

	assert(strcmp(dpdk_port_lookup_name(
			      "virtio_user_0", canonical, sizeof(canonical)
		      ),
		      "virtio_user_0") == 0);
	assert(strcmp(dpdk_port_lookup_name(
			      "net_ring_0", canonical, sizeof(canonical)
		      ),
		      "net_ring_0") == 0);
}

int
main(int argc, char **argv) {
	(void)argc;
	(void)argv;

	test_pci_port_takes_its_full_address();
	test_virtual_port_keeps_its_name();

	return 0;
}
