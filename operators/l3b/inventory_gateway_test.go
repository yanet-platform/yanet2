//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"gopkg.in/yaml.v3"

	"context"
	"crypto/sha256"
	"crypto/tls"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type inventoryGateway struct {
	ctx       context.Context
	config    *op.Config
	client    pb.L3BServiceClient
	dataplane *nativetest.Dataplane
	publish   func(...string)
	read      func(string) *pb.SnapshotPage
	health    func(string)
	check     func(...string) *pb.AcceptedVersion
	refs      map[string]*pb.ObjectRef
}

// newInventoryGateway prepares two VIPs sharing a module on two workers.
func newInventoryGateway(t *testing.T) inventoryGateway {
	t.Helper()
	return inventoryWithWeights(t, false)
}

// inventoryWithWeights can take B's quorum weight from its healthy checker.
func inventoryWithWeights(t *testing.T, dynamic bool) inventoryGateway {
	t.Helper()
	return inventoryWithPolicy(t, dynamic, nil)
}

// inventoryWithPolicy sets TCP defaults before the Gateway attaches.
func inventoryWithPolicy(t *testing.T, dynamic bool, defaults *l3b.TCPTimeoutConfig) inventoryGateway {
	t.Helper()
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     2,
		CPMemory:    256 << 20,
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain"},
		Modules:     []string{"l3b", "forward"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table"},
	})
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	domain, err := objectshm.ClockDomain()
	require.NoError(t, err)
	settings := l3b.DefaultConfig()
	if defaults != nil {
		settings.Policy.SessionTimeouts = defaults
	}
	settings.MemoryPath = xcfg.MustNonEmptyString(files[0])
	settings.InstanceID = xcfg.NewRequired(uint32(0))
	settings.MemoryRequirements = xcfg.MustNonZero(64 * datasize.MB)
	for _, name := range []string{"A1", "A2", "A3", "B1", "B2"} {
		settings.Health = append(settings.Health, l3b.HealthAssignment{
			ID:          name,
			VS:          name,
			Revision:    "r1",
			ClockDomain: domain,
			LeaseMs:     60000,
			Checks: []l3b.HealthCheck{
				{Address: "192.0.2.1", ID: "http", Retries: new(uint8(0)), MaxAgeMs: 45000},
				{Address: "192.0.2.2", ID: "http", Retries: new(uint8(0)), MaxAgeMs: 45000, QuorumSource: dynamic && name == "B1"},
			},
		})
	}
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	module, err := l3b.NewL3BModule(settings, l3b.WithUpdateOptions(delivery))
	require.NoError(t, err)
	require.NoError(t, dataplane.UseAllocatorMapping(module.NativeAgent().Instance))
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, delivery))
	client, address := inventoryClient(t, gateway.WithService(module))
	ctx, cancel := context.WithTimeout(t.Context(), 35*time.Second)
	t.Cleanup(cancel)
	require.Eventually(t, func() bool {
		_, err := client.ListServices(ctx, &pb.ListServicesRequest{Limit: 1})
		return err == nil
	}, 5*time.Second, 10*time.Millisecond, "gateway did not register L3B")
	// Keep checkpoint fsync latency out of lease timing tests on slow container storage.
	stateDir, err := os.MkdirTemp("/dev/shm", "l3b-inventory-")
	if err != nil {
		stateDir = directory
	} else {
		t.Cleanup(func() { require.NoError(t, os.RemoveAll(stateDir)) })
	}
	config := &op.Config{
		ManageInventory: true,
		ManageParents:   true,
		Managed:         map[string]string{"192.0.2.20": "test", "192.0.2.21": "test"},
		Services:        filepath.Join(stateDir, "services.yaml"),
		Socket:          filepath.Join(directory, "out"),
		Timeout:         2 * time.Second,
		Lease:           6 * time.Second,
		Interval:        50 * time.Millisecond,
		GrowPercent:     100,
		Quorum:          op.QuorumPolicy{Threshold: 2},
	}
	config.Gateway.Endpoint = xcfg.MustNonEmptyString(address)
	var version uint64
	publish := func(names ...string) {
		t.Helper()
		version++
		var body strings.Builder
		fmt.Fprintf(&body, "version: %d\n", version)
		if len(names) == 0 {
			body.WriteString("parents: []\nservices: []\nbinding_order: {}\nmodules: {}\nvirtual_services: {}\n")
		} else {
			var group, neighbours []string
			for _, name := range names {
				if name[0] == 'A' {
					group = append(group, name)
				} else {
					neighbours = append(neighbours, name)
				}
			}
			fmt.Fprintf(&body, `parents: [parent]
services:
  - {vip: 192.0.2.20, module: test, virtual_services: [%s]}
  - {vip: 192.0.2.21, module: test, virtual_services: [%s]}
binding_order: {test: [%s]}
modules: {test: {metadata: shared}}
virtual_services:
`, strings.Join(group, ", "), strings.Join(neighbours, ", "), strings.Join(names, ", "))
			for _, name := range names {
				vip := 20
				weight := "quorum_weight: 2"
				if name[0] == 'B' {
					vip = 21
					if dynamic && name == "B1" {
						weight = "quorum_source: {assignment: B1, revision: r1, checker: http}"
					}
				}
				fmt.Fprintf(&body, `  %s:
    parent: parent
    vip: 192.0.2.%d
    protocol: udp
    port: 80%c
    scheduler: hash
    source_base_ipv4: 10.0.0.1
    initial_session_slots: 64
    max_session_slots: 1024
    reals:
      - {address: 192.0.2.2, enabled: true, weight: 7, %s}
      - {address: 192.0.2.1, enabled: false, weight: 3, quorum_weight: 0}
`, name, vip, name[1], weight)
			}
		}
		data := []byte(body.String())
		source := config.Services + ".source"
		require.NoError(t, os.WriteFile(source, data, 0600))
		require.NoError(t, op.PublishServicesSnapshot(config.Services, source, version-1, version, sha256.Sum256(data)))
	}
	refs := map[string]*pb.ObjectRef{}
	read := func(name string) *pb.SnapshotPage {
		t.Helper()
		result, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name})
		require.NoError(t, err)
		require.True(t, result.Page.Complete)
		return result.Page
	}
	health := func(name string) {
		t.Helper()
		page := read(name)
		ref := &pb.ObjectRef{Name: name, Incarnation: page.Accepted.Incarnation}
		refs[name] = ref
		service, _, states, err := pb.DecodeVirtualServiceExport(page.Chunk)
		require.NoError(t, err)
		require.Len(t, states, 2)
		require.Equal(t, []byte{192, 0, 2, 2}, service.Reals.Members[0].Key.DestinationAddress)
		observed, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: name, Incarnation: ref.Incarnation})
		require.NoError(t, err)
		activation := observed.Page.VsState.HealthActivationId
		stream, err := client.OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{AssignmentId: []byte(name), ActivationId: activation})
		require.NoError(t, err)
		view := &pb.SubmitHealthViewRequest{Context: &pb.HealthContext{AssignmentId: []byte(name), ActivationId: activation, StreamId: stream.StreamId, Seq: 1, ConfigRevision: []byte("r1")}}
		for _, state := range states {
			last := state.Real.Key.DestinationAddress[3]
			require.Equal(t, new(last == 2), state.AdminEnabled)
			require.Equal(t, map[byte]uint32{1: 3, 2: 7}[last], state.ConfiguredWeight)
			now, err := objectshm.MonotonicMillis()
			require.NoError(t, err)
			view.Checks = append(view.Checks, &pb.CheckerEvidence{Vs: ref, Real: state.Real, CheckerId: []byte("http"), ProbeId: fmt.Appendf(nil, "%s-%d", name, last), ProbeStartedMs: now, ProbeCompletedMs: now, Success: new(last == 2)})
		}
		_, err = client.SubmitHealthView(ctx, view)
		require.NoError(t, err)
	}
	check := func(names ...string) *pb.AcceptedVersion {
		t.Helper()
		result, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "test"})
		require.NoError(t, err)
		require.True(t, result.Page.Complete)
		want := &pb.ModuleConfig{Name: "test", Metadata: new("shared"), Bindings: &pb.BindingList{}}
		for _, name := range names {
			want.Bindings.Members = append(want.Bindings.Members, refs[name])
		}
		body, err := pb.EncodeModuleConfigExport(want)
		require.NoError(t, err)
		require.Equal(t, body, result.Page.Chunk)
		return result.Page.Accepted
	}
	return inventoryGateway{ctx, config, client, dataplane, publish, read, health, check, refs}
}

