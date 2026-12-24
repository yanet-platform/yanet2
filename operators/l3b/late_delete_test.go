//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type delayedDelete struct {
	pb.L3BServiceClient
	requests []proto.Message
	deliver  func(context.Context) error
}

func (m *delayedDelete) DeleteModuleConfig(ctx context.Context, request *pb.DeleteModuleConfigRequest, options ...grpc.CallOption) (*pb.DeleteModuleConfigResponse, error) {
	copy := proto.CloneOf(request)
	m.requests = append(m.requests, copy)
	if len(m.requests) == 1 {
		m.deliver = func(live context.Context) error {
			_, err := m.L3BServiceClient.DeleteModuleConfig(live, copy, options...)
			return err
		}
		return nil, status.Error(codes.Unavailable, "delivery delayed")
	}
	return m.L3BServiceClient.DeleteModuleConfig(ctx, request, options...)
}

func (m *delayedDelete) DeleteVirtualService(ctx context.Context, request *pb.DeleteVirtualServiceRequest, options ...grpc.CallOption) (*pb.DeleteVirtualServiceResponse, error) {
	copy := proto.CloneOf(request)
	m.requests = append(m.requests, copy)
	if len(m.requests) == 1 {
		m.deliver = func(live context.Context) error {
			_, err := m.L3BServiceClient.DeleteVirtualService(live, copy, options...)
			return err
		}
		return nil, status.Error(codes.Unavailable, "delivery delayed")
	}
	return m.L3BServiceClient.DeleteVirtualService(ctx, request, options...)
}

// deletionPass reopens the same durable state under the next operator owner.
func deletionPass(ctx context.Context, fixture inventoryGateway, client pb.L3BServiceClient) error {
	fixture.config.Owner++
	return runInventoryFixture(ctx, fixture.config, client)
}

// deletionVersion bypasses the fault injector to observe the accepted object.
func deletionVersion(fixture inventoryGateway, name string) (*pb.AcceptedVersion, error) {
	if name == "test" {
		result, err := fixture.client.GetModuleConfig(fixture.ctx, &pb.GetModuleConfigRequest{Name: name})
		return result.GetPage().GetAccepted(), err
	}
	result, err := fixture.client.GetVirtualService(fixture.ctx, &pb.GetVirtualServiceRequest{Name: name})
	return result.GetPage().GetAccepted(), err
}

// deletionFixture removes exactly one eligible object before any sibling.
func deletionFixture(t *testing.T, name string) (inventoryGateway, *pb.AcceptedVersion) {
	t.Helper()
	fixture := newInventoryGateway(t)
	fixture.publish("A1", "A2", "B1")
	require.NoError(t, deletionPass(fixture.ctx, fixture, fixture.client))
	version, err := deletionVersion(fixture, name)
	require.NoError(t, err)
	if name == "test" {
		fixture.publish()
	} else {
		fixture.publish("A1", "B1")
	}
	return fixture, version
}

// blockDeletion introduces a real incoming reference without changing the token.
func blockDeletion(t *testing.T, fixture inventoryGateway, name string, version *pb.AcceptedVersion) func() {
	t.Helper()
	if name == "test" {
		healthPipeline(t, fixture.dataplane)
		return func() {
			chain := cpconfig.ChainConfig{
				Name:    "test",
				Modules: []cpconfig.ChainModuleConfig{{Type: "forward", Name: "sink"}},
			}
			function := cpconfig.FunctionConfig{
				Name:   "test",
				Chains: []cpconfig.FunctionChainConfig{{Chain: chain, Weight: 1}},
			}
			require.NoError(t, cpconfig.UpdateFunctions(
				fixture.dataplane.Instance(), []cpconfig.FunctionConfig{function}, cpconfig.WithDelivery(fixture.dataplane.Deliver),
			))
		}
	}
	worker := fixture.dataplane.Instance().Dp.Workers.Get().Get()
	installed := worker.ConfigGenEctx.Load()
	worker.ConfigGenEctx.Store(nil)
	return func() { worker.ConfigGenEctx.Store(installed) }
}

