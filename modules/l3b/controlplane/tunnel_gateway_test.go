//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
)

func Test_L3B_TunnelFirstInsertFailure(t *testing.T) {
	for _, protocol := range []layers.IPProtocol{layers.IPProtocolTCP, layers.IPProtocolUDP} {
		t.Run(protocol.String(), func(t *testing.T) {
			dataplane, service, table := sessionPipeline(t, sessionConfig(), protocol)
			frame := nativeFrame(t, false, protocol, "10.0.0.1", "192.0.2.20", 12345, 80)
			front := table.Table.Head.Load()
			require.Zero(t, front.KeyCursor)
			func() {
				defer atomic.StoreUint32(&front.KeyCursor, 0)
				atomic.StoreUint32(&front.KeyCursor, front.IndexSize)
				result, err := dataplane.Round(0, 0, frame)
				require.NoError(t, err)
				require.Empty(t, result.Output)
				require.Len(t, result.Drop, 1)
				require.Equal(t, uint64(1), nativeServiceCounts(t, dataplane.Instance(), "pins")["session_insert"])
			}()
			require.NoError(t, service.UpdateRing([]uint32{1}))
			result, err := dataplane.Round(0, 0, frame)
			require.NoError(t, err)
			require.Empty(t, result.Drop)
			require.Len(t, result.Output, 1)
			require.Equal(t, []byte{192, 0, 2, 2}, result.Output[0][30:34])
			require.EqualValues(t, 1, front.KeyCursor)
		})
	}
}

