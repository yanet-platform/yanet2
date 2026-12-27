package fwstatemapfb

import (
	"errors"
	"fmt"
	"math"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

// MaxMapNameLen is the C object-name buffer size, including the terminating
// NUL. The longest accepted name is one byte shorter than this bound.
const MaxMapNameLen = 80

// MaxWorkerCount is the largest worker count representable by the C map
// configuration.
const MaxWorkerCount uint32 = math.MaxUint16

// MaxIndexSize is the largest index size accepted by the C map allocator.
const MaxIndexSize uint32 = 1 << 30

// Per-worker stash buffer bounds a map accepts, in bytes. They mirror the C
// FWSTATE_STASH_MIN_SIZE (one sync record) and FWSTATE_STASH_MAX_SIZE.
const (
	MinStashSize = 57
	MaxStashSize = 1 << 20
)

func NewCreateMapRequest(request *CreateMapRequestT) *xgrpc.FlatBuffer[CreateMapRequest] {
	builder := flatbuffers.NewBuilder(128)
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[CreateMapRequest](builder)
}

func NewDeleteMapRequest(name string) *xgrpc.FlatBuffer[DeleteMapRequest] {
	builder := flatbuffers.NewBuilder(64)
	builder.Finish((&DeleteMapRequestT{Name: name}).Pack(builder))
	return xgrpc.TakeFlatBuffer[DeleteMapRequest](builder)
}

func NewListMapsRequest() *xgrpc.FlatBuffer[ListMapsRequest] {
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&ListMapsRequestT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ListMapsRequest](builder)
}

func NewGetMapStatsRequest(name string) *xgrpc.FlatBuffer[GetMapStatsRequest] {
	builder := flatbuffers.NewBuilder(64)
	builder.Finish((&GetMapStatsRequestT{Name: name}).Pack(builder))
	return xgrpc.TakeFlatBuffer[GetMapStatsRequest](builder)
}

func NewInsertLayerRequest(request *InsertLayerRequestT) *xgrpc.FlatBuffer[InsertLayerRequest] {
	builder := flatbuffers.NewBuilder(128)
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[InsertLayerRequest](builder)
}

func NewListEntriesRequest(request *ListEntriesRequestT) *xgrpc.FlatBuffer[ListEntriesRequest] {
	builder := flatbuffers.NewBuilder(128)
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[ListEntriesRequest](builder)
}

// ValidateMapNameField checks a map name at its request or module field.
func ValidateMapNameField(field string, name []byte) error {
	return commonfb.ValidateTargetName(field, name, MaxMapNameLen)
}

// Validate ensures that a listing pairs each map with its kind.
func (m *ListMapsResponse) Validate() error {
	if m.MapsLength() != m.KindsLength() {
		return errors.New("fwstate map names and kinds have different lengths")
	}
	return nil
}

func validateWorkerCount(workerCount uint32) error {
	if workerCount > MaxWorkerCount {
		return fmt.Errorf(
			"worker_count %d exceeds maximum %d",
			workerCount, MaxWorkerCount,
		)
	}
	return nil
}

func validateIndexSize(indexSize uint32) error {
	if indexSize > MaxIndexSize {
		return fmt.Errorf(
			"index_size %d must be in range 0..%d",
			indexSize, MaxIndexSize,
		)
	}
	return nil
}

func (m *CreateMapRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	if err := ValidateMapNameField("name", m.Name()); err != nil {
		return err
	}
	// Only the kinds the builder builds are accepted: a kind added to
	// the enum stays refused until it is listed here.
	switch m.Kind() {
	case KindV4, KindV6, KindNAT64:
	default:
		return fmt.Errorf("kind unknown value %d", m.Kind())
	}
	if size := m.StashSize(); size != 0 && size < MinStashSize {
		return fmt.Errorf(
			"stash_size %d is below the minimum %d",
			size, MinStashSize,
		)
	}
	if size := m.StashSize(); size > MaxStashSize {
		return fmt.Errorf(
			"stash_size %d exceeds maximum allowed value %d",
			size, MaxStashSize,
		)
	}
	if err := validateWorkerCount(m.WorkerCount()); err != nil {
		return err
	}
	return validateIndexSize(m.IndexSize())
}

func (m *DeleteMapRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return ValidateMapNameField("name", m.Name())
}

func (m *GetMapStatsRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	return ValidateMapNameField("name", m.Name())
}

func (m *InsertLayerRequest) Validate() error {
	if m == nil {
		return errors.New("name is required")
	}
	if err := ValidateMapNameField("name", m.Name()); err != nil {
		return err
	}
	if err := validateWorkerCount(m.WorkerCount()); err != nil {
		return err
	}
	return validateIndexSize(m.IndexSize())
}

func (m *ListEntriesRequest) Validate() error {
	if m == nil {
		return errors.New("map_name is required")
	}
	if err := ValidateMapNameField("map_name", m.MapName()); err != nil {
		return err
	}

	direction := m.Direction()
	if direction != DirectionFORWARD && direction != DirectionBACKWARD {
		return fmt.Errorf("direction unknown value %d", direction)
	}
	if direction == DirectionFORWARD && m.Index() < 0 {
		return errors.New("index must not be negative for forward reads")
	}
	return nil
}
