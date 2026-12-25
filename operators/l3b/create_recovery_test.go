//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

type creationProbe struct {
	pb.L3BServiceClient
	name     string
	stop     context.CancelFunc
	accepted *pb.AcceptedVersion
	virtual  *pb.CreateVirtualServiceRequest
	module   *pb.ModuleConfig
	creates  int
	deletes  [][]byte
}

// record drops the first successful reply and ends that operator's pass.
func (m *creationProbe) record(name string, accepted *pb.AcceptedVersion, err error) error {
	if name != m.name {
		return err
	}
	m.creates++
	if err != nil || m.stop == nil {
		return err
	}
	m.accepted = proto.CloneOf(accepted)
	m.stop()
	return status.Error(codes.Unavailable, "lost successful create reply")
}

func (m *creationProbe) CreateService(ctx context.Context, request *pb.CreateServiceRequest, options ...grpc.CallOption) (*pb.CreateServiceResponse, error) {
	result, err := m.L3BServiceClient.CreateService(ctx, request, options...)
	if err := m.record(request.Name, result.GetAccepted(), err); err != nil {
		return nil, err
	}
	return result, nil
}

func (m *creationProbe) CreateVirtualService(ctx context.Context, request *pb.CreateVirtualServiceRequest, options ...grpc.CallOption) (*pb.CreateVirtualServiceResponse, error) {
	if request.Vs.Name == m.name {
		m.virtual = proto.CloneOf(request)
	}
	result, err := m.L3BServiceClient.CreateVirtualService(ctx, request, options...)
	if err := m.record(request.Vs.Name, result.GetAccepted(), err); err != nil {
		return nil, err
	}
	return result, nil
}

func (m *creationProbe) CreateModuleConfig(ctx context.Context, request *pb.CreateModuleConfigRequest, options ...grpc.CallOption) (*pb.CreateModuleConfigResponse, error) {
	if request.Config.Name == m.name {
		m.module = proto.CloneOf(request.Config)
	}
	result, err := m.L3BServiceClient.CreateModuleConfig(ctx, request, options...)
	if err := m.record(request.Config.Name, result.GetAccepted(), err); err != nil {
		return nil, err
	}
	return result, nil
}

func (m *creationProbe) DeleteService(ctx context.Context, request *pb.DeleteServiceRequest, options ...grpc.CallOption) (*pb.DeleteServiceResponse, error) {
	if request.Name == m.name {
		m.deletes = append(m.deletes, request.ExpectedToken)
	}
	return m.L3BServiceClient.DeleteService(ctx, request, options...)
}

func (m *creationProbe) DeleteVirtualService(ctx context.Context, request *pb.DeleteVirtualServiceRequest, options ...grpc.CallOption) (*pb.DeleteVirtualServiceResponse, error) {
	if request.Name == m.name {
		m.deletes = append(m.deletes, request.ExpectedToken)
	}
	return m.L3BServiceClient.DeleteVirtualService(ctx, request, options...)
}

func (m *creationProbe) DeleteModuleConfig(ctx context.Context, request *pb.DeleteModuleConfigRequest, options ...grpc.CallOption) (*pb.DeleteModuleConfigResponse, error) {
	if request.Name == m.name {
		m.deletes = append(m.deletes, request.ExpectedToken)
	}
	return m.L3BServiceClient.DeleteModuleConfig(ctx, request, options...)
}

// Test_Gateway_L3BCreateRecovery verifies that a lost creation reply permits
// removal only of the original incarnation after two operator restarts.
func Test_Gateway_L3BCreateRecovery(t *testing.T) {
	for _, tc := range []struct {
		kind pb.Kind
		name string
	}{
		{pb.Kind_KIND_SERVICE, "parent"},
		{pb.Kind_KIND_VIRTUAL_SERVICE, "A1"},
		{pb.Kind_KIND_MODULE_CONFIG, "test"},
	} {
		for _, scenario := range []string{"original", "recreated"} {
			t.Run(tc.kind.String()+"/"+scenario, func(t *testing.T) {
				checkCreationRecovery(t, tc.kind, tc.name, scenario == "recreated")
			})
		}
	}
}

