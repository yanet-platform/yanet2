package fwstatemap

import (
	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	fwstatemapfb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapfb/v1"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
)

// The cursor owns the addresses and counters, so encoding can run after
// the service releases the map lock.
func encodeEntries(batch entriesBatch) *xgrpc.FlatBuffer[fwstatemapfb.ListEntriesResponse] {
	// Reserve 128 bytes for the root and shared vtables. Per IPv6 row,
	// two address tables and vectors take 2×28 bytes, the key takes 24,
	// the entry with its inline value up to 60 and the vector offset 4.
	// Round 144 up to 160 for alignment and differing vtables.
	builder := flatbuffers.NewBuilder(128 + 160*len(batch.Entries))
	offsets := make([]flatbuffers.UOffsetT, len(batch.Entries))
	for idx := range batch.Entries {
		offsets[idx] = encodeEntry(builder, &batch.Entries[idx])
	}
	entries := builder.CreateVectorOfTables(offsets)
	fwstatemapfb.ListEntriesResponseStart(builder)
	fwstatemapfb.ListEntriesResponseAddEntries(builder, entries)
	fwstatemapfb.ListEntriesResponseAddHasMore(builder, batch.HasMore)
	fwstatemapfb.ListEntriesResponseAddIndex(builder, batch.NewIndex)
	fwstatemapfb.ListEntriesResponseAddGeneration(builder, batch.Generation)
	builder.Finish(fwstatemapfb.ListEntriesResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[fwstatemapfb.ListEntriesResponse](builder)
}

func encodeEntry(builder *flatbuffers.Builder, entry *fwstatemapshm.CursorEntry) flatbuffers.UOffsetT {
	source := (&commonfb.IPAddressT{Addr: entry.Key.SrcAddr}).Pack(builder)
	destination := (&commonfb.IPAddressT{Addr: entry.Key.DstAddr}).Pack(builder)
	fwstatemapfb.FwStateKeyStart(builder)
	fwstatemapfb.FwStateKeyAddProto(builder, entry.Key.Proto)
	fwstatemapfb.FwStateKeyAddSrcPort(builder, entry.Key.SrcPort)
	fwstatemapfb.FwStateKeyAddDstPort(builder, entry.Key.DstPort)
	fwstatemapfb.FwStateKeyAddSrcAddr(builder, source)
	fwstatemapfb.FwStateKeyAddDstAddr(builder, destination)
	key := fwstatemapfb.FwStateKeyEnd(builder)

	fwstatemapfb.FwStateEntryStart(builder)
	fwstatemapfb.FwStateEntryAddKey(builder, key)
	value := fwstatemapfb.CreateFwStateValue(
		builder, entry.Value.External, entry.Value.Flags,
		entry.Value.CreatedAt, entry.Value.UpdatedAt,
		entry.Value.PacketsBackward, entry.Value.PacketsForward,
	)
	fwstatemapfb.FwStateEntryAddValue(builder, value)
	fwstatemapfb.FwStateEntryAddIdx(builder, entry.Idx)
	fwstatemapfb.FwStateEntryAddExpired(builder, entry.Expired)
	return fwstatemapfb.FwStateEntryEnd(builder)
}
