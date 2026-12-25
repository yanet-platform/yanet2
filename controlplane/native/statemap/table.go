//go:build linux && (amd64 || arm64)

package statemap

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// InsertLayer prepends a layer before the table is published. A live
// table needs a new worker context to mount the layer before activation.
// A failed build leaves the table unchanged.
func InsertLayer(table *layout.Fwtable, context *layout.MemoryContext, config Config) error {
	layer, err := NewLayer(context, config)
	if err != nil {
		return err
	}
	layer.Next.Set(table.Head.Get())
	table.Head.Store(layer)
	return nil
}

// FreeStale frees every layer of the table's stale chain and empties it.
//
// It is safe only once every worker has run a generation published after
// the layers were unlinked, or when no worker reads the table.
func FreeStale(table *layout.Fwtable, context *layout.MemoryContext) {
	for layer := table.Stale.Get(); layer != nil; {
		next := layer.Next.Get()
		FreeLayer(context, layer)
		layer = next
	}
	table.Stale.Set(nil)
}

// tailLayer returns the oldest layer behind the head and the layer before
// it, or nil when the chain has none.
func tailLayer(table *layout.Fwtable) (tail, prev *layout.Fwmap) {
	head := table.Head.Get()
	if head == nil || head.Next.IsNil() {
		return nil, nil
	}
	prev, tail = head, head.Next.Get()
	for !tail.Next.IsNil() {
		prev, tail = tail, tail.Next.Get()
	}
	return tail, prev
}

// StaleCount returns how many layers await release.
func StaleCount(table *layout.Fwtable) uint32 {
	var count uint32
	for layer := table.Stale.Get(); layer != nil; layer = layer.Next.Get() {
		count++
	}
	return count
}

// HasReclaimable reports whether a reclamation round would do anything at
// that time. Either a layer awaits release or the tail has expired.
func HasReclaimable(table *layout.Fwtable, now uint64) bool {
	if !table.Stale.IsNil() {
		return true
	}
	tail, _ := tailLayer(table)
	return tail != nil && MaxDeadline(tail) <= now
}

// UnlinkStale moves the oldest layer behind the head to the stale chain
// when it has expired.
//
// The head stays in place. Existing worker contexts retain the tail
// in their mounted arrays until the next publication retires them.
func UnlinkStale(table *layout.Fwtable, now uint64) {
	tail, prev := tailLayer(table)
	if tail == nil || MaxDeadline(tail) > now {
		return
	}
	prev.Next.Store(nil)
	tail.Next.Store(table.Stale.Get())
	table.Stale.Set(tail)
}

// LayerCount returns how many layers the chain holds from the layer on.
func LayerCount(layer *layout.Fwmap) uint32 {
	var count uint32
	for ; layer != nil; layer = layer.Next.Get() {
		count++
	}
	return count
}

// MaxDeadline returns the latest deadline any worker wrote to the layer,
// as fwmap_max_deadline does.
func MaxDeadline(layer *layout.Fwmap) uint64 {
	counters := layer.Counters(int(layer.WorkerCount))
	deadline := counters[0].MaxDeadline
	for idx := 1; idx < len(counters); idx++ {
		deadline = max(deadline, counters[idx].MaxDeadline)
	}
	return deadline
}

// Stats is what fwmap_get_stats reports of a layer.
type Stats struct {
	IndexSize        uint32
	ExtraBucketCount uint32
	MaxChainLength   uint32
	LayerCount       uint32
	TotalElements    uint64
	MaxDeadline      uint64
	MemoryUsed       uint64
}

// LayerStats reports a layer's sizes, what its workers counted in it, the
// layers from it on and the memory it holds, including backing extents.
//
// The worker counters are read as the workers left them, without
// synchronisation.
func LayerStats(layer *layout.Fwmap) Stats {
	stats := Stats{
		IndexSize:        layer.IndexSize,
		ExtraBucketCount: layer.ExtraSize,
		LayerCount:       LayerCount(layer),
		MaxDeadline:      MaxDeadline(layer),
	}
	var maxChain uint64
	for _, counter := range layer.Counters(int(layer.WorkerCount)) {
		maxChain = max(maxChain, counter.MaxChain)
		stats.TotalElements += counter.TotalElements
	}
	stats.MaxChainLength = uint32(maxChain)

	stats.MemoryUsed = uint64(headerSize + counterSize*uintptr(layer.WorkerCount))
	for _, store := range []*layout.ShmVmapDesc{&layer.Buckets, &layer.KeyStore, &layer.ValueStore} {
		extents := byteSlice(store).ExtentTable()
		for idx := range extents {
			stats.MemoryUsed += uint64(unsafe.Sizeof(extents[idx])) + uint64(extents[idx].Bytes)
		}
	}
	return stats
}