// checkCreationRecovery keeps the accepted reply outside the restarted operator.
func checkCreationRecovery(t *testing.T, kind pb.Kind, name string, foreign bool) {
	t.Helper()
	fixture := newInventoryGateway(t)
	ctx, client := fixture.ctx, fixture.client
	read := func() (*pb.SnapshotPage, error) {
		switch kind {
		case pb.Kind_KIND_SERVICE:
			result, err := client.GetService(ctx, &pb.GetServiceRequest{Name: name})
			return result.GetPage(), err
		case pb.Kind_KIND_VIRTUAL_SERVICE:
			result, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
			return result.GetPage(), err
		default:
			result, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: name})
			return result.GetPage(), err
		}
	}
	pass := func(attempt context.Context, stop context.CancelFunc) (*creationProbe, error) {
		fixture.config.Owner++
		probe := &creationProbe{L3BServiceClient: client, name: name, stop: stop}
		return probe, runInventoryFixture(attempt, fixture.config, probe)
	}
	ownership := func() []byte {
		t.Helper()
		data, err := os.ReadFile(fixture.config.Services + ".state")
		require.NoError(t, err)
		require.Greater(t, len(data), sha256.Size)
		body := data[sha256.Size:]
		digest := sha256.Sum256(body)
		require.Equal(t, digest[:], data[:sha256.Size])
		var saved struct {
			Owner   uint64
			Parents map[string][]byte
			Virtual map[string][]byte
			Modules map[string][]byte
		}
		require.NoError(t, json.Unmarshal(body, &saved))
		require.Equal(t, fixture.config.Owner, saved.Owner)
		switch kind {
		case pb.Kind_KIND_SERVICE:
			return saved.Parents[name]
		case pb.Kind_KIND_VIRTUAL_SERVICE:
			return saved.Virtual[name]
		default:
			return saved.Modules[name]
		}
	}
	fixture.publish("A1", "B1")
	attempt, stop := context.WithCancel(ctx)
	defer stop()
	first, err := pass(attempt, stop)
	require.Error(t, err)
	require.ErrorIs(t, attempt.Err(), context.Canceled, "first inventory pass: %v", err)
	require.Equal(t, 1, first.creates)
	require.Empty(t, first.deletes)
	require.NotNil(t, first.accepted)
	initial, err := read()
	require.NoError(t, err)
	require.True(t, initial.Complete)
	require.True(t, proto.Equal(first.accepted, initial.Accepted))
	if foreign {
		// Use a fresh grant and the same public payload, even for the VS parent.
		token := initial.Accepted.Token
		switch kind {
		case pb.Kind_KIND_SERVICE:
			_, err = client.DeleteService(ctx, &pb.DeleteServiceRequest{Name: name, ExpectedToken: token})
		case pb.Kind_KIND_VIRTUAL_SERVICE:
			retired, retireErr := client.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequest{Name: name, ExpectedToken: token})
			require.NoError(t, retireErr)
			_, err = client.DeleteVirtualService(ctx, &pb.DeleteVirtualServiceRequest{Name: name, ExpectedToken: retired.Accepted.Token})
		case pb.Kind_KIND_MODULE_CONFIG:
			_, err = client.DeleteModuleConfig(ctx, &pb.DeleteModuleConfigRequest{Name: name, ExpectedToken: token})
		}
		require.NoError(t, err)
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		switch kind {
		case pb.Kind_KIND_SERVICE:
			_, err = client.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: name, Permit: grant.Permit})
		case pb.Kind_KIND_VIRTUAL_SERVICE:
			_, err = client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: first.virtual.Vs, InitialSessionSlots: first.virtual.InitialSessionSlots, Permit: grant.Permit})
		case pb.Kind_KIND_MODULE_CONFIG:
			_, err = client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: first.module, Permit: grant.Permit})
		}
		require.NoError(t, err)
		initial, err = read()
		require.NoError(t, err)
		require.NotEqual(t, first.accepted.Incarnation, initial.Accepted.Incarnation)
	}
	second, recovery := pass(ctx, nil)
	require.Zero(t, second.creates)
	require.Empty(t, second.deletes)
	current, err := read()
	require.NoError(t, err)
	require.Equal(t, initial.Accepted.Incarnation, current.Accepted.Incarnation)
	if foreign {
		require.True(t, proto.Equal(initial, current), "replacement changed on recovery")
		require.NotEqual(t, current.Accepted.Incarnation, ownership())
	} else {
		require.NoError(t, recovery)
		require.Equal(t, first.accepted.Incarnation, ownership())
	}
	if !foreign && kind == pb.Kind_KIND_VIRTUAL_SERVICE {
		retired, err := client.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequest{Name: name, ExpectedToken: current.Accepted.Token})
		require.NoError(t, err)
		current.Accepted = retired.Accepted
	}
	fixture.publish()
	third, removal := pass(ctx, nil)
	require.Zero(t, third.creates)
	final, err := read()
	if foreign {
		require.Empty(t, third.deletes)
		require.NoError(t, err)
		require.True(t, proto.Equal(initial, final), "replacement changed on removal")
		require.NotEqual(t, final.Accepted.Incarnation, ownership())
		return
	}
	require.NoError(t, removal)
	require.Equal(t, [][]byte{current.Accepted.Token}, third.deletes)
	require.Equal(t, codes.NotFound, status.Code(err))
	require.Nil(t, final)
	require.Empty(t, ownership())
}
