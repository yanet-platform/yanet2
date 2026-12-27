package snaptest

import (
	flatbuffers "github.com/google/flatbuffers/go"

	ringfb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringfb/v1"
)

// Ring keeps the full read response available for binary snapshot tests.
func Ring(name string, capacity uint64, batch uint32) *ringfb.ShowRingResponse {
	builder := flatbuffers.NewBuilder(128)
	response := ringfb.ShowRingResponseT{
		Ring: &ringfb.RingInfoT{Name: name, Capacity: capacity, PublishBatch: batch},
	}
	builder.Finish(response.Pack(builder))
	return ringfb.GetRootAsShowRingResponse(builder.FinishedBytes(), 0)
}
