// The records of the dataplane helper's protocol and the dataplane
// structures its client reads and writes in place, which the views of the
// helper protocol package are generated from.
//
// The file is compiled with the project's arguments, and its debug
// information keeps every record and enumeration the headers define:
// shmgen reads the views and the protocol's values out of it.

#include <rte_mbuf.h>

#include "lib/dataplane/packet/packet.h"
#include "lib/dataplane/worker/counters.h"
#include "lib/dataplane_ut/dataplane_ut.h"
#include "tests/native/dataplane_helper/protocol.h"
#include "yanet_build_config.h"

// The RX geometry, benchmark reset flags and prepare probe capacity.
enum dataplane_helper_values {
	dataplane_helper_mbuf_headroom = RTE_PKTMBUF_HEADROOM,
	dataplane_helper_mbuf_size = MBUF_MAX_SIZE,
	dataplane_helper_mbuf_align = _Alignof(struct rte_mbuf),
	dataplane_helper_rx_header = RTE_ALIGN_CEIL(
		sizeof(struct rte_mempool_objhdr), RTE_MEMPOOL_ALIGN
	),
	dataplane_helper_rx_burst = WORKER_RX_BURST_SIZE,
	dataplane_helper_rx_cache = RTE_MEMPOOL_CACHE_MAX_SIZE,
	dataplane_helper_batch_memory = DATAPLANE_HELPER_BATCH_MEMORY,
	dataplane_helper_reset_payload = DATAPLANE_UT_RESET_PAYLOAD,
	dataplane_helper_reset_geometry = DATAPLANE_UT_RESET_GEOMETRY,
	dataplane_helper_probe_log_size = DATAPLANE_UT_PROBE_LOG_SIZE,
	// Include the single RX burst limit in the protocol version so an
	// older helper cannot silently run the entire batch in one call.
	dataplane_helper_max_burst_size = WORKER_RX_BURST_SIZE,
};

int
main(void) {
	return 0;
}
