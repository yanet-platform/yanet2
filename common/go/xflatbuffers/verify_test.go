package xflatbuffers_test

import (
	"bytes"
	"encoding/binary"
	"math"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xflatbuffers"
	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/testdata/messages"
)

// request builds a chain with a shared child at each level when fanout exceeds one.
func request(levels, fanout int) []byte {
	builder := flatbuffers.NewBuilder(256)
	name := builder.CreateString("abc")
	var node flatbuffers.UOffsetT
	for range levels {
		var children flatbuffers.UOffsetT
		if node != 0 {
			messages.NodeStartChildrenVector(builder, fanout)
			for range fanout {
				builder.PrependUOffsetT(node)
			}
			children = builder.EndVector(fanout)
		}
		messages.NodeStart(builder)
		messages.NodeAddName(builder, name)
		messages.NodeAddChildren(builder, children)
		node = messages.NodeEnd(builder)
	}

	messages.RequestStartAddressesVector(builder, 1)
	commonfb.CreateIPv4Address(builder, 0x0a000001)
	addresses := builder.EndVector(1)
	messages.RequestStartPortsVector(builder, 1)
	builder.PrependUint16(443)
	ports := builder.EndVector(1)
	empty := builder.CreateString("")
	messages.RequestStartLabelsVector(builder, 2)
	builder.PrependUOffsetT(empty)
	builder.PrependUOffsetT(name)
	labels := builder.EndVector(2)
	messages.RequestStart(builder)
	messages.RequestAddRoot(builder, node)
	messages.RequestAddAddresses(builder, addresses)
	messages.RequestAddPorts(builder, ports)
	messages.RequestAddLabels(builder, labels)
	messages.FinishRequestBuffer(builder, messages.RequestEnd(builder))
	return builder.FinishedBytes()
}

// Test_VerifyRequest_Truncation verifies that no prefix is accepted,
// including one missing only the required string terminator.
func Test_VerifyRequest_Truncation(t *testing.T) {
	buffer := request(2, 1)
	require.True(t, messages.VerifyRequest(buffer))
	for idx := range len(buffer) {
		require.False(t, messages.VerifyRequest(buffer[:idx]), "prefix length %d", idx)
	}
}

// Test_VerifyRequest_Offsets verifies that fields are checked in their own
// wire representation before any nested value is read.
func Test_VerifyRequest_Offsets(t *testing.T) {
	buffer := request(2, 1)
	require.True(t, messages.VerifyRequest(buffer))
	root := messages.GetRootAsRequest(buffer, 0)
	table := root.Table()
	node := root.Root(nil).Table()
	vtable := table.Pos - flatbuffers.UOffsetT(table.GetSOffsetT(table.Pos))
	slot := func(offset flatbuffers.VOffsetT) flatbuffers.UOffsetT {
		return flatbuffers.UOffsetT(table.Offset(offset))
	}
	cases := []struct {
		name     string
		position flatbuffers.UOffsetT
		value    uint32
	}{
		{"root outside the message", 0, math.MaxUint32},
		{"unaligned root", 0, uint32(table.Pos + 1)},
		{"invalid vtable distance", table.Pos, math.MaxInt32},
		{"short vtable header", vtable, 2},
		{"invalid table size", vtable, uint32(table.GetVOffsetT(vtable))},
		{"fields beyond the table", vtable, 4<<16 | uint32(table.GetVOffsetT(vtable))},
		{"missing nested table offset", table.Pos + slot(4), 0},
		{"overlong struct vector", table.Vector(slot(6)) - 4, math.MaxUint32},
		{"invalid second string", table.Vector(slot(8)) + 4, math.MaxUint32},
		{"overlong scalar vector", table.Vector(slot(10)) - 4, math.MaxUint32},
		{"invalid child offset", node.Vector(flatbuffers.UOffsetT(node.Offset(6))), 0},
		{"overlong string", table.Indirect(table.Vector(slot(8))), math.MaxUint32},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := bytes.Clone(buffer)
			binary.LittleEndian.PutUint32(data[tc.position:], tc.value)
			require.False(t, messages.VerifyRequest(data))
		})
	}
}

