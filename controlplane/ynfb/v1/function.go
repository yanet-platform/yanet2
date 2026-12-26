package ynfb

import (
	"bytes"
	"errors"
	"fmt"
	"iter"

	flatbuffers "github.com/google/flatbuffers/go"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
)

func NewGetFunctionRequest(name string) *xgrpc.FlatBuffer[GetFunctionRequest] {
	builder := flatbuffers.NewBuilder(64 + len(name))
	request := GetFunctionRequestT{Id: &commonfb.FunctionIdT{Name: name}}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[GetFunctionRequest](builder)
}

// NewFunctionUpdate freezes the desired state for repeated comparisons and
// publication to multiple gateways.
func NewFunctionUpdate(function *FunctionT) *UpdateFunctionRequest {
	builder := flatbuffers.NewBuilder(256)
	request := UpdateFunctionRequestT{Function: function}
	builder.Finish(request.Pack(builder))
	return GetRootAsUpdateFunctionRequest(builder.FinishedBytes(), 0)
}

func NewUpdateFunctionResponse() *xgrpc.FlatBuffer[UpdateFunctionResponse] {
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&UpdateFunctionResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[UpdateFunctionResponse](builder)
}

func (m *GetFunctionRequest) Validate() error {
	if m == nil {
		return errors.New("id is required")
	}
	return validateFunctionID(m.Id(nil))
}

func (m *UpdateFunctionRequest) Validate() error {
	var function Function
	if m == nil || m.Function(&function) == nil {
		return errors.New("function is required")
	}
	if err := function.Validate(); err != nil {
		return fmt.Errorf("function: %w", err)
	}

	return nil
}

func (m *DeleteFunctionRequest) Validate() error {
	if m == nil {
		return errors.New("id is required")
	}
	return validateFunctionID(m.Id(nil))
}

func validateFunctionID(id *commonfb.FunctionId) error {
	if id == nil {
		return errors.New("id is required")
	}
	if err := id.Validate(); err != nil {
		return fmt.Errorf("id: %w", err)
	}
	return nil
}

// Validate checks the function identity, required nested messages and chain
// weights.
func (m *Function) Validate() error {
	if m == nil {
		return errors.New("id is required")
	}
	if err := validateFunctionID(m.Id(nil)); err != nil {
		return err
	}

	var sum uint64
	var chain FunctionChain
	for idx := range m.ChainsLength() {
		m.Chains(&chain, idx)
		if err := chain.Validate(); err != nil {
			return fmt.Errorf("chains[%d]: %w", idx, err)
		}
		weight := chain.Weight()
		if weight > commonpb.MaxWeightSum-sum {
			return fmt.Errorf(
				"chains weight sum %d must be in range 0..%d",
				sum+weight, commonpb.MaxWeightSum,
			)
		}
		sum += weight
	}
	return nil
}

// Validate checks the chain definition and its individual weight.
func (m *FunctionChain) Validate() error {
	var chain Chain
	if m == nil || m.Chain(&chain) == nil {
		return errors.New("chain is required")
	}
	if err := chain.Validate(); err != nil {
		return fmt.Errorf("chain: %w", err)
	}

	if weight := m.Weight(); weight > commonpb.MaxWeightSum {
		return fmt.Errorf(
			"weight %d must be in range 0..%d",
			weight, commonpb.MaxWeightSum,
		)
	}
	return nil
}

// MaxChainNameLen includes the terminating NUL in the native name buffer.
const MaxChainNameLen = 80

func (m *Chain) Validate() error {
	if err := commonfb.ValidateTargetName("name", m.Name(), MaxChainNameLen); err != nil {
		return err
	}
	var module commonfb.ModuleId
	for idx := range m.ModulesLength() {
		m.Modules(&module, idx)
		if err := module.Validate(); err != nil {
			return fmt.Errorf("modules[%d]: %w", idx, err)
		}
	}
	return nil
}

func (m *Function) AllChains() iter.Seq[FunctionChain] {
	return tables(m.ChainsLength(), m.Chains)
}

func (m *Chain) AllModules() iter.Seq[commonfb.ModuleId] {
	return tables(m.ModulesLength(), m.Modules)
}

// Equal compares definitions in packet processing order.
func (m *Function) Equal(other *Function) bool {
	return m.EqualIgnoringModules(other, "")
}

// EqualIgnoringModules skips an exact module type on both sides when set.
func (m *Function) EqualIgnoringModules(other *Function, ignore string) bool {
	if m == nil || other == nil {
		return m == other
	}
	leftID, rightID := m.Id(nil), other.Id(nil)
	if (leftID == nil) != (rightID == nil) || leftID != nil && !bytes.Equal(leftID.Name(), rightID.Name()) {
		return false
	}
	if m.ChainsLength() != other.ChainsLength() {
		return false
	}
	var left, right FunctionChain
	for idx := range m.ChainsLength() {
		m.Chains(&left, idx)
		other.Chains(&right, idx)
		if left.Weight() != right.Weight() || !equalChains(left.Chain(nil), right.Chain(nil), ignore) {
			return false
		}
	}
	return true
}

func equalChains(left, right *Chain, ignore string) bool {
	if left == nil || right == nil {
		return left == right
	}
	if !bytes.Equal(left.Name(), right.Name()) {
		return false
	}
	var leftModule, rightModule commonfb.ModuleId
	leftIdx, rightIdx := 0, 0
	for {
		leftIdx = nextModule(left, leftIdx, ignore, &leftModule)
		rightIdx = nextModule(right, rightIdx, ignore, &rightModule)
		if leftIdx < 0 || rightIdx < 0 {
			return leftIdx == rightIdx
		}
		if !bytes.Equal(leftModule.Type(), rightModule.Type()) || !bytes.Equal(leftModule.Name(), rightModule.Name()) {
			return false
		}
	}
}

// nextModule returns the next search position, or -1 at the end of the chain.
func nextModule(chain *Chain, idx int, ignore string, module *commonfb.ModuleId) int {
	for idx < chain.ModulesLength() {
		chain.Modules(module, idx)
		idx++
		if ignore == "" || string(module.Type()) != ignore {
			return idx
		}
	}
	return -1
}