// inventoryClient connects the route operator to a gateway with the supplied services.
func inventoryClient(t *testing.T, options ...gateway.GatewayOption) (pb.L3BServiceClient, string) {
	t.Helper()
	authority := tlscert.NewCA(t)
	server := gateway.DefaultConfig()
	configureInventoryAuth(t, authority, &server)
	address := startX509Gateway(t, authority, server, options...)
	connection, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
		RootCAs:      authority.Pool(),
		MinVersion:   tls.VersionTLS12,
		Certificates: []tls.Certificate{authority.IssueClient(t, "route-operator").Certificate},
	})))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	return pb.NewL3BServiceClient(connection), address
}

// Test_Gateway_L3BRegistrationGap verifies that a registry miss cannot erase ownership.
func Test_Gateway_L3BRegistrationGap(t *testing.T) {
	fixture := newInventoryGateway(t)
	fixture.publish("A1", "B1")
	require.NoError(t, deletionPass(fixture.ctx, fixture, fixture.client))
	fixture.publish()
	unregistered, _ := inventoryClient(t)
	require.Equal(t, codes.Unavailable, status.Code(deletionPass(fixture.ctx, fixture, unregistered)))
	require.NoError(t, deletionPass(fixture.ctx, fixture, fixture.client))
	_, err := fixture.client.GetService(fixture.ctx, &pb.GetServiceRequest{Name: "parent"})
	require.Equal(t, codes.NotFound, status.Code(err))
}