func Test_L3B_TunnelGatewayPin(t *testing.T) {
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativeDataplane(t)
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	service := &pb.VirtualServiceT{
		Name: "edge", Key: &pb.VsKeyT{Vip: []byte{192, 0, 2, 20}, Protocol: new(pb.TransportTcp), Port: new(uint32(80))},
		Scheduler: new(pb.SchedulerHash), Encapsulation: new(pb.EncapsulationGre),
		SourceBaseIpv4: []byte{192, 0, 2, 30}, MaxSessionSlots: new(uint32(1024)), Reals: &pb.RealListT{},
	}
	for _, address := range []net.IP{{192, 0, 2, 1}, {192, 0, 2, 2}} {
		service.Reals.Members = append(service.Reals.Members, &pb.RealT{Key: &pb.RealKeyT{DestinationAddress: address}})
	}
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.InstanceID = xcfg.NewRequired(uint32(0))
	connection, _ := startConfiguredGateway(t, config, dataplane)
	client := pb.NewL3bServiceClient(connection)
	ctx := t.Context()
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := pb.Call(ctx, client.PrepareCreate, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := pb.Call(ctx, client.CreateService, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: "parent", Permit: permit(pb.KindService, "parent")})
	require.NoError(t, err)
	_, err = pb.Call(ctx, client.ApplyServicePolicy, &pb.ApplyServicePolicyRequestT{Service: &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBindingT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclfb.RuleT{{Kind: aclfb.RuleKindL2, Actions: []*aclfb.ActionT{{Kind: aclfb.ActionKindPass}}}}}})
	require.NoError(t, err)
	service.Parent = &pb.ObjectRefT{Name: "parent", Incarnation: parent.Accepted.Incarnation}
	assignReals(service)
	created, err := pb.Call(ctx, client.CreateVirtualService, &pb.CreateVirtualServiceRequestT{
		Vs: service, Permit: permit(pb.KindVirtualService, service.Name), InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	ref := &pb.ObjectRefT{Name: service.Name, Incarnation: created.Accepted.Incarnation}
	state, err := pb.Call(ctx, client.GetVirtualServiceStatus, &pb.GetVirtualServiceStatusRequestT{Name: service.Name})
	require.NoError(t, err)
	require.Len(t, state.Page.Reals, 2)
	first, second := state.Page.Reals[0].Real, state.Page.Reals[1].Real
	token := created.Accepted.Token
	enable := func(real *pb.RealRefT) {
		t.Helper()
		reply, err := pb.Call(ctx, client.UpdateRealServerState, &pb.UpdateRealServerStateRequestT{
			Name: service.Name, ExpectedToken: token, Targets: []*pb.SetStateT{{Real: real, Enabled: new(true)}},
		})
		require.NoError(t, err)
		token = reply.Accepted.Token
	}
	enable(first)
	publishReals(t, client, ref, 1, 1)
	_, err = pb.Call(ctx, client.CreateModuleConfig, &pb.CreateModuleConfigRequestT{
		Config: &pb.ModuleConfigT{Name: "test", Services: checkedService(t, client, service.Parent, ref)}, Permit: permit(pb.KindModuleConfig, "test"),
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	send := func(port uint16, real *pb.RealRefT) []byte {
		t.Helper()
		frame := nativeFrame(t, false, layers.IPProtocolTCP, "10.0.0.1", "192.0.2.20", port, 80)
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		require.Empty(t, result.Drop)
		require.Len(t, result.Output, 1)
		output := result.Output[0]
		require.Len(t, output, len(frame)+24)
		require.Equal(t, real.Key.DestinationAddress, output[30:34])
		require.Equal(t, []byte{0, 0, 8, 0}, output[34:38])
		require.Equal(t, frame[14:], output[38:])
		return output
	}
	original := send(12345, first)
	enable(second)
	require.Equal(t, original, send(12345, first))
	publishReals(t, client, ref, 0, 1)
	require.Equal(t, original, send(12345, first))
	send(12346, second)
	for _, fault := range []string{"stale token", "unknown mode", "unknown GRE extension", "invalid source"} {
		t.Run(fault, func(t *testing.T) {
			candidate := pb.Clone(service, pb.GetRootAsVirtualService)
			candidate.Reals = &pb.RealListT{Members: []*pb.RealT{{Key: second.Key}}}
			expectedToken, want := token, codes.InvalidArgument
			switch fault {
			case "stale token":
				expectedToken, want = created.Accepted.Token, codes.Aborted
			case "unknown mode":
				candidate.Encapsulation = new(pb.Encapsulation(999))
			case "unknown GRE extension":
				want = codes.Internal
			case "invalid source":
				candidate.SourceBaseIpv4 = make([]byte, 4)
			}
			var err error
			if fault == "unknown GRE extension" {
				b := flatbuffers.NewBuilder(256)
				name := b.CreateString(candidate.Name)
				key := candidate.Key.Pack(b)
				parent := candidate.Parent.Pack(b)
				reals := candidate.Reals.Pack(b)
				source := b.CreateByteVector(candidate.SourceBaseIpv4)
				token := b.CreateByteVector(expectedToken)
				b.StartObject(17)
				b.PrependUint32Slot(16, 42, 0)
				pb.VirtualServiceAddName(b, name)
				pb.VirtualServiceAddKey(b, key)
				pb.VirtualServiceAddParent(b, parent)
				pb.VirtualServiceAddReals(b, reals)
				pb.VirtualServiceAddSourceBaseIpv4(b, source)
				pb.VirtualServiceAddEncapsulation(b, pb.EncapsulationGre)
				pb.VirtualServiceAddScheduler(b, *candidate.Scheduler)
				pb.VirtualServiceAddMaxSessionSlots(b, *candidate.MaxSessionSlots)
				vs := b.EndObject()
				pb.UpdateVirtualServiceRequestStart(b)
				pb.UpdateVirtualServiceRequestAddVs(b, vs)
				pb.UpdateVirtualServiceRequestAddExpectedToken(b, token)
				b.Finish(pb.UpdateVirtualServiceRequestEnd(b))
				_, err = client.UpdateVirtualService(ctx, xgrpc.TakeFlatBuffer[pb.UpdateVirtualServiceRequest](b))
			} else {
				_, err = pb.Call(ctx, client.UpdateVirtualService, &pb.UpdateVirtualServiceRequestT{Vs: candidate, ExpectedToken: expectedToken})
			}
			require.Equal(t, want, status.Code(err), err)
			current, err := pb.Call(ctx, client.GetVirtualService, &pb.GetVirtualServiceRequestT{Name: service.Name})
			require.NoError(t, err)
			require.Equal(t, token, current.Page.Accepted.Token)
			_, _, states, err := pb.DecodeVirtualState(current.Page.Chunk)
			require.NoError(t, err)
			require.Len(t, states, 2)
			require.Equal(t, original, send(12345, first))
			sessions, err := pb.Call(ctx, client.ListSessions, &pb.ListSessionsRequestT{Name: service.Name, Limit: 10})
			require.NoError(t, err)
			require.Len(t, sessions.Page.Records, 2)
			for _, record := range sessions.Page.Records {
				if pb.Value(record.Key.ClientPort) == 12345 {
					require.True(t, pb.Equal(first, record.Real))
					return
				}
			}
			t.Fatal("original pin missing")
		})
	}
}