// Test_Gateway_L3BDeleteLate verifies that a rejected retry cannot settle
// a request still in transit when intent returns.
func Test_Gateway_L3BDeleteLate(t *testing.T) {
	for _, name := range []string{"test", "A2"} {
		t.Run(name, func(t *testing.T) {
			fixture, original := deletionFixture(t, name)
			client := &delayedDelete{L3BServiceClient: fixture.client}
			pass := func() error { return deletionPass(fixture.ctx, fixture, client) }
			unchanged := func() {
				t.Helper()
				actual, err := deletionVersion(fixture, name)
				require.NoError(t, err)
				require.True(t, proto.Equal(original, actual))
			}
			require.Equal(t, codes.Unavailable, status.Code(pass()))
			require.Len(t, client.requests, 1)
			if name != "test" {
				require.Equal(t, original.Incarnation, fixture.read(name).Accepted.Incarnation)
				original = fixture.read(name).Accepted
				require.Equal(t, original.Token, client.requests[0].(*pb.DeleteVirtualServiceRequest).ExpectedToken)
			}
			unchanged()
			unregistered, _ := inventoryClient(t)
			require.Equal(t, codes.Unavailable, status.Code(deletionPass(fixture.ctx, fixture, unregistered)))
			release := blockDeletion(t, fixture, name, original)
			require.Equal(t, codes.FailedPrecondition, status.Code(pass()))
			require.Len(t, client.requests, 2)
			require.True(t, proto.Equal(client.requests[0], client.requests[1]))
			release()
			unchanged()
			fixture.publish("A1", "A2", "B1")
			assert.Error(t, pass(), "accepted a target still subject to the first delete")
			unchanged()
			require.Len(t, client.requests, 2)
			retired := map[string]*pb.AcceptedVersion{}
			if name == "test" {
				for _, child := range []string{"A1", "A2", "B1"} {
					retired[child] = fixture.read(child).Accepted
				}
			}
			require.NoError(t, client.deliver(fixture.ctx))
			_, err := deletionVersion(fixture, name)
			require.Equal(t, codes.NotFound, status.Code(err))
			require.NoError(t, pass())
			restored, err := deletionVersion(fixture, name)
			require.NoError(t, err)
			require.NotEqual(t, original.Incarnation, restored.Incarnation)
			require.NoError(t, pass())
			stable, err := deletionVersion(fixture, name)
			require.NoError(t, err)
			require.True(t, proto.Equal(restored, stable))
			require.Len(t, client.requests, 2+len(retired))
			for _, request := range client.requests[2:] {
				deletion := request.(*pb.DeleteVirtualServiceRequest)
				old := retired[deletion.Name]
				require.NotNil(t, old)
				require.Equal(t, old.Token, deletion.ExpectedToken)
				require.NotEqual(t, old.Incarnation, fixture.read(deletion.Name).Accepted.Incarnation)
				delete(retired, deletion.Name)
			}
			require.Empty(t, retired)
		})
	}
}