// configureInventoryAuth authorizes the route operator's client certificate.
func configureInventoryAuth(t *testing.T, ca *tlscert.CA, server *gateway.Config) {
	t.Helper()
	directory := t.TempDir()
	identities := filepath.Join(directory, "identities.yaml")
	permissions := filepath.Join(directory, "permissions.yaml")
	require.NoError(t, os.WriteFile(identities, []byte("identities:\n  - username: route-operator\n    groups: [operators]\n"), 0600))
	require.NoError(t, os.WriteFile(permissions, []byte("permissions:\n  groups:\n    - name: operators\n      permissions: [\"/*/*\"]\n"), 0600))
	text := "mode: enabled\nidentity_providers:\n  - type: file\n    path: " + identities + "\npermissions_path: " + permissions +
		"\nauthenticators:\n  - type: x509\n    config:\n      ca_sources:\n        - " + ca.BundleFile() + "\n"
	require.NoError(t, yaml.Unmarshal([]byte(text), &server.Auth))
}

func startX509Gateway(t *testing.T, ca *tlscert.CA, cfg gateway.Config, options ...gateway.GatewayOption) string {
	t.Helper()

	server := ca.IssueServer(t, "127.0.0.1")
	cfg.Server.TLS = &gateway.TLSConfig{
		KeyPairs: []xgrpc.KeyPairConfig{tlscert.FileKeyPair(t, server.CertFile, server.KeyFile)},
	}

	listener, err := net.Listen("tcp", "127.0.0.1:0")
	require.NoError(t, err)
	defaults := []gateway.GatewayOption{gateway.WithLog(zap.NewNop()), gateway.WithListener(listener)}
	gw, err := gateway.NewGateway(cfg, append(defaults, options...)...)
	require.NoError(t, err)
	t.Cleanup(func() { _ = gw.Close() })

	ctx, cancel := context.WithCancel(t.Context())
	var group errgroup.Group
	group.Go(func() error { return gw.Run(ctx) })
	t.Cleanup(func() {
		cancel()
		require.NoError(t, group.Wait())
	})

	return listener.Addr().String()
}

func healthPipeline(t *testing.T, dataplane *nativetest.Dataplane) {
	t.Helper()
	owner, err := agent.Attach(dataplane.Instance(), "topology", uint64(16*datasize.MB))
	require.NoError(t, err)
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	all := []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	sink, err := forwardshm.NewConfig(owner, "sink", []forwardshm.ForwardRule{{Target: "port0", Mode: forwardshm.ModeOut, Src4s: all, Dst4s: all}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{sink}, delivery))
	chain := cpconfig.ChainConfig{Name: "test", Modules: []cpconfig.ChainModuleConfig{{Type: "l3b", Name: "test"}, {Type: "forward", Name: "sink"}}}
	require.NoError(t, cpconfig.UpdateFunctions(owner.Instance, []cpconfig.FunctionConfig{{Name: "test", Chains: []cpconfig.FunctionChainConfig{{Chain: chain, Weight: 1}}}}, delivery))
	require.NoError(t, cpconfig.UpdatePipelines(owner.Instance, []cpconfig.PipelineConfig{{Name: "test", Functions: []string{"test"}}, {Name: "out"}}, delivery))
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "test", Weight: 1}}, Output: []cpconfig.DevicePipelineConfig{{Name: "out", Weight: 1}}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(owner.Instance, []*layout.CpDevice{device}, delivery))
}

type readmitClient struct {
	pb.L3BServiceClient
	before func(*pb.UpdateModuleConfigRequest)
}

func (m readmitClient) UpdateModuleConfig(ctx context.Context, request *pb.UpdateModuleConfigRequest, options ...grpc.CallOption) (*pb.UpdateModuleConfigResponse, error) {
	m.before(request)
	return m.L3BServiceClient.UpdateModuleConfig(ctx, request, options...)
}
