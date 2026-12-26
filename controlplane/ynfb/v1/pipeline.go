package ynfb

import (
	"bytes"
	"errors"
	"fmt"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

func NewGetPipelineRequest(name string) *xgrpc.FlatBuffer[GetPipelineRequest] {
	builder := flatbuffers.NewBuilder(64)
	request := GetPipelineRequestT{Id: &commonfb.PipelineIdT{Name: name}}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[GetPipelineRequest](builder)
}

func NewUpdatePipelineRequest(name string, functions []string) *xgrpc.FlatBuffer[UpdatePipelineRequest] {
	builder := flatbuffers.NewBuilder(128)
	pipeline := PackPipeline(builder, name, functions)
	UpdatePipelineRequestStart(builder)
	UpdatePipelineRequestAddPipeline(builder, pipeline)
	builder.Finish(UpdatePipelineRequestEnd(builder))
	return xgrpc.TakeFlatBuffer[UpdatePipelineRequest](builder)
}

// PackPipeline writes an ordered path directly from the native names.
func PackPipeline(builder *flatbuffers.Builder, name string, functions []string) flatbuffers.UOffsetT {
	id := (&commonfb.PipelineIdT{Name: name}).Pack(builder)
	offsets := make([]flatbuffers.UOffsetT, len(functions))
	for idx, function := range functions {
		offsets[idx] = (&commonfb.FunctionIdT{Name: function}).Pack(builder)
	}
	references := builder.CreateVectorOfTables(offsets)
	PipelineStart(builder)
	PipelineAddId(builder, id)
	PipelineAddFunctions(builder, references)
	return PipelineEnd(builder)
}

// Equal compares identities and every function reference in processing order.
func (m *Pipeline) Equal(other *Pipeline) bool {
	if m == nil || other == nil {
		return m == other
	}
	left, right := m.Id(nil), other.Id(nil)
	if (left == nil) != (right == nil) || left != nil && !bytes.Equal(left.Name(), right.Name()) {
		return false
	}
	if m.FunctionsLength() != other.FunctionsLength() {
		return false
	}
	var first, second commonfb.FunctionId
	for idx := range m.FunctionsLength() {
		m.Functions(&first, idx)
		other.Functions(&second, idx)
		if !bytes.Equal(first.Name(), second.Name()) {
			return false
		}
	}
	return true
}

func (m *GetPipelineRequest) Validate() error {
	if m == nil {
		return errors.New("id is required")
	}
	return validatePipelineID(m.Id(nil))
}

func (m *UpdatePipelineRequest) Validate() error {
	var pipeline Pipeline
	if m == nil || m.Pipeline(&pipeline) == nil {
		return errors.New("pipeline is required")
	}
	if err := pipeline.Validate(); err != nil {
		return fmt.Errorf("pipeline: %w", err)
	}
	return nil
}

func (m *DeletePipelineRequest) Validate() error {
	if m == nil {
		return errors.New("id is required")
	}
	return validatePipelineID(m.Id(nil))
}

func (m *Pipeline) Validate() error {
	if m == nil {
		return errors.New("pipeline is required")
	}
	if err := validatePipelineID(m.Id(nil)); err != nil {
		return err
	}
	var function commonfb.FunctionId
	for idx := range m.FunctionsLength() {
		m.Functions(&function, idx)
		if err := function.Validate(); err != nil {
			return fmt.Errorf("functions[%d]: %w", idx, err)
		}
	}
	return nil
}

func validatePipelineID(id *commonfb.PipelineId) error {
	if id == nil {
		return errors.New("id is required")
	}
	return commonfb.ValidateTargetName("id.name", id.Name(), commonfb.MaxPipelineNameLen)
}
