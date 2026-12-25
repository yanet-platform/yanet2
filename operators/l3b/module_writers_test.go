//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type moduleWriterProbe struct {
	pb.L3BServiceClient
	virtual, bindings                  atomic.Int32
	committed, resumeVS, resumeBinding chan struct{}
	prepared                           chan *pb.UpdateModuleConfigRequest
	rejected                           chan error
	accepted                           chan *pb.UpdateModuleConfigRequest
}

func (m *moduleWriterProbe) UpdateVirtualService(ctx context.Context, request *pb.UpdateVirtualServiceRequest, options ...grpc.CallOption) (*pb.UpdateVirtualServiceResponse, error) {
	result, err := m.L3BServiceClient.UpdateVirtualService(ctx, request, options...)
	if request.Vs.Name == "A1" && err == nil && m.virtual.Add(1) == 1 {
		close(m.committed)
		select {
		case <-m.resumeVS:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return result, err
}

func (m *moduleWriterProbe) UpdateModuleConfig(ctx context.Context, request *pb.UpdateModuleConfigRequest, options ...grpc.CallOption) (*pb.UpdateModuleConfigResponse, error) {
	if request.Config.Name != "test" || len(request.Config.Services.GetMembers()) == 0 {
		return m.L3BServiceClient.UpdateModuleConfig(ctx, request, options...)
	}
	attempt := m.bindings.Add(1)
	if attempt == 1 {
		m.prepared <- proto.CloneOf(request)
		select {
		case <-m.resumeBinding:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	result, err := m.L3BServiceClient.UpdateModuleConfig(ctx, request, options...)
	if attempt == 1 {
		m.rejected <- err
	} else if err == nil {
		select {
		case m.accepted <- proto.CloneOf(request):
		default:
		}
	}
	return result, err
}

// Test_Gateway_L3BRetiredModuleWriter verifies that a restart still deletes a
// module whose managed VIPs the new configuration no longer maps, so a
// checkpoint-owned module cannot strand its inventory.
func Test_Gateway_L3BRetiredModuleWriter(t *testing.T) {
	fixture := newInventoryGateway(t)
	config := fixture.config
	config.Owner = 1
	fixture.publish("A1", "B1")
	require.NoError(t, runInventoryFixture(fixture.ctx, config, fixture.client))
	// The published inventory drops the module and the configuration drops
	// its managed VIPs; only the checkpoint still owns the module.
	fixture.publish()
	config.Managed = map[string]string{}
	config.Owner++
	cert := fixture.authority.IssueClient(t, "l3b-operator")
	config.Gateway.TLS = &xgrpc.ClientTLSConfig{
		CAFile:   fixture.authority.BundleFile(),
		KeyPairs: []xgrpc.KeyPairConfig{tlscert.FileKeyPair(t, cert.CertFile, cert.KeyFile)},
	}
	missing := *config
	missing.Socket = ""
	_, err := op.NewOperator(&missing)
	require.Error(t, err)
	worker, err := op.NewOperator(config)
	require.NoError(t, err)
	require.NoError(t, worker.Close())
	require.NoError(t, runInventoryFixture(fixture.ctx, config, fixture.client))
	_, err = fixture.client.GetModuleConfig(fixture.ctx, &pb.GetModuleConfigRequest{Name: "test"})
	require.Equal(t, codes.NotFound, status.Code(err))
	for _, name := range []string{"A1", "B1"} {
		_, err = fixture.client.GetVirtualService(fixture.ctx, &pb.GetVirtualServiceRequest{Name: name})
		require.Equal(t, codes.NotFound, status.Code(err))
	}
}

// Test_Gateway_L3BPendingRetiredModule verifies that the first restart after
// a lost create reply removes a module that has lost its last managed VIP.
func Test_Gateway_L3BPendingRetiredModule(t *testing.T) {
	fixture := newInventoryGateway(t)
	config := fixture.config
	config.Owner = 1
	fixture.publish("A1", "B1")
	ctx, cancel := context.WithCancel(fixture.ctx)
	defer cancel()
	probe := &creationProbe{L3BServiceClient: fixture.client, name: "test", stop: cancel}
	require.Error(t, runInventoryFixture(ctx, config, probe))
	require.NotNil(t, probe.accepted)

	fixture.publish()
	config.Managed = map[string]string{}
	config.Owner++
	require.NoError(t, runInventoryFixture(fixture.ctx, config, fixture.client))
	_, err := fixture.client.GetModuleConfig(fixture.ctx, &pb.GetModuleConfigRequest{Name: "test"})
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_Gateway_L3BModuleWriters exercises the per-module writer and the independent CP publication check.
func Test_Gateway_L3BModuleWriters(t *testing.T) {
	t.Run("separate parents", func(t *testing.T) { checkModuleWriters(t, false) })
	t.Run("shared parent", func(t *testing.T) { checkModuleWriters(t, true) })
}

func checkModuleWriters(t *testing.T, shared bool) {
	fixture := newInventoryGateway(t)
	config, client := fixture.config, fixture.client
	config.Managed["192.0.2.21"] = "other"
	config.Owner = 1
	fixture.publish("A1", "B1")
	path := config.Services
	original, err := os.ReadFile(path + ".source")
	require.NoError(t, err)
	separate := strings.NewReplacer(
		"version: 1\n", "version: 2\n",
		"192.0.2.21, module: test", "192.0.2.21, module: other",
		"binding_order: {test: [A1, B1]}", "binding_order: {test: [A1], other: [B1]}",
		"modules: {test: {metadata: shared}}", "modules: {test: {metadata: shared}, other: {metadata: neighbour}}",
	).Replace(string(original))
	publish := func(version uint64, body []byte) {
		t.Helper()
		require.NoError(t, os.WriteFile(path+".source", body, 0600))
		require.NoError(t, op.PublishServicesSnapshot(path, path+".source", version-1, version, sha256.Sum256(body)))
	}
	if !shared {
		separate = strings.NewReplacer(
			"parents: [", "parents: [{name: other-parent, policy_ref: {source: test, key: allow}}, ",
			"  B1:\n    parent: parent", "  B1:\n    parent: other-parent",
		).Replace(separate)
	}
	publish(2, []byte(separate))
	fixture.runACL(t)
	require.NoError(t, runInventoryFixture(fixture.ctx, config, client))
	healthPipeline(t, fixture.dataplane)
	chain := cpconfig.ChainConfig{Name: "test", Modules: []cpconfig.ChainModuleConfig{
		{Type: "l3b", Name: "test"}, {Type: "l3b", Name: "other"}, {Type: "forward", Name: "sink"},
	}}
	function := cpconfig.FunctionConfig{Name: "test", Chains: []cpconfig.FunctionChainConfig{{Chain: chain, Weight: 1}}}
	require.NoError(t, cpconfig.UpdateFunctions(fixture.dataplane.Instance(), []cpconfig.FunctionConfig{function}, cpconfig.WithDelivery(fixture.dataplane.Deliver)))
	fixture.health("A1")
	fixture.health("B1")
	initial, neighbour := fixture.read("A1"), fixture.read("B1")
	changed := strings.NewReplacer("version: 2\n", "version: 3\n", "  A1:\n", "  A1:\n    metadata: desired\n").Replace(separate)
	require.Contains(t, changed, "metadata: desired")
	publish(3, []byte(changed))
	config.Owner++
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: config.Socket, Net: "unix"})
	require.NoError(t, err)
	probe := &moduleWriterProbe{
		L3BServiceClient: client,
		committed:        make(chan struct{}), resumeVS: make(chan struct{}), resumeBinding: make(chan struct{}),
		prepared: make(chan *pb.UpdateModuleConfigRequest, 1), rejected: make(chan error, 1), accepted: make(chan *pb.UpdateModuleConfigRequest, 1),
	}
	ctx, cancel := context.WithCancel(fixture.ctx)
	done := make(chan struct{})
	var failure error
	go func() {
		defer close(done)
		failure = op.NewProcess(config, probe).Run(ctx)
	}()
	defer func() {
		cancel()
		listener.Close()
		<-done
	}()
	const group, other = "192.0.2.20/32", "192.0.2.21/32"
	started, stopped := map[string]bool{}, map[string]bool{}
	last := map[string]uint64{}
	var prepared *pb.UpdateModuleConfigRequest
	var competing *pb.AcceptedVersion
	var released, closing bool
	var renewals int
	limit := time.Now().Add(12 * time.Second)
	for len(stopped) < 2 {
		require.NoError(t, listener.SetDeadline(limit))
		connection, err := listener.AcceptUnix()
		require.NoError(t, err)
		require.NoError(t, connection.SetDeadline(limit))
		var command op.RouteCommand
		require.NoError(t, json.NewDecoder(connection).Decode(&command))
		require.Contains(t, []string{group, other}, command.VIP)
		require.Equal(t, config.Owner, command.Owner)
		if command.Action == "withdraw" {
			if !started[command.VIP] {
				require.EqualValues(t, 1, command.Serial)
				started[command.VIP] = true
			} else {
				require.True(t, closing, "unexpected withdrawal: %+v", command)
				require.EqualValues(t, 2, command.Serial)
				stopped[command.VIP] = true
			}
			require.NoError(t, json.NewEncoder(connection).Encode(command.WithdrawalID))
			require.NoError(t, connection.Close())
			continue
		}
		require.NoError(t, connection.Close())
		require.True(t, started[command.VIP] && !stopped[command.VIP])
		require.EqualValues(t, 1, command.Serial)
		if last[command.VIP] == 0 {
			require.Equal(t, "announce", command.Action)
		} else {
			require.Equal(t, "renew", command.Action)
		}
		require.Greater(t, command.Ready, last[command.VIP])
		last[command.VIP] = command.Ready
		if closing {
			continue
		}
		if command.VIP == group {
			require.NotNil(t, competing, "premature admission")
			if command.Action == "renew" {
				closing = true
				cancel()
			}
			continue
		}
		if command.Action != "renew" || !started[group] || competing != nil {
			continue
		}
		if !released {
			select {
			case <-probe.committed:
			default:
				continue
			}
			require.Zero(t, probe.bindings.Load(), "module write overlapped the VS reply")
			renewals++
			if renewals == 3 {
				released, renewals = true, 0
				close(probe.resumeVS)
			}
			continue
		}
		if prepared == nil {
			select {
			case prepared = <-probe.prepared:
			default:
				continue
			}
		}
		renewals++
		if renewals == 3 {
			require.NotEmpty(t, prepared.ExpectedPublication)
			if shared {
				require.Equal(t, [][]byte{{192, 0, 2, 21}}, prepared.Config.ExcludedVips)
			}
			require.EqualValues(t, 1, probe.virtual.Load())
			current := fixture.read("A1")
			require.Equal(t, initial.Accepted.Incarnation, current.Accepted.Incarnation)
			require.NotEqual(t, initial.Accepted.Token, current.Accepted.Token)
			descriptor, _, _, err := pb.DecodeVirtualServiceExport(current.Chunk)
			require.NoError(t, err)
			require.Equal(t, "desired", descriptor.GetMetadata())
			descriptor.Metadata = new("concurrent")
			updated, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: descriptor, ExpectedToken: current.Accepted.Token})
			require.NoError(t, err)
			competing = updated.Accepted
			close(probe.resumeBinding)
		}
	}
	<-done
	require.NoError(t, failure)
	require.EqualValues(t, 2, probe.virtual.Load())
	require.EqualValues(t, 2, probe.bindings.Load())
	require.Len(t, probe.rejected, 1)
	require.Equal(t, codes.Aborted, status.Code(<-probe.rejected))
	require.Len(t, probe.accepted, 1)
	fresh := <-probe.accepted
	require.True(t, proto.Equal(prepared.Config, fresh.Config))
	require.Equal(t, prepared.ExpectedToken, fresh.ExpectedToken)
	require.NotEqual(t, prepared.ExpectedPublication, fresh.ExpectedPublication)
	final := fixture.read("A1")
	require.Equal(t, initial.Accepted.Incarnation, final.Accepted.Incarnation)
	require.NotEqual(t, competing.Token, final.Accepted.Token)
	descriptor, _, _, err := pb.DecodeVirtualServiceExport(final.Chunk)
	require.NoError(t, err)
	require.Equal(t, "desired", descriptor.GetMetadata())
	require.True(t, proto.Equal(neighbour.Accepted, fixture.read("B1").Accepted))
}
