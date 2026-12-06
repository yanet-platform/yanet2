//go:build sdk_rust_fixtures

package dataplane_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/bindings/rust/yanet-sdk-fixture/tests/dataplane"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk/sdkfixture"
)

// poolBed starts a bed that publishes a fixture of that mode before a
// forwarding instance, so a packet it passes ends on the transmit list and one
// it drops on the drop list.
func poolBed(t *testing.T, mode uint64, arg uint64) *bed {
	t.Helper()

	bed := newBed(t)
	options := fixtureOf(mode)
	options.arg = arg
	bed.serveBeforeForward(bed.fixtureInstance(options))
	return bed
}

// setBudget bounds the packets the bed's pool still gives out.
func setBudget(t *testing.T, bed *bed, budget int) {
	t.Helper()

	require.NoError(t, bed.harness.SetAllocationBudget(budget))
}

// Test_Emit_AllocatedPackets_EndByVerdict verifies that a packet a module makes
// from the pool ends on the list its verdict names: the passed one on the
// transmit list, the dropped one on the drop list.
func Test_Emit_AllocatedPackets_EndByVerdict(t *testing.T) {
	bed := poolBed(t, sdkfixture.FixtureModeEmit, 0)
	source := ipv4UDP()

	result := bed.run(0, source)

	require.ElementsMatch(t, [][]byte{source, {0x5a}}, result.Output)
	require.Len(t, result.Drop, 1)
	require.Empty(t, result.Drop[0])
}

// Test_Emit_AllocatedPackets_LeaveNothingOutstanding verifies that once the
// round is over, every packet a module made from the pool is back in it.
func Test_Emit_AllocatedPackets_LeaveNothingOutstanding(t *testing.T) {
	bed := poolBed(t, sdkfixture.FixtureModeEmit, 0)

	result := bed.run(0, ipv4UDP())

	require.Zero(t, result.OutstandingMbufs)
}

// Test_Emit_ExhaustedPool_MakesNoPacket verifies that a module finds the pool
// empty when it asks for a packet, and makes none.
func Test_Emit_ExhaustedPool_MakesNoPacket(t *testing.T) {
	bed := poolBed(t, sdkfixture.FixtureModeEmit, 0)
	setBudget(t, bed, 0)

	result := bed.run(0, ipv4UDP())

	require.Len(t, result.Output, 1)
	require.Empty(t, result.Drop)
}

// Test_Emit_ExhaustedPool_StillPassesTheInput verifies that a module whose
// allocation fails still passes the packet it was given.
func Test_Emit_ExhaustedPool_StillPassesTheInput(t *testing.T) {
	bed := poolBed(t, sdkfixture.FixtureModeEmit, 0)
	setBudget(t, bed, 0)
	source := ipv4UDP()

	result := bed.run(0, source)

	require.Equal(t, [][]byte{source}, result.Output)
}

// Test_Emit_PoolGivenBack_MakesPacketsAgain verifies that a module allocates
// again once the pool has packets to give.
func Test_Emit_PoolGivenBack_MakesPacketsAgain(t *testing.T) {
	bed := poolBed(t, sdkfixture.FixtureModeEmit, 0)
	setBudget(t, bed, 0)
	bed.run(0, ipv4UDP())
	setBudget(t, bed, 2)
	source := ipv4UDP()

	result := bed.run(0, source)

	require.ElementsMatch(t, [][]byte{source, {0x5a}}, result.Output)
	require.Len(t, result.Drop, 1)
	require.Empty(t, result.Drop[0])
}

// Test_Clone_ExhaustedPool_MakesNoCopy verifies that a module finds the pool
// empty when it asks for a copy of a packet, and gets none.
func Test_Clone_ExhaustedPool_MakesNoCopy(t *testing.T) {
	bed := poolBed(t, sdkfixture.FixtureModeClone, 0)
	setBudget(t, bed, 0)

	result := bed.run(0, ipv4UDP())

	require.Len(t, result.Output, 1)
}

// Test_Clone_PoolGivenBack_MakesACopyAgain verifies that a module gets a copy
// once the pool has a packet to give.
func Test_Clone_PoolGivenBack_MakesACopyAgain(t *testing.T) {
	bed := poolBed(t, sdkfixture.FixtureModeClone, 0)
	setBudget(t, bed, 0)
	bed.run(0, ipv4UDP())
	setBudget(t, bed, 1)

	result := bed.run(0, ipv4UDP())

	require.Len(t, result.Output, 2)
}

// Test_Clone_Copy_CarriesTheSourcesFrame verifies that the copy of a packet has
// the frame of the packet, but for the byte the module sets.
func Test_Clone_Copy_CarriesTheSourcesFrame(t *testing.T) {
	bed := poolBed(t, sdkfixture.FixtureModeClone, 0)
	expected := ipv4UDP()
	expected[0] = 0xff

	result := bed.run(0, ipv4UDP())

	require.Contains(t, result.Output, expected)
}

// Test_Clone_Copy_CarriesTheSourcesParsedOffsets verifies that the copy of a
// packet is parsed as the packet is: the source and the copy have their
// network header at 14 and their transport header at 34.
func Test_Clone_Copy_CarriesTheSourcesParsedOffsets(t *testing.T) {
	bed := poolBed(t, sdkfixture.FixtureModeClone, 0)

	result := bed.run(0, ipv4UDP())

	offsets := make([][2]uint16, 0, len(result.OutputDescriptors))
	for _, descriptor := range result.OutputDescriptors {
		offsets = append(offsets, [2]uint16{descriptor.NetworkOffset, descriptor.TransportOffset})
	}
	require.Equal(t, [][2]uint16{{14, 34}, {14, 34}}, offsets)
}