// Test_Gateway_L3BDeleteUnknown verifies that an unrelated VIP can recover
// while the lost delete still fences the returning service across restarts.
func Test_Gateway_L3BDeleteUnknown(t *testing.T) {
	fixture := newInventoryGateway(t)
	grant, err := fixture.client.PrepareCreate(fixture.ctx, &pb.PrepareCreateRequest{
		Kind: pb.Kind_KIND_SERVICE.Enum(), Name: "parent",
	})
	require.NoError(t, err)
	_, err = fixture.client.CreateService(fixture.ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: "parent", Permit: grant.Permit})
	require.NoError(t, err)
	fixture.publish("A1", "A2", "B1", "B2")
	require.NoError(t, deletionPass(fixture.ctx, fixture, fixture.client))
	original := fixture.read("A2").Accepted
	fixture.publish("A1", "B1", "B2")
	client := &delayedDelete{L3BServiceClient: fixture.client}
	require.Equal(t, codes.Unavailable, status.Code(deletionPass(fixture.ctx, fixture, client)))
	retired := fixture.read("A2").Accepted
	require.Equal(t, original.Incarnation, retired.Incarnation)
	require.NotEqual(t, original.Token, retired.Token)
	original = retired
	fixture.publish("A1", "A2", "B1", "B2")
	require.ErrorIs(t, deletionPass(fixture.ctx, fixture, client), op.ErrIncomplete)
	require.Len(t, client.requests, 1)
	require.True(t, proto.Equal(original, fixture.read("A2").Accepted))
	changeWeight := func(name string) []byte {
		t.Helper()
		before := fixture.read(name)
		_, _, states, err := pb.DecodeVirtualServiceExport(before.Chunk)
		require.NoError(t, err)
		_, err = fixture.client.UpdateRealServerWeight(fixture.ctx, &pb.UpdateRealServerWeightRequest{
			Name: name, ExpectedToken: before.Accepted.Token,
			Targets: []*pb.SetWeight{{Real: states[0].Real, Weight: new(uint32(9))}},
		})
		require.NoError(t, err)
		return before.Chunk
	}
	first := changeWeight("B1")
	second := changeWeight("B2")
	fixture.config.Owner++
	fixture.config.Timeout = 15 * time.Second
	probe := &delayedOrder{L3BServiceClient: client}
	runner := op.NewProcess(fixture.config, probe)
	release, err := runner.Claim()
	require.NoError(t, err)
	defer release()
	ctx, cancel := context.WithCancel(fixture.ctx)
	defer cancel()
	probe.onRead = func(_ context.Context, name string) {
		if name == "B2" {
			cancel()
		}
	}
	require.ErrorIs(t, runner.ReconcileOnce(ctx), context.Canceled)
	require.Equal(t, first, fixture.read("B1").Chunk)
	require.NotEqual(t, second, fixture.read("B2").Chunk)
	var reads []string
	probe.onRead = func(_ context.Context, name string) { reads = append(reads, name) }
	require.ErrorIs(t, runner.ReconcileOnce(fixture.ctx), op.ErrIncomplete)
	require.Contains(t, reads, "A2")
	require.NotContains(t, reads, "B1")
	require.Contains(t, reads, "B2")
	require.Equal(t, second, fixture.read("B2").Chunk)
	require.Len(t, client.requests, 1)
	require.True(t, proto.Equal(original, fixture.read("A2").Accepted))
}

type refuseDelete struct {
	pb.L3BServiceClient
	block func() func()
}

func (m refuseDelete) DeleteVirtualService(ctx context.Context, req *pb.DeleteVirtualServiceRequest, opts ...grpc.CallOption) (*pb.DeleteVirtualServiceResponse, error) {
	defer m.block()()
	return m.L3BServiceClient.DeleteVirtualService(ctx, req, opts...)
}

// Test_Gateway_L3BDeleteRefused verifies that a definitive rejection on
// the first attempt lets the owner reuse the original object.
func Test_Gateway_L3BDeleteRefused(t *testing.T) {
	for _, name := range []string{"test", "A2"} {
		t.Run(name, func(t *testing.T) {
			fixture, original := deletionFixture(t, name)
			block := func() func() { return blockDeletion(t, fixture, name, original) }
			client := fixture.client
			if name == "test" {
				release := block()
				require.Equal(t, codes.FailedPrecondition, status.Code(deletionPass(fixture.ctx, fixture, client)))
				release()
			} else {
				client = refuseDelete{client, block}
				require.Equal(t, codes.FailedPrecondition, status.Code(deletionPass(fixture.ctx, fixture, client)))
			}
			fixture.publish("A1", "A2", "B1")
			require.NoError(t, deletionPass(fixture.ctx, fixture, fixture.client))
			actual, err := deletionVersion(fixture, name)
			require.NoError(t, err)
			if name == "test" {
				require.True(t, proto.Equal(original, actual))
			} else {
				require.NotEqual(t, original.Incarnation, actual.Incarnation)
			}
		})
	}
}

