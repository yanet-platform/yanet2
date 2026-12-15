//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"context"
	"net"
	"path/filepath"
	"sync/atomic"
	"testing"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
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
	domain, err := objectshm.ClockDomain()
	require.NoError(t, err)
	assignment := l3b.HealthAssignment{ID: "checks", VS: "edge", Username: "checker", ClockDomain: domain, Revision: "r1", LeaseMs: 30000}
	service := &pb.VirtualService{
		Name: assignment.VS, Key: &pb.VsKey{Vip: []byte{192, 0, 2, 20}, Protocol: pb.Transport_TRANSPORT_TCP.Enum(), Port: new(uint32(80))},
		Scheduler: pb.Scheduler_SCHEDULER_HASH.Enum(), Encapsulation: pb.Encapsulation_ENCAPSULATION_GRE.Enum(),
		SourceBaseIpv4: []byte{192, 0, 2, 30}, MaxSessionSlots: new(uint32(1024)), Reals: &pb.RealList{},
	}
	for _, address := range []net.IP{{192, 0, 2, 1}, {192, 0, 2, 2}} {
		service.Reals.Members = append(service.Reals.Members, &pb.Real{Key: &pb.RealKey{DestinationAddress: address}})
		assignment.Checks = append(assignment.Checks, l3b.HealthCheck{Address: address.String(), ID: "probe", Retries: new(uint8(0)), MaxAgeMs: 20000})
	}
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.Health = []l3b.HealthAssignment{assignment}
	factory := func(owner *agent.Agent, options ...cpconfig.UpdateOption) l3b.BackendV2 {
		require.NoError(t, dataplane.UseAllocatorMapping(owner.Instance))
		require.NoError(t, cpconfig.UpdateModules(owner.Instance, nil, options...))
		publisher, err := l3b.NewHealthPublisher(owner, config.Health, options...)
		require.NoError(t, err)
		return publisher
	}
	connection := startConfiguredGateway(t, config, pb.L3BService_ServiceDesc.ServiceName,
		l3b.WithUpdateOptions(cpconfig.WithDelivery(dataplane.Deliver)),
		l3b.WithV2Backend(factory, func(context.Context) l3b.ResolvedIdentity {
			return l3b.ResolvedIdentity{Username: assignment.Username, AuthMethod: l3b.AuthMethodX509}
		}))
	client := pb.NewL3BServiceClient(connection)
	ctx := t.Context()
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	service.Parent = &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation}
	created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs: service, Permit: permit(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name), InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	ref := &pb.ObjectRef{Name: service.Name, Incarnation: created.Accepted.Incarnation}
	state, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: service.Name})
	require.NoError(t, err)
	require.Len(t, state.Page.Reals, 2)
	first, second := state.Page.Reals[0].Real, state.Page.Reals[1].Real
	token := created.Accepted.Token
	enable := func(real *pb.RealRef) {
		t.Helper()
		reply, err := client.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{
			Name: service.Name, ExpectedToken: token, Targets: []*pb.SetState{{Real: real, Enabled: new(true)}},
		})
		require.NoError(t, err)
		token = reply.Accepted.Token
	}
	enable(first)
	open := &pb.OpenHealthStreamRequest{AssignmentId: []byte(assignment.ID), ActivationId: state.Page.VsState.HealthActivationId}
	stream, err := client.OpenHealthStream(ctx, open)
	require.NoError(t, err)
	now, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	view := &pb.SubmitHealthViewRequest{Context: &pb.HealthContext{
		AssignmentId: open.AssignmentId, ActivationId: open.ActivationId,
		StreamId: stream.StreamId, Seq: 1, ConfigRevision: []byte(assignment.Revision),
	}}
	for idx, real := range []*pb.RealRef{first, second} {
		view.Checks = append(view.Checks, &pb.CheckerEvidence{
			Vs: ref, Real: real, CheckerId: []byte("probe"), ProbeId: []byte{byte(idx + 1)},
			Success: new(true), ProbeStartedMs: now, ProbeCompletedMs: now,
		})
	}
	_, err = client.SubmitHealthView(ctx, view)
	require.NoError(t, err)
	_, err = client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Bindings: &pb.BindingList{Members: []*pb.ObjectRef{ref}}}, Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test"),
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	send := func(port uint16, real *pb.RealRef) []byte {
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
	weighted, err := client.UpdateRealServerWeight(ctx, &pb.UpdateRealServerWeightRequest{
		Name: service.Name, ExpectedToken: token, Targets: []*pb.SetWeight{{Real: first, Weight: new(uint32(0))}},
	})
	require.NoError(t, err)
	token = weighted.Accepted.Token
	require.Equal(t, original, send(12345, first))
	send(12346, second)
	for _, fault := range []string{"stale token", "unknown mode", "unknown GRE extension", "invalid source"} {
		t.Run(fault, func(t *testing.T) {
			candidate := proto.CloneOf(service)
			candidate.Reals.Members = []*pb.Real{{Key: second.Key}}
			expectedToken, want := token, codes.InvalidArgument
			switch fault {
			case "stale token":
				expectedToken, want = created.Accepted.Token, codes.Aborted
			case "unknown mode":
				candidate.Encapsulation = pb.Encapsulation(999).Enum()
			case "unknown GRE extension":
				field := protowire.AppendTag(nil, 1000, protowire.BytesType)
				candidate.ProtoReflect().SetUnknown(protowire.AppendString(field, "gre_key=42"))
			case "invalid source":
				candidate.SourceBaseIpv4 = make([]byte, 4)
			}
			_, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: candidate, ExpectedToken: expectedToken})
			require.Equal(t, want, status.Code(err), err)
			current, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: service.Name})
			require.NoError(t, err)
			require.Equal(t, token, current.Page.Accepted.Token)
			_, _, states, err := pb.DecodeVirtualServiceExport(current.Page.Chunk)
			require.NoError(t, err)
			require.Len(t, states, 2)
			require.Equal(t, original, send(12345, first))
			sessions, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: service.Name, Limit: 10})
			require.NoError(t, err)
			require.Len(t, sessions.Page.Records, 2)
			for _, record := range sessions.Page.Records {
				if record.Key.GetClientPort() == 12345 {
					require.True(t, proto.Equal(first, record.Real))
					return
				}
			}
			t.Fatal("original pin missing")
		})
	}
}

func Test_L3B_TunnelUnsupportedDocuments(t *testing.T) {
	require.NoError(t, protojson.Unmarshal([]byte(`{"encapsulation":"ENCAPSULATION_GRE"}`), &pb.VirtualService{}))
	for _, document := range []string{
		`{"encapsulation":"ENCAPSULATION_NAT"}`,
		`{"encapsulation":"ENCAPSULATION_GRE","gre_key":42}`,
		`{"encapsulation":"ENCAPSULATION_GRE","gre_checksum":true}`,
		`{"encapsulation":"ENCAPSULATION_GRE","gre_sequence":1}`,
	} {
		require.Error(t, protojson.Unmarshal([]byte(document), &pb.VirtualService{}), document)
	}
}
