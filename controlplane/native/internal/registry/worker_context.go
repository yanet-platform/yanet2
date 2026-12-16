//go:build linux && (amd64 || arm64)

package registry

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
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

// EntryPipelines returns the slots of a device entry's pipelines: the
// entry's own single slot when it has one pipeline, its pointer array
// otherwise.
//
// A parent of one child keeps that child in its context and allocates no
// pointer array, so a walk over the slots by index reads the same either
// way. The build fills them, and the link walk and the teardown read them,
// as C's device_entry_ectx_pipeline_slots.
func EntryPipelines(entry *layout.DeviceEntryEctx) []shm.Ptr[layout.PipelineEctx] {
	if entry.PipelineCount == 1 {
		return Slice(&entry.Pipeline, 1)
	}
	return Slice(entry.PipelinePtrs.Get(), entry.PipelineCount)
}

// FunctionChains returns the slots of a function's chains, as EntryPipelines
// returns the pipelines of a device entry.
func FunctionChains(function *layout.FunctionEctx) []shm.Ptr[layout.ChainEctx] {
	if function.ChainCount == 1 {
		return Slice(&function.Chain, 1)
	}
	return Slice(function.ChainPtrs.Get(), function.ChainCount)
}

// PipelineFunctions returns the slots of a pipeline's functions, as
// EntryPipelines returns the pipelines of a device entry.
func PipelineFunctions(pipeline *layout.PipelineEctx) []shm.Ptr[layout.FunctionEctx] {
	if pipeline.Length == 1 {
		return Slice(&pipeline.Function, 1)
	}
	return Slice(pipeline.FunctionPtrs.Get(), pipeline.Length)
}

// ChainModules returns the slots of a chain's modules, as EntryPipelines
// returns the pipelines of a device entry.
func ChainModules(chain *layout.ChainEctx) []shm.Ptr[layout.ModuleEctx] {
	if chain.Length == 1 {
		return Slice(&chain.Module, 1)
	}
	return Slice(chain.ModulePtrs.Get(), chain.Length)
}