type delayedParentDelete struct {
	pb.L3BServiceClient
	requests []*pb.DeleteServiceRequest
}

func (m *delayedParentDelete) DeleteService(_ context.Context, request *pb.DeleteServiceRequest, _ ...grpc.CallOption) (*pb.DeleteServiceResponse, error) {
	m.requests = append(m.requests, request)
	return nil, status.Error(codes.Unavailable, "delayed O20")
}

// Test_Gateway_L3BParentDelete checks that a late O20 cannot invalidate a successful reconciliation.
func Test_Gateway_L3BParentDelete(t *testing.T) {
	for _, mode := range []string{"parents", "inventory"} {
		t.Run(mode, func(t *testing.T) {
			fixture := newInventoryGateway(t)
			fixture.config.ManageInventory = mode == "inventory"
			client := &delayedParentDelete{L3BServiceClient: fixture.client}
			pass := func() error {
				fixture.config.Owner++
				return runInventoryFixture(fixture.ctx, fixture.config, client)
			}
			publish := func(version uint64, body string) {
				t.Helper()
				path := fixture.config.Services
				if fixture.config.ManageInventory {
					body += "binding_order: {}\nmodules: {}\nvirtual_services: {}\n"
				}
				require.NoError(t, os.WriteFile(path+".source", []byte(body), 0600))
				require.NoError(t, op.PublishServicesSnapshot(path, path+".source", version-1, version, sha256.Sum256([]byte(body))))
			}
			publish(1, "version: 1\nparents: [{name: parent, policy_ref: {source: test, key: allow}}]\nservices: []\n")
			require.NoError(t, pass())
			publish(2, "version: 2\nparents: []\nservices: []\n")
			require.Error(t, pass())
			require.Len(t, client.requests, 1)
			unregistered, _ := inventoryClient(t)
			require.Equal(t, codes.Unavailable, status.Code(deletionPass(fixture.ctx, fixture, unregistered)))
			require.Error(t, pass())
			require.Len(t, client.requests, 2)
			require.Equal(t, client.requests[0].ExpectedToken, client.requests[1].ExpectedToken)
			publish(3, "version: 3\nparents: [{name: parent, policy_ref: {source: test, key: allow}}]\nservices: []\n")
			require.Error(t, pass())
			require.Len(t, client.requests, 2)
			_, err := fixture.client.DeleteService(fixture.ctx, client.requests[0])
			require.NoError(t, err)
			require.NoError(t, pass())
			_, err = fixture.client.DeleteService(fixture.ctx, client.requests[1])
			require.Equal(t, codes.Aborted, status.Code(err))
			actual, err := fixture.client.GetService(fixture.ctx, &pb.GetServiceRequest{Name: "parent"})
			require.NoError(t, err)
			require.NotEqual(t, client.requests[0].ExpectedToken, actual.Page.Accepted.Token)
		})
	}
}

type deletionTakeover struct {
	pb.L3BServiceClient
	observe func(string)
	fail    bool
}

func (m *deletionTakeover) GetModuleConfig(ctx context.Context, request *pb.GetModuleConfigRequest, options ...grpc.CallOption) (*pb.GetModuleConfigResponse, error) {
	if m.fail {
		m.observe("unavailable " + request.Name)
		return nil, status.Error(codes.Unavailable, "read unavailable")
	}
	result, err := m.L3BServiceClient.GetModuleConfig(ctx, request, options...)
	m.observe(status.Code(err).String() + " " + request.Name)
	return result, err
}

func (m *deletionTakeover) CreateService(ctx context.Context, request *pb.CreateServiceRequest, options ...grpc.CallOption) (*pb.CreateServiceResponse, error) {
	m.observe("create " + request.Name)
	return m.L3BServiceClient.CreateService(ctx, request, options...)
}