// Test_VerifyRequest_Required verifies that a missing slot is accepted only
// when the schema allows the field to be absent.
func Test_VerifyRequest_Required(t *testing.T) {
	builder := flatbuffers.NewBuilder(32)
	messages.ResponseStart(builder)
	messages.FinishResponseBuffer(builder, messages.ResponseEnd(builder))
	require.True(t, messages.VerifyResponse(builder.FinishedBytes()))
	require.False(t, messages.VerifyRequest(builder.FinishedBytes()))

	builder.Reset()
	messages.NodeStart(builder)
	node := messages.NodeEnd(builder)
	messages.RequestStart(builder)
	messages.RequestAddRoot(builder, node)
	messages.FinishRequestBuffer(builder, messages.RequestEnd(builder))
	require.False(t, messages.VerifyRequest(builder.FinishedBytes()))
}

// Test_VerifyRequest_Limits verifies that nesting and repeated visits to
// shared subtrees are bounded independently.
func Test_VerifyRequest_Limits(t *testing.T) {
	require.True(t, messages.VerifyRequest(request(63, 1)))
	require.False(t, messages.VerifyRequest(request(64, 1)))
	require.True(t, messages.VerifyRequest(request(5, 2)))
	require.False(t, messages.VerifyRequest(request(16, 2)))
}

// Test_VerifyResponse_Union verifies that the discriminator selects the
// payload layout even when two tables of different sizes share a vtable.
func Test_VerifyResponse_Union(t *testing.T) {
	builder := flatbuffers.NewBuilder(64)
	messages.CounterStart(builder)
	messages.CounterAddValue(builder, 1)
	counter := messages.CounterEnd(builder)
	messages.TotalStart(builder)
	messages.TotalAddValue(builder, 1<<42)
	total := messages.TotalEnd(builder)
	messages.ResponseStart(builder)
	messages.ResponseAddTotal(builder, total)
	messages.ResponseAddResultType(builder, messages.ProbeResultCounter)
	messages.ResponseAddResult(builder, counter)
	messages.FinishResponseBuffer(builder, messages.ResponseEnd(builder))
	buffer := builder.FinishedBytes()
	require.True(t, messages.VerifyResponse(buffer))
	response := messages.GetRootAsResponse(buffer, 0)
	require.Equal(t, uint64(1<<42), response.Total(nil).Value())
	for _, tag := range []messages.ProbeResult{messages.ProbeResultNONE, messages.ProbeResultTotal, 255} {
		require.True(t, response.MutateResultType(tag))
		require.False(t, messages.VerifyResponse(buffer), "tag %d", tag)
	}

	builder.Reset()
	messages.ResponseStart(builder)
	messages.ResponseAddResultType(builder, messages.ProbeResultCounter)
	messages.FinishResponseBuffer(builder, messages.ResponseEnd(builder))
	require.False(t, messages.VerifyResponse(builder.FinishedBytes()))
}

// Test_VerifyStrict_UnknownSlots verifies that only strict contracts reject
// an extra field in a nested table.
func Test_VerifyStrict_UnknownSlots(t *testing.T) {
	child := xflatbuffers.Table{{Slot: 4, Size: 4, Align: 4}}
	root := xflatbuffers.Table{{Slot: 4, Table: &child}}
	for _, extra := range []bool{false, true} {
		builder := flatbuffers.NewBuilder(0)
		builder.StartObject(2)
		builder.PrependUint32Slot(0, 7, 0)
		if extra {
			builder.PrependUint32Slot(1, 8, 0)
		}
		offset := builder.EndObject()
		builder.StartObject(1)
		builder.PrependUOffsetTSlot(0, offset, 0)
		builder.Finish(builder.EndObject())
		buf := builder.FinishedBytes()
		require.True(t, xflatbuffers.Verify(buf, root))
		require.Equal(t, !extra, xflatbuffers.VerifyStrict(buf, root))
	}
}
