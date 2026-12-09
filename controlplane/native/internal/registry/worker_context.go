//go:build linux && (amd64 || arm64)

package registry

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// TransmitBucketCapacity returns the number of packet lists the transmit
// bucket array of a worker's generation context takes for that many
// physical ports.
//
// One list per port, and never less than a cache line: the block
// allocator packs blocks smaller than a line of neighbouring workers into
// one line, and a worker writes its buckets for every packet an output
// entry finishes, so the array takes a whole line that keeps it clear of
// the buckets of another worker. An array of as many ports as a line
// holds lists is a line or more by itself. No port takes no block. The
// build allocates by it and the teardown frees by it, as C sizes both by
// config_gen_ectx_tx_buckets_size.
func TransmitBucketCapacity(ports uint64) uint64 {
	if ports == 0 {
		return 0
	}
	line := layout.CacheLineSize / uint64(unsafe.Sizeof(layout.PacketList{}))
	return max(ports, line)
}