func (m *deletionTakeover) DeleteVirtualService(ctx context.Context, request *pb.DeleteVirtualServiceRequest, options ...grpc.CallOption) (*pb.DeleteVirtualServiceResponse, error) {
	m.observe("delete " + request.Name)
	return m.L3BServiceClient.DeleteVirtualService(ctx, request, options...)
}

// Test_Gateway_L3BDeleteTakeover verifies that even a new parent cannot
// be created until the new owner resolves the previous deletion.
func Test_Gateway_L3BDeleteTakeover(t *testing.T) {
	fixture, original := deletionFixture(t, "test")
	first := &delayedDelete{L3BServiceClient: fixture.client}
	require.Equal(t, codes.Unavailable, status.Code(deletionPass(fixture.ctx, fixture, first)))
	require.Len(t, first.requests, 1)
	require.NoError(t, first.deliver(fixture.ctx))
	path := fixture.config.Services
	body := []byte("version: 3\nparents: [{name: parent, policy_ref: {source: test, key: allow}}, {name: extra, policy_ref: {source: test, key: allow}}]\nservices: []\nbinding_order: {}\nmodules: {}\nvirtual_services: {}\n")
	require.NoError(t, os.WriteFile(path+".source", body, 0600))
	require.NoError(t, op.PublishServicesSnapshot(path, path+".source", 2, 3, sha256.Sum256(body)))
	var events []string
	client := &deletionTakeover{L3BServiceClient: fixture.client, fail: true}
	client.observe = func(event string) {
		t.Helper()
		events = append(events, event)
		data, err := os.ReadFile(path + ".state")
		require.NoError(t, err)
		require.Greater(t, len(data), sha256.Size)
		digest := sha256.Sum256(data[sha256.Size:])
		require.Equal(t, digest[:], data[:sha256.Size])
		witness, err := os.ReadFile(path + ".lock")
		require.NoError(t, err)
		require.True(t, bytes.HasPrefix(witness, digest[:]))
		var state struct {
			Owner         uint64
			Modules       map[string][]byte
			DeletePending *struct {
				Kind               pb.Kind
				Name               string
				Incarnation, Token []byte
			}
		}
		require.NoError(t, json.Unmarshal(data[sha256.Size:], &state))
		require.Equal(t, fixture.config.Owner, state.Owner)
		if event == "create extra" || strings.HasPrefix(event, "delete ") {
			if state.DeletePending != nil {
				assert.Equal(t, pb.Kind_KIND_VIRTUAL_SERVICE, state.DeletePending.Kind)
				assert.Equal(t, "delete "+state.DeletePending.Name, event)
			}
			assert.NotContains(t, state.Modules, "test")
			return
		}
		require.Equal(t, original.Incarnation, state.Modules["test"])
		require.NotNil(t, state.DeletePending)
		require.Equal(t, pb.Kind_KIND_MODULE_CONFIG, state.DeletePending.Kind)
		require.Equal(t, "test", state.DeletePending.Name)
		require.Equal(t, original.Incarnation, state.DeletePending.Incarnation)
		require.Equal(t, original.Token, state.DeletePending.Token)
	}
	require.Equal(t, codes.Unavailable, status.Code(deletionPass(fixture.ctx, fixture, client)))
	require.Equal(t, []string{"unavailable test"}, events)
	_, err := fixture.client.GetService(fixture.ctx, &pb.GetServiceRequest{Name: "extra"})
	require.Equal(t, codes.NotFound, status.Code(err))
	client.fail = false
	events = nil
	require.NoError(t, deletionPass(fixture.ctx, fixture, client))
	require.Len(t, events, 5)
	require.Equal(t, "NotFound test", events[0])
	require.ElementsMatch(t, []string{"create extra", "delete A1", "delete A2", "delete B1"}, events[1:])
	_, err = fixture.client.GetService(fixture.ctx, &pb.GetServiceRequest{Name: "extra"})
	require.NoError(t, err)
}
