package l3bfb

import (
	"bytes"
	"cmp"
	"errors"
	"fmt"
	"slices"

	flatbuffers "github.com/google/flatbuffers/go"
)

// SnapshotEncodingVersion identifies the FlatBuffers export assembled from
// all pages for a single accepted object.
const SnapshotEncodingVersion = 2

// EncodeVirtualServiceExport preserves the authored real order and sorts
// the independent observations without changing the caller's slice.
func EncodeVirtualServiceExport(
	service *VirtualServiceT,
	actualSlots uint32,
	reals []*AcceptedRealT,
) ([]byte, error) {
	if service == nil {
		return nil, errors.New("the virtual service export carries no descriptor")
	}
	for idx, state := range reals {
		if state == nil || state.Real == nil || state.Real.Key == nil {
			return nil, fmt.Errorf("real_state[%d] carries no real key", idx)
		}
	}
	states := slices.Clone(reals)
	compare := func(left, right *AcceptedRealT) int {
		return compareIdentities(
			left.Real.Key.DestinationAddress, left.Real.Key.Port, left.Real.Incarnation,
			right.Real.Key.DestinationAddress, right.Real.Key.Port, right.Real.Incarnation,
		)
	}
	slices.SortFunc(states, compare)
	for idx := 1; idx < len(states); idx++ {
		if compare(states[idx-1], states[idx]) == 0 {
			real := states[idx].Real
			port := ""
			if real.Key.Port != nil {
				port = fmt.Sprintf(" port %d", *real.Key.Port)
			}
			return nil, fmt.Errorf(
				"real_state carries %x%s incarnation %x twice",
				real.Key.DestinationAddress, port, real.Incarnation,
			)
		}
	}
	return encodeSnapshot(&ExportT{
		Type:  ExportVsExport,
		Value: &VsExportT{Vs: service, ActualSlots: actualSlots, RealState: states},
	}), nil
}

// EncodeModuleConfigExport preserves the order of the accepted bindings.
func EncodeModuleConfigExport(config *ModuleConfigT) ([]byte, error) {
	if config == nil {
		return nil, errors.New("the module config export carries no configuration")
	}
	return encodeSnapshot(&ExportT{
		Type:  ExportModuleConfigExport,
		Value: &ModuleConfigExportT{Config: config},
	}), nil
}

// EncodeServiceExport includes only the name. Membership has a separate
// revision and can change without changing the service token.
func EncodeServiceExport(name string) ([]byte, error) {
	if err := validateName("service export name", name); err != nil {
		return nil, err
	}
	return encodeSnapshot(&ExportT{Type: ExportServiceExport, Value: &ServiceExportT{Name: name}}), nil
}

func encodeSnapshot(body *ExportT) []byte {
	builder := flatbuffers.NewBuilder(0)
	snapshot := SnapshotT{Body: body}
	builder.Finish(snapshot.Pack(builder))
	return builder.FinishedBytes()
}

// The address and incarnation compare by length first. Port zero sorts
// after an absent port.
func compareIdentities(
	leftAddress []byte, leftPort *uint32, leftIncarnation []byte,
	rightAddress []byte, rightPort *uint32, rightIncarnation []byte,
) int {
	if order := cmp.Compare(len(leftAddress), len(rightAddress)); order != 0 {
		return order
	}
	if order := bytes.Compare(leftAddress, rightAddress); order != 0 {
		return order
	}
	switch {
	case leftPort == nil && rightPort != nil:
		return -1
	case leftPort != nil && rightPort == nil:
		return 1
	case leftPort != nil && *leftPort != *rightPort:
		return cmp.Compare(*leftPort, *rightPort)
	}
	if order := cmp.Compare(len(leftIncarnation), len(rightIncarnation)); order != 0 {
		return order
	}
	return bytes.Compare(leftIncarnation, rightIncarnation)
}

// decodeSnapshot verifies the entire assembled body before opening the
// requested variant. The returned view borrows the unchanged input.
func decodeSnapshot(body []byte, kind Export) (flatbuffers.Table, error) {
	var snapshot Snapshot
	var table flatbuffers.Table
	if !snapshot.InitFlatBuffer(body) {
		return table, errors.New("invalid snapshot")
	}
	if snapshot.BodyType() != kind || !snapshot.Body(&table) {
		return table, fmt.Errorf("expected %s snapshot", kind)
	}
	return table, nil
}

// DecodeVirtualServiceExport returns a view into the assembled buffer.
// Equal or descending diagnostic identities invalidate the whole export.
func DecodeVirtualServiceExport(body []byte) (*VsExport, error) {
	table, err := decodeSnapshot(body, ExportVsExport)
	if err != nil {
		return nil, err
	}
	var export VsExport
	export.Init(table.Bytes, table.Pos)
	var previous *RealRef
	var state AcceptedReal
	for idx := range export.RealStateLength() {
		export.RealState(&state, idx)
		current := state.Real(nil)
		key := current.Key(nil)
		if key == nil {
			return nil, fmt.Errorf("real_state[%d] carries no real key", idx)
		}
		if previous != nil {
			before := previous.Key(nil)
			if compareIdentities(
				before.DestinationAddressBytes(), before.Port(), previous.IncarnationBytes(),
				key.DestinationAddressBytes(), key.Port(), current.IncarnationBytes(),
			) >= 0 {
				return nil, fmt.Errorf("real_state[%d] is duplicated or out of order", idx)
			}
		}
		previous = current
	}
	return &export, nil
}

// DecodeModuleConfigExport returns the ordered configuration in the
// caller's immutable buffer.
func DecodeModuleConfigExport(body []byte) (*ModuleConfig, error) {
	table, err := decodeSnapshot(body, ExportModuleConfigExport)
	if err != nil {
		return nil, err
	}
	var export ModuleConfigExport
	export.Init(table.Bytes, table.Pos)
	return export.Config(nil), nil
}

// DecodeServiceExport reads a service name under the public name grammar.
func DecodeServiceExport(body []byte) (string, error) {
	table, err := decodeSnapshot(body, ExportServiceExport)
	if err != nil {
		return "", err
	}
	var export ServiceExport
	export.Init(table.Bytes, table.Pos)
	name := string(export.Name())
	if err := validateName("service export name", name); err != nil {
		return "", err
	}
	return name, nil
}
