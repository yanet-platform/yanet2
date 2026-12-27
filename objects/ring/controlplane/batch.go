package ring

import (
	flatbuffers "github.com/google/flatbuffers/go"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ringfb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringfb/v1"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// sendBatches reuses the builder's scratch space across a stream. Each
// send owns its finished bytes until gRPC releases them.
func sendBatches(
	batches <-chan []ringshm.CaptureRecord,
	send func(*xgrpc.FlatBuffer[ringfb.RecordBatch]) error,
) error {
	var offsets [ringshm.MaxBatchRecords]flatbuffers.UOffsetT
	var builder flatbuffers.Builder
	for batch := range batches {
		// Reserve space for the root and vector, then each record's
		// metadata, loss count, offsets and alignment.
		size := 32 + 80*len(batch)
		for idx := range batch {
			size += len(batch[idx].Data)
		}
		builder.Bytes = make([]byte, size)
		builder.Reset()
		for idx := range batch {
			offsets[idx] = encodeRecord(&builder, &batch[idx])
		}
		vector := builder.CreateVectorOfTables(offsets[:len(batch)])
		ringfb.RecordBatchStart(&builder)
		ringfb.RecordBatchAddRecords(&builder, vector)
		builder.Finish(ringfb.RecordBatchEnd(&builder))
		if err := send(xgrpc.TakeFlatBuffer[ringfb.RecordBatch](&builder)); err != nil {
			return err
		}
	}
	return nil
}

func encodeRecord(builder *flatbuffers.Builder, capture *ringshm.CaptureRecord) flatbuffers.UOffsetT {
	data := builder.CreateByteVector(capture.Data)
	ringfb.RecordStart(builder)
	ringfb.RecordAddLostBefore(builder, capture.Lost)
	meta := ringfb.CreateRecordMeta(
		builder, capture.Timestamp, uint32(len(capture.Data)), capture.PacketLen,
		capture.WorkerIdx, capture.PipelineIdx, uint32(capture.Queue), uint32(capture.DeviceId),
	)
	ringfb.RecordAddMeta(builder, meta)
	ringfb.RecordAddData(builder, data)
	return ringfb.RecordEnd(builder)
}