// Test_Clone_Source_IsLeftUnchanged verifies that copying a packet leaves the
// frame of the packet as it was.
func Test_Clone_Source_IsLeftUnchanged(t *testing.T) {
	bed := poolBed(t, sdkfixture.FixtureModeClone, 0)
	source := ipv4UDP()

	result := bed.run(0, source)

	require.Contains(t, result.Output, source)
}

// withRecirculationLimit makes a bed's harness let a packet lineage
// recirculate that many times.
func withRecirculationLimit(limit uint16) func(*nativetest.Config) {
	return func(config *nativetest.Config) {
		config.PacketRecircLimit = limit
	}
}

// droppedDescriptor returns the descriptor of the dropped packet of that frame.
func droppedDescriptor(t *testing.T, result *nativetest.RoundResult, frame []byte) helperproto.PacketDescriptor {
	t.Helper()

	for idx, dropped := range result.Drop {
		if bytes.Equal(dropped, frame) {
			return result.DropDescriptors[idx]
		}
	}
	require.FailNow(t, "the frame is not on the drop list")
	return helperproto.PacketDescriptor{}
}

// cloneWithoutForward runs a packet through a module that copies it, on a bed
// whose lineages may recirculate seven times.
//
// Nothing after the module sends a packet out, so both are on the drop list.
func cloneWithoutForward(t *testing.T) (*nativetest.RoundResult, []byte, []byte) {
	t.Helper()

	bed := newBed(t, withRecirculationLimit(7))
	bed.serve([]*instance{bed.fixtureInstance(fixtureOf(sdkfixture.FixtureModeClone))}, nil)
	source := ipv4UDP()
	copied := ipv4UDP()
	copied[0] = 0xff
	return bed.run(0, source), source, copied
}

// Test_Clone_Source_KeepsTheCeilingOfTheRecirculationBudget verifies that
// copying a packet splits its recirculation budget and leaves the source the
// larger half: 4 of 7.
func Test_Clone_Source_KeepsTheCeilingOfTheRecirculationBudget(t *testing.T) {
	result, source, _ := cloneWithoutForward(t)

	require.Equal(t, uint16(4), droppedDescriptor(t, result, source).RecircRemaining)
}

// Test_Clone_Copy_TakesTheFloorOfTheRecirculationBudget verifies that copying a
// packet splits its recirculation budget and gives the copy the smaller half:
// 3 of 7.
func Test_Clone_Copy_TakesTheFloorOfTheRecirculationBudget(t *testing.T) {
	result, _, copied := cloneWithoutForward(t)

	require.Equal(t, uint16(3), droppedDescriptor(t, result, copied).RecircRemaining)
}

// Test_AllocPrepend_UpToTheHeadroomBeyondTheDescriptor_Succeeds verifies that a
// module prepends to a pool packet as many bytes as its buffer holds in front
// of the frame beyond the descriptor that shares it.
func Test_AllocPrepend_UpToTheHeadroomBeyondTheDescriptor_Succeeds(t *testing.T) {
	bed := poolBed(t, sdkfixture.FixtureModeAllocPrepend, uint64(dataplane.PrependRoom))

	result := bed.run(0, ipv4UDP())

	require.Contains(t, result.Output, bytes.Repeat([]byte{0xbb}, dataplane.PrependRoom))
}

// Test_AllocPrepend_OneByteBeyondTheHeadroom_IsRefused verifies that a prepend
// one byte past the room a pool packet's buffer has is refused, so that the
// module drops the packet.
func Test_AllocPrepend_OneByteBeyondTheHeadroom_IsRefused(t *testing.T) {
	bed := poolBed(t, sdkfixture.FixtureModeAllocPrepend, uint64(dataplane.PrependRoom+1))

	result := bed.run(0, ipv4UDP())

	require.Len(t, result.Drop, 1)
	require.Empty(t, result.Drop[0])
}

// Test_Free_FreedPackets_EndOnNoList verifies that the packets a module made
// and freed, a copy and an allocated one, end on neither the transmit nor the
// drop list, where the input it passed ends on the transmit list.
func Test_Free_FreedPackets_EndOnNoList(t *testing.T) {
	bed := poolBed(t, sdkfixture.FixtureModeFree, 0)
	source := ipv4UDP()

	result := bed.run(0, source)

	require.Equal(t, [][]byte{source}, result.Output)
	require.Empty(t, result.Drop)
}

// Test_Free_FreedPackets_LeaveNothingOutstanding verifies that once the round
// is over, every packet a module made and freed is back in the pool.
func Test_Free_FreedPackets_LeaveNothingOutstanding(t *testing.T) {
	bed := poolBed(t, sdkfixture.FixtureModeFree, 0)

	result := bed.run(0, ipv4UDP())

	require.Zero(t, result.OutstandingMbufs)
}

// Test_Free_FreedPackets_CountedByNoModuleCounter verifies that the counters of
// a module that frees the packets it made count the input it passed in and
// out, and none of the freed packets.
func Test_Free_FreedPackets_CountedByNoModuleCounter(t *testing.T) {
	bed := newBed(t)
	inst := bed.fixtureInstance(fixtureOf(sdkfixture.FixtureModeFree))
	bed.serveBeforeForward(inst)
	source := ipv4UDP()
	bed.run(0, source)

	for _, tc := range []struct {
		name    string
		counter string
		want    []uint64
	}{
		{name: "input counter counts the input", counter: "rx", want: packetsAndBytes(1, len(source))},
		{name: "output counter counts only the passed input", counter: "tx", want: packetsAndBytes(1, len(source))},
		{name: "drop counter counts no freed packet", counter: "drop", want: packetsAndBytes(0, 0)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, bed.counter(inst, tc.counter)[0])
		})
	}
}
