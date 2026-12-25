package aclsnapshot_test

import (
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclsnapshot"
)

// Test_Snapshot_TCPFlags verifies that each TCP bit corresponds to its named
// field and that a clear bit is distinguishable from an omitted one.
func Test_Snapshot_TCPFlags(t *testing.T) {
	var transports []aclshm.Transport
	for bit := range 8 {
		for _, value := range []uint8{0, 1 << bit} {
			transports = append(transports, aclshm.Transport{
				Protocol: aclshm.TransportTCP,
				TCPFlags: aclshm.TCPFlags{Mask: 1 << bit, Value: value},
			})
		}
	}
	snapshot := buildSnapshot(t, []aclshm.ACLRule{{Kind: aclshm.RuleKindL4, Transports: transports}})
	received, decoded := takeRequest(t, snapshot)
	var response aclfb.ShowConfigResponse
	require.True(t, response.InitFlatBuffer(wireBytes(t, received.ShowConfig())))
	var rule aclfb.Rule
	require.True(t, response.Rules(&rule, 0))
	for idx := range transports {
		var transport aclfb.Transport
		var payload flatbuffers.Table
		var header aclfb.Tcp
		require.True(t, rule.Transports(&transport, idx))
		require.True(t, transport.Protocol(&payload))
		header.Init(payload.Bytes, payload.Pos)
		for bit, flag := range [...]*bool{
			header.Fin(), header.Syn(), header.Rst(), header.Psh(),
			header.Ack(), header.Urg(), header.Ece(), header.Cwr(),
		} {
			if bit == idx/2 {
				require.NotNil(t, flag)
				require.Equal(t, idx%2 != 0, *flag)
			} else {
				require.Nil(t, flag)
			}
		}
	}
	require.Equal(t, transports, decoded[0].Transports)
}

// Test_Snapshot_UnknownCondition verifies that a new field cannot turn a
// restricted TCP match into a wildcard on a receiver that ignores it.
func Test_Snapshot_UnknownCondition(t *testing.T) {
	builder := flatbuffers.NewBuilder(0)
	builder.StartObject(9)
	builder.PrependBoolSlot(8, true, false)
	header := builder.EndObject()
	aclfb.TransportStart(builder)
	aclfb.TransportAddProtocolType(builder, aclfb.ProtocolTcp)
	aclfb.TransportAddProtocol(builder, header)
	transports := builder.CreateVectorOfTables([]flatbuffers.UOffsetT{aclfb.TransportEnd(builder)})
	aclfb.RuleStart(builder)
	aclfb.RuleAddKind(builder, aclfb.RuleKindL4)
	aclfb.RuleAddTransports(builder, transports)
	request := repeatedRuleRequest(t, builder, aclfb.RuleEnd(builder), 1)
	_, _, err := aclsnapshot.TakeRequest(&request)
	require.ErrorContains(t, err, "unknown TCP condition")
	require.Nil(t, request.Table().Bytes)
}

// Test_Snapshot_SharedICMPTypes verifies that nested type lists count toward
// the same budget as the rules that reference them.
func Test_Snapshot_SharedICMPTypes(t *testing.T) {
	builder := flatbuffers.NewBuilder(0)
	const count = 32
	aclfb.IcmpTypesStartValuesVector(builder, count)
	for idx := range uint32(count) {
		builder.PrependUint32(idx)
	}
	values := builder.EndVector(count)
	aclfb.IcmpTypesStart(builder)
	aclfb.IcmpTypesAddValues(builder, values)
	types := aclfb.IcmpTypesEnd(builder)
	aclfb.IcmpStart(builder)
	aclfb.IcmpAddTypes(builder, types)
	header := aclfb.IcmpEnd(builder)
	aclfb.TransportStart(builder)
	aclfb.TransportAddProtocolType(builder, aclfb.ProtocolIcmp)
	aclfb.TransportAddProtocol(builder, header)
	transports := builder.CreateVectorOfTables([]flatbuffers.UOffsetT{aclfb.TransportEnd(builder)})
	aclfb.RuleStart(builder)
	aclfb.RuleAddKind(builder, aclfb.RuleKindL4)
	aclfb.RuleAddTransports(builder, transports)
	request := repeatedRuleRequest(t, builder, aclfb.RuleEnd(builder), 4)
	_, _, err := aclsnapshot.TakeRequest(&request)
	require.ErrorIs(t, err, aclshm.ErrInvalidRule)
	require.ErrorContains(t, err, "transports[0]")
}
