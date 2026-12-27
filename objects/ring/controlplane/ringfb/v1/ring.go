package ringfb

import (
	"fmt"
	"math"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

// MaxRingNameLen is the size of the C object-name buffer.
//
// The size includes the terminating NUL. So the longest accepted name is
// one byte shorter.
const MaxRingNameLen = 80

// MinRingCapacity is the smallest per-worker capacity of a ring, in bytes.
//
// It holds exactly one record header with an empty payload.
const MinRingCapacity = 8

// DefaultPublishBatch is the publish batch used when the request leaves it
// unset.
//
// The publish batch is the number of records a writer commits before it
// publishes them by itself.
const DefaultPublishBatch = 8

// MaxPublishBatch is the largest publish batch a ring accepts.
const MaxPublishBatch = 1024

func NewCreateRingRequest(request *CreateRingRequestT) *xgrpc.FlatBuffer[CreateRingRequest] {
	builder := flatbuffers.NewBuilder(128)
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[CreateRingRequest](builder)
}

func NewListRingsRequest() *xgrpc.FlatBuffer[ListRingsRequest] {
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&ListRingsRequestT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ListRingsRequest](builder)
}

func NewShowRingRequest(name string) *xgrpc.FlatBuffer[ShowRingRequest] {
	builder := flatbuffers.NewBuilder(64)
	builder.Finish((&ShowRingRequestT{Name: name}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ShowRingRequest](builder)
}

func NewDeleteRingRequest(name string) *xgrpc.FlatBuffer[DeleteRingRequest] {
	builder := flatbuffers.NewBuilder(64)
	builder.Finish((&DeleteRingRequestT{Name: name}).Pack(builder))
	return xgrpc.TakeFlatBuffer[DeleteRingRequest](builder)
}

func NewReadRecordsRequest(name string) *xgrpc.FlatBuffer[ReadRecordsRequest] {
	builder := flatbuffers.NewBuilder(64)
	builder.Finish((&ReadRecordsRequestT{Name: name}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ReadRecordsRequest](builder)
}

// ValidateRingName checks a ring name against the C object-name rules.
func ValidateRingName(field string, name []byte) error {
	return commonfb.ValidateTargetName(field, name, MaxRingNameLen)
}

// Validate checks the ring name, the per-worker capacity and the publish
// batch.
//
// An unset publish batch means the default. The ring builder sets the
// upper limit of the capacity, and that limit depends on the build. The
// service reports a capacity the builder rejects as InvalidArgument. A
// capacity that does not fit in 32 bits is rejected here. The ring object
// holds 32 bits, so a cut value would quietly create a much smaller ring.
func (m *CreateRingRequest) Validate() error {
	if err := ValidateRingName("name", m.Name()); err != nil {
		return err
	}

	capacity := m.Capacity()
	if capacity > math.MaxUint32 {
		return fmt.Errorf(
			"capacity %d exceeds the maximum representable value %d",
			capacity, uint32(math.MaxUint32),
		)
	}
	if capacity&(capacity-1) != 0 {
		return fmt.Errorf("capacity %d must be a power of two", capacity)
	}
	if capacity < MinRingCapacity {
		return fmt.Errorf(
			"capacity %d must be at least %d",
			capacity, MinRingCapacity,
		)
	}
	if batch := m.PublishBatch(); batch > MaxPublishBatch {
		return fmt.Errorf(
			"publish_batch %d must be at most %d records",
			batch, MaxPublishBatch,
		)
	}
	return nil
}

// PublishBatchOrDefault treats a zero batch as the writer's default.
func (m *CreateRingRequest) PublishBatchOrDefault() uint32 {
	if batch := m.PublishBatch(); batch != 0 {
		return batch
	}
	return DefaultPublishBatch
}

// Validate checks that the request names the ring to describe.
func (m *ShowRingRequest) Validate() error {
	return ValidateRingName("name", m.Name())
}

// Validate checks that the request names the ring to delete.
func (m *DeleteRingRequest) Validate() error {
	return ValidateRingName("name", m.Name())
}

// Validate checks that the request names the ring to read.
func (m *ReadRecordsRequest) Validate() error {
	return ValidateRingName("name", m.Name())
}
