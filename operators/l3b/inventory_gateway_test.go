//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
	"gopkg.in/yaml.v3"

	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/json"
	"fmt"
	"net"
	"net/netip"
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
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
	acl "github.com/yanet-platform/yanet2/operators/acl"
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
	acl       pb.L3BServiceClient
	rules     string
	authority *tlscert.CA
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
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table", "l3b_ownership"},
	})
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	domain, err := objectshm.ClockDomain()
	require.NoError(t, err)
	settings := l3b.DefaultConfig()
	// Match the traffic VM's admission budget while a neighbouring ACL compiles.
	settings.Policy.AdmissionWaitMs = new(uint32(1000))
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
				{ID: "http", Retries: new(uint8(0)), MaxAgeMs: 45000, QuorumSource: dynamic && name == "B1"},
			},
		})
	}
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	module, err := l3b.NewL3BModule(settings, l3b.WithUpdateOptions(delivery))
	require.NoError(t, err)
	require.NoError(t, dataplane.UseAllocatorMapping(module.NativeAgent().Instance))
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, delivery))
	client, policy, address, authority := inventoryClients(t, gateway.WithService(module))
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
	rules := filepath.Join(directory, "rules.json")
	require.NoError(t, os.WriteFile(rules, []byte(`{"complete":true,"policies":[{"policyRef":{"source":"test","key":"allow"},"revision":"1","rules":[{"kind":"RULE_KIND_L2","actions":[{"kind":"ACTION_KIND_PASS"}]}]}]}`), 0600))
	var version uint64
	separate := false
	parentName := func(name string) string {
		if separate && name[0] == 'A' {
			return "parent-" + name
		}
		return "parent"
	}
	publish := func(names ...string) {
		t.Helper()
		version++
		var body strings.Builder
		fmt.Fprintf(&body, "version: %d\n", version)
		if len(names) == 0 {
			body.WriteString("parents: []\nservices: []\nbinding_order: {}\nmodules: {}\nvirtual_services: {}\n")
		} else {
			separate = separate || len(names) > 2
			var group, neighbours []string
			parents := []string{"{name: parent, policy_ref: {source: test, key: allow}}"}
			for _, name := range names {
				if name[0] == 'A' {
					group = append(group, name)
					if separate {
						parents = append(parents, fmt.Sprintf("{name: %s, policy_ref: {source: test, key: allow}}", parentName(name)))
					}
				} else {
					neighbours = append(neighbours, name)
				}
			}
			fmt.Fprintf(&body, `parents: [%s]
services:
  - {vip: 192.0.2.20, module: test, virtual_services: [%s]}
  - {vip: 192.0.2.21, module: test, virtual_services: [%s]}
binding_order: {test: [%s]}
modules: {test: {metadata: shared}}
virtual_services:
`, strings.Join(parents, ", "), strings.Join(group, ", "), strings.Join(neighbours, ", "), strings.Join(names, ", "))
			for _, name := range names {
				vip := 20
				weight, disabledWeight := "quorum_weight: 2", "quorum_weight: 0"
				if name[0] == 'B' {
					vip = 21
					if dynamic && name == "B1" {
						weight = "quorum_source: {assignment: B1, revision: r1, checker: http}"
						disabledWeight = weight
					}
				}
				fmt.Fprintf(&body, `  %s:
    parent: %s
    vip: 192.0.2.%d
    protocol: udp
    port: 80%c
    scheduler: hash
    source_base_ipv4: 10.0.0.1
    initial_session_slots: 64
    max_session_slots: 1024
    reals:
      - {address: 192.0.2.2, enabled: true, weight: 7, %s}
      - {address: 192.0.2.1, enabled: false, weight: 3, %s}
`, name, parentName(name), vip, name[1], weight, disabledWeight)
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
		require.Equal(t, []byte{192, 0, 2, 2}, service.Reals.GetMembers()[0].Key.DestinationAddress)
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
		want := &pb.ModuleConfig{Name: "test", Metadata: new("shared"), Services: &pb.ServiceList{}, Confirmed: &pb.BindingList{}}
		if len(names) > 0 {
			if separate {
				for _, name := range names {
					want.Services.Members = append(want.Services.Members, fixtureBinding(t, client, parentName(name)))
				}
			} else {
				want.Services = fixtureLinks(t, client)
			}
			if len(names) == 1 && names[0] == "B1" {
				want.ExcludedVips = [][]byte{{192, 0, 2, 20}}
			}
		}
		for _, name := range names {
			want.Confirmed.Members = append(want.Confirmed.Members, refs[name])
		}
		return checkAcceptedModule(t, client, want)
	}
	return inventoryGateway{ctx, config, client, dataplane, publish, read, health, check, refs, policy, rules, authority}
}

// inventoryClient connects the route operator to a gateway with the supplied services.
func inventoryClient(t *testing.T, options ...gateway.GatewayOption) (pb.L3BServiceClient, string) {
	t.Helper()
	c, _, address, _ := inventoryClients(t, options...)
	return c, address
}

func inventoryClients(t *testing.T, options ...gateway.GatewayOption) (pb.L3BServiceClient, pb.L3BServiceClient, string, *tlscert.CA) {
	t.Helper()
	authority := tlscert.NewCA(t)
	server := gateway.DefaultConfig()
	configureInventoryAuth(t, authority, &server)
	address := startX509Gateway(t, authority, server, options...)
	dial := func(owner string) pb.L3BServiceClient {
		connection, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{
			RootCAs:      authority.Pool(),
			MinVersion:   tls.VersionTLS12,
			Certificates: []tls.Certificate{authority.IssueClient(t, owner).Certificate},
		})))
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, connection.Close()) })
		return pb.NewL3BServiceClient(connection)
	}
	return dial("l3b-operator"), dial("acl-operator"), address, authority
}

// Test_Gateway_L3BRegistrationGap verifies that a registry miss cannot erase ownership.
func Test_Gateway_L3BRegistrationGap(t *testing.T) {
	fixture := newInventoryGateway(t)
	fixture.publish("A1", "B1")
	require.NoError(t, deletionPass(fixture.ctx, fixture, fixture.client))
	unregistered, _ := inventoryClient(t)
	client := &delayedOrder{L3BServiceClient: fixture.client, pauseName: "parent"}
	parentReads := 0
	client.onRead = func(_ context.Context, name string) {
		if name == "parent" {
			parentReads++
			// Lose registration after parent reconciliation, at the first VS lookup of its parent.
			if parentReads == 2 {
				client.L3BServiceClient = unregistered
			}
		}
	}
	require.Equal(t, codes.Unavailable, status.Code(deletionPass(fixture.ctx, fixture, client)))
	require.Equal(t, 2, parentReads)

	fixture.publish()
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
	require.NoError(t, os.WriteFile(identities, []byte("identities:\n  - username: l3b-operator\n    groups: [operators]\n  - username: acl-operator\n    groups: [operators]\n"), 0600))
	require.NoError(t, os.WriteFile(permissions, []byte("permissions:\n  groups:\n    - name: operators\n      permissions: [\"/controlplane.ynpb.v1.Gateway/ListServices\", \"/modules.unrdup.controlplane.unrduppb.v1.UnrdupService/*\"]\n"+`  users:
    - username: acl-operator
      permissions:
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetServiceStatus"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ApplyServicePolicy"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ListServices"
    - username: l3b-operator
      permissions:
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/PrepareCreate"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/CreateVirtualService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/UpdateVirtualService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/RetireVirtualService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/DeleteVirtualService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ListVirtualServices"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/CreateModuleConfig"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/UpdateModuleConfig"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ListModuleConfigs"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/UpdateRealServerState"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/UpdateRealServerWeight"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetVirtualService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ListSessions"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetModuleConfig"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ResizeVirtualServiceSessions"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/DeleteModuleConfig"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetVirtualServiceStatus"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetModuleConfigStatus"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/CreateService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/UpdateService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/DeleteService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/ListServices"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetService"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetServiceStatus"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/OpenHealthStream"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/SubmitHealthView"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/SubmitHealthDelta"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/HeartbeatHealth"
        - "/modules.l3b.controlplane.l3bpb.v2.L3bService/GetHealthOutcome"
`), 0600))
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
	sink, err := forwardshm.NewConfig(owner, "sink", []forwardshm.ForwardRule{{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port0", Mode: forwardshm.ModeOut, Src4s: all, Dst4s: all}})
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

func checkAcceptedModule(t *testing.T, client pb.L3BServiceClient, want *pb.ModuleConfig) *pb.AcceptedVersion {
	t.Helper()
	result, err := client.GetModuleConfig(t.Context(), &pb.GetModuleConfigRequest{Name: want.Name})
	require.NoError(t, err)
	require.True(t, result.Page.Complete)
	body, err := pb.EncodeModuleConfigExport(want)
	require.NoError(t, err)
	require.Equal(t, body, result.Page.Chunk)
	return result.Page.Accepted
}

func fixtureLinks(t *testing.T, c pb.L3BServiceClient) *pb.ServiceList {
	t.Helper()
	return &pb.ServiceList{Members: []*pb.ServiceBinding{fixtureBinding(t, c, "parent")}}
}

func fixtureBinding(t *testing.T, c pb.L3BServiceClient, name string) *pb.ServiceBinding {
	t.Helper()
	p, err := c.GetService(t.Context(), &pb.GetServiceRequest{Name: name})
	require.NoError(t, err)
	parent := &pb.ObjectRef{Name: name, Incarnation: p.Page.Accepted.Incarnation}
	r, err := c.ListVirtualServices(t.Context(), &pb.ListVirtualServicesRequest{Parent: parent})
	require.NoError(t, err)
	require.True(t, r.Page.Complete)
	return &pb.ServiceBinding{Service: parent, MembershipRevision: r.Page.MembershipRevision}
}

func (m inventoryGateway) runACL(t *testing.T) {
	t.Helper()
	ctx, cancel := context.WithCancel(m.ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(20 * time.Millisecond)
		defer ticker.Stop()
		for {
			_ = acl.Reconcile(ctx, m.acl, m.config.Services, m.rules)
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
			}
		}
	}()
	t.Cleanup(func() { cancel(); <-done })
}

func (m inventoryGateway) applyACL(t *testing.T) {
	t.Helper()
	require.NoError(t, acl.Reconcile(m.ctx, m.acl, m.config.Services, m.rules))
}

type lostPolicyReply struct {
	pb.L3BServiceClient
	request *pb.ApplyServicePolicyRequest
}

func (m *lostPolicyReply) ApplyServicePolicy(ctx context.Context, r *pb.ApplyServicePolicyRequest, opts ...grpc.CallOption) (*pb.ApplyServicePolicyResponse, error) {
	m.request = proto.CloneOf(r)
	if _, err := m.L3BServiceClient.ApplyServicePolicy(ctx, r, opts...); err != nil {
		return nil, err
	}
	return nil, status.Error(codes.Unavailable, "lost policy reply")
}

// Test_Gateway_L3BColdStart replays the same intent against a fresh dataplane.
func Test_Gateway_L3BColdStart(t *testing.T) {
	first := newInventoryGateway(t)
	first.publish("A1", "B1")
	first.config.Owner = 1
	require.NoError(t, runInventoryFixture(first.ctx, first.config, first.client))
	first.applyACL(t)
	original := first.check()

	next := newInventoryGateway(t)
	next.publish("A1", "B1")
	next.config.Owner = 1
	require.NoError(t, runInventoryFixture(next.ctx, next.config, next.client))
	current := next.check()
	require.NotEqual(t, original.Incarnation, current.Incarnation)
	require.NotEqual(t, first.read("A1").Accepted.Incarnation, next.read("A1").Accepted.Incarnation)
	parent, _, err := op.ReadParent(next.ctx, next.client, "parent")
	require.NoError(t, err)
	require.Empty(t, parent.PolicyToken)
	next.applyACL(t)
	parent, _, err = op.ReadParent(next.ctx, next.client, "parent")
	require.NoError(t, err)
	require.NotEmpty(t, parent.PolicyToken)

	next.config.Owner++
	require.NoError(t, runInventoryFixture(next.ctx, next.config, next.client))
	require.True(t, proto.Equal(current, next.check()))
}

func Test_Gateway_L3BPolicyRecovery(t *testing.T) {
	f := newInventoryGateway(t)
	f.config.Owner = 1
	f.publish("A1", "B1")
	require.NoError(t, runInventoryFixture(f.ctx, f.config, f.client))
	lost := &lostPolicyReply{L3BServiceClient: f.acl}
	require.NoError(t, acl.Reconcile(f.ctx, lost, f.config.Services, f.rules))
	require.NotNil(t, lost.request)
	accepted, version, err := op.ReadParent(f.ctx, f.client, "parent")
	require.NoError(t, err)
	require.NotEmpty(t, accepted.PolicyToken)
	require.NoError(t, os.Remove(f.config.Services+".acl"))
	f.applyACL(t)
	lock, _, result, err := op.PolicyIntent(f.config.Services)
	require.NoError(t, err)
	require.NoError(t, lock.Close())
	require.Equal(t, accepted.PolicyToken, result.Services["parent"].PolicyToken)
	require.NotEmpty(t, result.Services["parent"].Publication)
	_, err = f.client.ApplyServicePolicy(f.ctx, lost.request)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	update := &pb.UpdateServiceRequest{Name: "parent", ExpectedToken: version.Token, PolicyRef: accepted.PolicyRef}
	_, err = f.acl.UpdateService(f.ctx, update)
	require.Equal(t, codes.PermissionDenied, status.Code(err))
	replay, err := f.client.UpdateService(f.ctx, update)
	require.NoError(t, err)
	require.True(t, proto.Equal(version, replay.Accepted))
	unchanged, observed, err := op.ReadParent(f.ctx, f.client, "parent")
	require.NoError(t, err)
	require.True(t, proto.Equal(version, observed))
	require.True(t, proto.Equal(accepted, unchanged))
	for _, key := range []string{"other", "allow"} {
		r, err := f.client.UpdateService(f.ctx, &pb.UpdateServiceRequest{Name: "parent", ExpectedToken: version.Token, PolicyRef: &pb.PolicyRef{Source: "test", Key: key}})
		require.NoError(t, err)
		require.Equal(t, version.Incarnation, r.Accepted.Incarnation)
		require.NotEqual(t, version.Token, r.Accepted.Token)
		version = r.Accepted
		_, err = f.acl.ApplyServicePolicy(f.ctx, lost.request)
		require.Equal(t, codes.Aborted, status.Code(err))
		unbound, _, err := op.ReadParent(f.ctx, f.client, "parent")
		require.NoError(t, err)
		require.Nil(t, unbound.Policy)
		require.Empty(t, unbound.PolicyToken)
	}
	f.applyACL(t)
	reapplied, _, err := op.ReadParent(f.ctx, f.client, "parent")
	require.NoError(t, err)
	require.NotEmpty(t, reapplied.PolicyToken)
	require.NotEqual(t, accepted.PolicyToken, reapplied.PolicyToken)
}

func Test_Gateway_L3BPolicyReference(t *testing.T) {
	f := newInventoryGateway(t)
	f.config.Owner = 1
	f.publish("A1", "B1")
	require.NoError(t, runInventoryFixture(f.ctx, f.config, f.client))
	f.applyACL(t)
	active, owned, err := op.ReadParent(f.ctx, f.client, "parent")
	require.NoError(t, err)
	require.NotEmpty(t, active.PolicyToken)
	permit, err := f.client.PrepareCreate(f.ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: "external"})
	require.NoError(t, err)
	foreign, err := f.client.CreateService(f.ctx, &pb.CreateServiceRequest{Name: "external", Permit: permit.Permit, PolicyRef: active.PolicyRef})
	require.NoError(t, err)
	path := f.config.Services
	source, err := os.ReadFile(path + ".source")
	require.NoError(t, err)
	text := strings.Replace(string(source), "version: 1", "version: 2", 1)
	text = strings.Replace(text, "key: allow}}]", "key: other}}, {name: external, policy_ref: {source: test, key: other}}]", 1)
	require.NoError(t, os.WriteFile(path+".source", []byte(text), 0600))
	require.NoError(t, op.PublishServicesSnapshot(path, path+".source", 1, 2, sha256.Sum256([]byte(text))))
	f.config.Owner++
	require.ErrorIs(t, runInventoryFixture(f.ctx, f.config, f.client), op.ErrIncomplete)
	state, current, err := op.ReadParent(f.ctx, f.client, "parent")
	require.NoError(t, err)
	require.Equal(t, owned.Incarnation, current.Incarnation)
	require.NotEqual(t, owned.Token, current.Token)
	require.Equal(t, "other", state.PolicyRef.Key)
	require.Nil(t, state.Policy)
	require.Empty(t, state.PolicyToken)
	state, current, err = op.ReadParent(f.ctx, f.client, "external")
	require.NoError(t, err)
	require.True(t, proto.Equal(foreign.Accepted, current))
	require.True(t, proto.Equal(active.PolicyRef, state.PolicyRef))
}

func Test_Gateway_L3BPolicyOwner(t *testing.T) {
	f := newInventoryGateway(t)
	f.config.Owner = 1
	f.publish("A1", "B1")
	require.NoError(t, runInventoryFixture(f.ctx, f.config, f.client))
	cfg := &acl.Config{Gateway: f.config.Gateway, Services: f.config.Services, Rules: f.rules, Timeout: 2 * time.Second, Interval: time.Hour}
	for _, tls := range []*xgrpc.ClientTLSConfig{nil, {CAFile: f.authority.BundleFile()}} {
		cfg.Gateway.TLS = tls
		worker, err := acl.NewOperator(cfg)
		require.Error(t, err)
		require.Nil(t, worker)
	}
	cert := f.authority.IssueClient(t, "acl-operator")
	cfg.Gateway.TLS = &xgrpc.ClientTLSConfig{CAFile: f.authority.BundleFile(), KeyPairs: []xgrpc.KeyPairConfig{tlscert.FileKeyPair(t, cert.CertFile, cert.KeyFile)}}
	first, err := acl.NewOperator(cfg)
	require.NoError(t, err)
	defer first.Close()
	second, err := acl.NewOperator(cfg)
	require.NoError(t, err)
	defer second.Close()
	run := func(worker operator.Runnable, revision string) func() {
		t.Helper()
		ctx, cancel := context.WithCancel(f.ctx)
		done := make(chan error, 1)
		go func() { done <- worker.Run(ctx) }()
		t.Cleanup(cancel)
		require.Eventually(t, func() bool {
			state, _, err := op.ReadParent(f.ctx, f.client, "parent")
			return err == nil && state.Policy.GetRevision() == revision
		}, 5*time.Second, 10*time.Millisecond)
		return func() { cancel(); require.NoError(t, <-done) }
	}
	stop := run(first, "1")
	require.NoError(t, os.WriteFile(f.rules, []byte(`{"complete":true,"policies":[]}`), 0600))
	ctx, cancel := context.WithTimeout(f.ctx, time.Second)
	defer cancel()
	require.ErrorIs(t, second.Run(ctx), unix.EWOULDBLOCK)
	state, _, err := op.ReadParent(f.ctx, f.client, "parent")
	require.NoError(t, err)
	require.Equal(t, "1", state.Policy.Revision)
	stop()
	run(second, "missing:1")()
}

func Test_Gateway_L3BPolicySave(t *testing.T) {
	f := newInventoryGateway(t)
	f.config.Owner = 1
	f.publish("A1", "B1")
	require.NoError(t, runInventoryFixture(f.ctx, f.config, f.client))
	f.applyACL(t)
	path := f.config.Services
	lock, _, pending, err := op.PolicyIntent(path)
	require.NoError(t, err)
	evidence := pending.Services["parent"]
	require.NotEmpty(t, evidence.Publication)
	evidence.Publication = nil
	pending.Services["parent"] = evidence
	require.NoError(t, pending.Save(f.ctx, path, true))
	require.NoError(t, lock.Close())
	var readers []*os.File
	for range 2 {
		file, err := op.LockIntent(path)
		require.NoError(t, err)
		defer file.Close()
		require.NoError(t, unix.FcntlFlock(file.Fd(), unix.F_OFD_SETLK, &unix.Flock_t{Type: unix.F_RDLCK, Start: 1, Len: 1}))
		readers = append(readers, file)
	}
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	save := func(ctx context.Context) chan error {
		done := make(chan error, 1)
		go func() { done <- acl.Reconcile(ctx, f.acl, path, f.rules) }()
		require.Eventually(t, func() bool {
			probe := unix.Flock_t{Type: unix.F_RDLCK, Start: 2, Len: 1}
			return unix.FcntlFlock(readers[1].Fd(), unix.F_OFD_GETLK, &probe) == nil && probe.Type == unix.F_WRLCK
		}, time.Second, time.Millisecond)
		return done
	}
	done := save(ctx)
	cancel()
	require.ErrorIs(t, <-done, context.Canceled)
	done = save(f.ctx)
	require.NoError(t, readers[0].Close())
	select {
	case err := <-done:
		t.Fatalf("evidence save passed the remaining reader: %v", err)
	default:
	}
	require.NoError(t, readers[1].Close())
	require.NoError(t, <-done)
	lock, _, confirmed, err := op.PolicyIntent(path)
	require.NoError(t, err)
	require.NoError(t, lock.Close())
	require.NotEmpty(t, confirmed.Services["parent"].Publication)
}

func Test_Gateway_L3BPolicyRevocation(t *testing.T) {
	f := newInventoryGateway(t)
	path := f.config.Services
	f.config.Owner = 1
	f.publish("A1", "B1")
	require.NoError(t, runInventoryFixture(f.ctx, f.config, f.client))
	f.applyACL(t)
	reader, err := op.LockIntent(path)
	require.NoError(t, err)
	defer reader.Close()
	require.NoError(t, unix.FcntlFlock(reader.Fd(), unix.F_OFD_SETLK, &unix.Flock_t{Type: unix.F_RDLCK, Start: 1, Len: 1}))
	require.NoError(t, os.WriteFile(f.rules, []byte(`{"complete":true,"policies":[]}`), 0600))
	done := make(chan error, 1)
	attempt, stop := context.WithTimeout(f.ctx, 4*time.Second)
	defer stop()
	go func() { done <- acl.Reconcile(attempt, f.acl, path, f.rules) }()
	require.Eventually(t, func() bool {
		probe := unix.Flock_t{Type: unix.F_RDLCK, Start: 2, Len: 1}
		return unix.FcntlFlock(reader.Fd(), unix.F_OFD_GETLK, &probe) == nil && probe.Type == unix.F_WRLCK
	}, time.Second, time.Millisecond)
	select {
	case err := <-done:
		t.Fatalf("revocation stopped before the configured deadline: %v", err)
	case <-time.After(1100 * time.Millisecond):
	}
	old, _, err := op.ReadParent(f.ctx, f.client, "parent")
	require.NoError(t, err)
	require.Equal(t, "1", old.Policy.Revision)
	require.NoError(t, reader.Close())
	require.NoError(t, <-done)
	denied, _, err := op.ReadParent(f.ctx, f.client, "parent")
	require.NoError(t, err)
	require.True(t, denied.Policy.Protective())
}

func Test_Gateway_L3BPolicyEvidenceBudget(t *testing.T) {
	f := newInventoryGateway(t)
	f.config.Owner = 1
	path := f.config.Services
	f.publish("A1", "B1")
	require.NoError(t, runInventoryFixture(f.ctx, f.config, f.client))
	f.applyACL(t)
	var body strings.Builder
	body.WriteString("version: 2\nparents:\n  - {name: parent, policy_ref: {source: test, key: allow}}\n")
	for idx := range 2800 {
		fmt.Fprintf(&body, "  - {name: z%d, policy_ref: {source: test, key: repeated}}\n", idx)
	}
	body.WriteString("services: []\nbinding_order: {}\nmodules: {}\nvirtual_services: {}\n")
	data := []byte(body.String())
	require.NoError(t, os.WriteFile(path+".source", data, 0600))
	require.NoError(t, op.PublishServicesSnapshot(path, path+".source", 1, 2, sha256.Sum256(data)))
	rules := fmt.Sprintf(`{"complete":true,"policies":[{"policyRef":{"source":"test","key":"repeated"},"revision":"%s","denyAll":true}]}`, strings.Repeat("<", 255))
	require.NoError(t, os.WriteFile(f.rules, []byte(rules), 0600))
	// Keep the fixture timeout without splitting it among 2,801 parents.
	ctx, cancel := context.WithCancel(t.Context())
	stop := context.AfterFunc(f.ctx, cancel)
	defer stop()
	defer cancel()
	client := &delayedOrder{L3BServiceClient: f.acl, pauseName: "z0", onRead: func(context.Context, string) { cancel() }}
	require.ErrorIs(t, acl.Reconcile(ctx, client, path, f.rules), context.Canceled)
	state, _, err := op.ReadParent(f.ctx, f.client, "parent")
	require.NoError(t, err)
	require.True(t, state.Policy.Protective())
	lock, _, results, err := op.PolicyIntent(path)
	require.NoError(t, err)
	defer lock.Close()
	require.Empty(t, results.Services)
	raw, err := os.ReadFile(path + ".acl")
	require.NoError(t, err)
	var durable op.PolicyResults
	require.NoError(t, json.Unmarshal(raw, &durable))
	require.EqualValues(t, 2, durable.Version)
	require.Equal(t, sha256.Sum256(data), durable.Digest)
	require.Equal(t, map[string]op.PolicyResult{}, durable.Services)
}

type secondPolicyMismatch struct {
	pb.L3BServiceClient
	pending  bool
	renewing bool
	checked  []string
}

func (m *secondPolicyMismatch) GetServiceStatus(ctx context.Context, req *pb.GetServiceStatusRequest, opts ...grpc.CallOption) (*pb.GetServiceStatusResponse, error) {
	result, err := m.L3BServiceClient.GetServiceStatus(ctx, req, opts...)
	if err == nil && m.pending && len(req.Cursor) == 0 {
		m.pending = false
		result.Page.TargetPublication = []byte("next")
		result.Page.Adoption = pb.Adoption_ADOPTION_PENDING
		for _, worker := range result.Page.Workers {
			worker.Adoption = pb.Adoption_ADOPTION_PENDING
			worker.Publication = nil
		}
	}
	if err == nil && m.renewing && len(req.Cursor) == 0 {
		m.checked = append(m.checked, req.Name)
		if req.Name == "parent-A2" {
			result.Page.PolicyPublication = []byte("different")
		}
	}
	return result, err
}

func Test_Gateway_L3BSiblingRenewDuringReadmission(t *testing.T) {
	checkSiblingRenew(t, false)
}

func Test_Gateway_L3BSiblingRenewDuringCompaction(t *testing.T) {
	checkSiblingRenew(t, true)
}

func checkSiblingRenew(t *testing.T, compact bool) {
	t.Helper()
	f := newInventoryGateway(t)
	f.config.Owner = 1
	f.publish("A1", "A2", "B1")
	entered, resume := make(chan struct{}), make(chan struct{})
	defer close(resume)
	pause := false
	client := readmitClient{L3BServiceClient: f.client, before: func(request *pb.UpdateModuleConfigRequest) {
		if pause && compact == (len(request.CompactExcludedVips) != 0) {
			close(entered)
			select {
			case <-resume:
			case <-f.ctx.Done():
			}
		}
	}}
	process := op.NewProcess(f.config, client)
	release, err := process.Claim()
	require.NoError(t, err)
	defer release()
	require.NoError(t, process.ReconcileOnce(f.ctx))
	if compact {
		before := f.check()
		_, err := f.client.UpdateModuleConfig(f.ctx, &pb.UpdateModuleConfigRequest{
			Config: &pb.ModuleConfig{Name: "test", Metadata: new("shared"), Services: &pb.ServiceList{},
				ExcludedVips: [][]byte{{192, 0, 2, 99}}},
			ExpectedToken: before.Token,
		})
		require.NoError(t, err)
	}
	f.applyACL(t)
	healthPipeline(t, f.dataplane)
	f.health("A1")
	f.health("A2")
	f.health("B1")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: f.config.Socket, Net: "unix"})
	require.NoError(t, err)
	defer listener.Close()
	const prefix = "192.0.2.20/32"
	controller := op.NewRouteController(prefix)
	loop := process.NewVIPLoop(netip.MustParseAddr("192.0.2.20"), "test", controller)
	cycle := func(action string) error {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- loop.Cycle(f.ctx) }()
		require.NoError(t, listener.SetDeadline(time.Now().Add(2*f.config.Timeout)))
		connection, err := listener.Accept()
		require.NoError(t, err)
		defer connection.Close()
		require.NoError(t, connection.SetDeadline(time.Now().Add(f.config.Timeout)))
		var command op.RouteCommand
		require.NoError(t, json.NewDecoder(connection).Decode(&command))
		require.Equal(t, prefix, command.VIP)
		require.Equal(t, action, command.Action)
		if action == "withdraw" {
			require.NoError(t, json.NewEncoder(connection).Encode(command.WithdrawalID))
		}
		require.NoError(t, connection.Close())
		return <-done
	}
	require.NoError(t, cycle("withdraw"))
	require.NoError(t, cycle("announce"))
	require.Positive(t, controller.LeaseUntil())
	other := process.NewVIPLoop(netip.MustParseAddr("192.0.2.21"), "test", op.NewRouteController("192.0.2.21/32"))
	first := make(chan error, 1)
	go func() { first <- other.Cycle(f.ctx) }()
	conn, err := listener.Accept()
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(f.config.Timeout)))
	var command op.RouteCommand
	require.NoError(t, json.NewDecoder(conn).Decode(&command))
	require.Equal(t, "withdraw", command.Action)
	require.NoError(t, json.NewEncoder(conn).Encode(command.WithdrawalID))
	require.NoError(t, conn.Close())
	require.NoError(t, <-first)
	pause = true
	ctx, cancel := context.WithCancel(f.ctx)
	defer cancel()
	go func() {
		if compact {
			first <- process.ReconcileOnce(ctx)
		} else {
			first <- other.Cycle(ctx)
		}
	}()
	select {
	case <-entered:
	case err := <-first:
		t.Fatalf("no module update: %v", err)
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
	require.NoError(t, cycle("renew"))
	cancel()
	select {
	case resume <- struct{}{}:
	case <-f.ctx.Done():
		t.Fatal(f.ctx.Err())
	}
	<-first
}

func Test_Gateway_L3BSecondPolicyWithdrawal(t *testing.T) {
	f := newInventoryGateway(t)
	f.config.Owner = 1
	f.publish("A1", "A2", "B1")
	client := &secondPolicyMismatch{L3BServiceClient: f.client}
	process := op.NewProcess(f.config, client)
	release, err := process.Claim()
	require.NoError(t, err)
	defer release()
	require.NoError(t, process.ReconcileOnce(f.ctx))
	f.applyACL(t)
	healthPipeline(t, f.dataplane)
	f.health("A1")
	f.health("A2")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: f.config.Socket, Net: "unix"})
	require.NoError(t, err)
	defer listener.Close()
	const prefix = "192.0.2.20/32"
	controller := op.NewRouteController(prefix)
	loop := process.NewVIPLoop(netip.MustParseAddr("192.0.2.20"), "test", controller)
	cycle := func(action string) error {
		t.Helper()
		done := make(chan error, 1)
		go func() { done <- loop.Cycle(f.ctx) }()
		require.NoError(t, listener.SetDeadline(time.Now().Add(2*f.config.Timeout)))
		connection, err := listener.Accept()
		require.NoError(t, err)
		defer connection.Close()
		require.NoError(t, connection.SetDeadline(time.Now().Add(f.config.Timeout)))
		var command op.RouteCommand
		require.NoError(t, json.NewDecoder(connection).Decode(&command))
		require.Equal(t, prefix, command.VIP)
		require.Equal(t, action, command.Action)
		if action == "withdraw" {
			require.NoError(t, json.NewEncoder(connection).Encode(command.WithdrawalID))
		}
		require.NoError(t, connection.Close())
		return <-done
	}
	require.NoError(t, cycle("withdraw"))
	require.NoError(t, cycle("announce"))
	require.Positive(t, controller.LeaseUntil())
	client.pending = true
	require.NoError(t, cycle("renew"))
	require.False(t, client.pending)
	client.renewing = true
	require.ErrorIs(t, cycle("withdraw"), op.ErrIncomplete)
	require.Equal(t, []string{"parent-A1", "parent-A2"}, client.checked)
	require.Zero(t, controller.LeaseUntil())
}

func Test_Gateway_L3BEmptyInventoryRetiresBeforeDelete(t *testing.T) {
	f := newInventoryGateway(t)
	f.config.Owner = 1
	f.publish("A1", "B1")
	require.NoError(t, runInventoryFixture(f.ctx, f.config, f.client))
	healthPipeline(t, f.dataplane)
	f.publish()
	f.config.Owner++
	err := runInventoryFixture(f.ctx, f.config, f.client)
	require.Equal(t, codes.FailedPrecondition, status.Code(err), "%v", err)
	for _, name := range []string{"A1", "B1"} {
		vs, _, _, err := pb.DecodeVirtualServiceExport(f.read(name).Chunk)
		require.NoError(t, err)
		require.True(t, vs.Retiring)
	}
	_, err = f.client.GetModuleConfig(f.ctx, &pb.GetModuleConfigRequest{Name: "test"})
	require.NoError(t, err)
}

func Test_Gateway_L3BExcludePending(t *testing.T) {
	for _, pending := range []string{"target", "sibling port", "sibling port/admission"} {
		t.Run(pending, func(t *testing.T) {
			f := newInventoryGateway(t)
			f.config.Owner = 1
			f.publish("A1", "B1")
			path := f.config.Services
			source := path + ".source"
			data, err := os.ReadFile(source)
			require.NoError(t, err)
			text := strings.Replace(string(data), "version: 1", "version: 2", 1)
			text = strings.Replace(text, "port: 801", "port: 80", 1)
			text = strings.Replace(text, "port: 801", "port: 443", 1)
			data = []byte(text)
			require.NoError(t, os.WriteFile(source, data, 0600))
			require.NoError(t, op.PublishServicesSnapshot(path, source, 1, 2, sha256.Sum256(data)))
			require.NoError(t, runInventoryFixture(f.ctx, f.config, f.client))
			f.applyACL(t)
			f.health("A1")
			f.health("B1")
			target := netip.MustParseAddr("192.0.2.20")
			before := f.check()
			links := fixtureLinks(t, f.client)
			config := &pb.ModuleConfig{Name: "test", Metadata: new("shared"), Services: links}
			if pending == "target" {
				config.ExcludedVips = [][]byte{target.AsSlice()}
			}
			bound, err := f.client.UpdateModuleConfig(f.ctx, &pb.UpdateModuleConfigRequest{Config: config, ExpectedToken: before.Token})
			require.NoError(t, err)
			healthPipeline(t, f.dataplane)
			module := &pb.ObjectRef{Name: "test", Incarnation: before.Incarnation}
			exclude := func(vip netip.Addr) *pb.AcceptedVersion {
				t.Helper()
				version, err := op.ExcludeVIPOnce(f.ctx, f.client, module, vip, func() bool { return true })
				require.NoError(t, err)
				return version
			}
			child, _, _, err := pb.DecodeVirtualServiceExport(f.read("B1").Chunk)
			require.NoError(t, err)
			require.EqualValues(t, 443, child.Key.GetPort())
			child.Name, child.Key.Port = "B2", new(uint32(80))
			if pending == "target" {
				target = netip.MustParseAddr("192.0.2.22")
				child.Key.Vip = target.AsSlice()
			}
			permit, err := f.client.PrepareCreate(f.ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_VIRTUAL_SERVICE.Enum(), Name: child.Name})
			require.NoError(t, err)
			_, err = f.client.CreateVirtualService(f.ctx, &pb.CreateVirtualServiceRequest{Vs: child, InitialSessionSlots: new(uint32(64)), Permit: permit.Permit})
			require.NoError(t, err)
			_, err = f.client.UpdateModuleConfig(f.ctx, &pb.UpdateModuleConfigRequest{Config: config, ExpectedToken: bound.Accepted.Token})
			require.Equal(t, codes.Aborted, status.Code(err))
			after := exclude(target)
			require.NotEqual(t, bound.Accepted.Token, after.Token)
			require.True(t, proto.Equal(after, exclude(target)))
			config.Services = fixtureLinks(t, f.client)
			_, err = f.client.UpdateModuleConfig(f.ctx, &pb.UpdateModuleConfigRequest{Config: config, ExpectedToken: after.Token})
			require.Equal(t, codes.FailedPrecondition, status.Code(err))
			config.ExcludedVips = append(config.ExcludedVips, target.AsSlice())
			config.Confirmed = &pb.BindingList{Members: []*pb.ObjectRef{f.refs["B1"]}}
			require.True(t, proto.Equal(after, checkAcceptedModule(t, f.client, config)))
			intent := proto.CloneOf(config)
			intent.Confirmed = nil
			replayed, err := f.client.UpdateModuleConfig(f.ctx, &pb.UpdateModuleConfigRequest{Config: intent, ExpectedToken: after.Token})
			require.NoError(t, err)
			require.True(t, proto.Equal(after, replayed.Accepted))
			require.True(t, proto.Equal(after, checkAcceptedModule(t, f.client, config)))
			if pending == "sibling port/admission" {
				row := op.VIPService{VIP: netip.MustParseAddr("192.0.2.21"), Module: "test", VirtualServices: []string{"B1", "B2"}, BindingOrder: []string{"A1", "B1", "B2"}}
				identity := op.BindingIdentity{Module: fmt.Sprintf("%x", module.Incarnation)}
				policy := op.QuorumPolicy{Weights: map[string]map[string]uint64{}}
				for _, name := range row.VirtualServices {
					page := f.read(name)
					id := fmt.Sprintf("%x", page.Accepted.Incarnation)
					_, _, states, err := pb.DecodeVirtualServiceExport(page.Chunk)
					require.NoError(t, err)
					token := page.Accepted.Token
					if name == "B2" {
						enabled, err := f.client.UpdateRealServerState(f.ctx, &pb.UpdateRealServerStateRequest{
							Name: name, ExpectedToken: token, Targets: []*pb.SetState{{Real: states[0].Real, Enabled: new(true)}},
						})
						require.NoError(t, err)
						token = enabled.Accepted.Token
					}
					identity.PinService(name, id, token)
					policy.Weights[id] = map[string]uint64{}
					for _, real := range states {
						policy.Weights[id][fmt.Sprintf("%x", real.Real.Incarnation)] = 1
					}
				}
				clock := func() uint64 {
					now, err := objectshm.MonotonicMillis()
					require.NoError(t, err)
					return now
				}
				check := func(target op.ServingTarget, _ map[string]bool, _ []byte) error {
					status, err := f.client.GetServiceStatus(f.ctx, &pb.GetServiceStatusRequest{Name: "parent"})
					require.NoError(t, err)
					require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, status.Page.Adoption)
					require.Equal(t, target.Publication, status.Page.TargetPublication)
					require.NotEmpty(t, status.Page.PolicyToken)
					return nil
				}
				admit := func() error {
					_, err := op.ReadmitVIPOnce(f.ctx, f.client, row, identity, &op.Quorum{}, policy, clock, func() bool { return true }, check)
					return err
				}
				require.Error(t, admit())
				require.True(t, proto.Equal(after, checkAcceptedModule(t, f.client, config)))
				publicationHealth(t, f, "B2")(0)
				require.NoError(t, admit())
				config.Confirmed.Members = append(config.Confirmed.Members, f.refs["B2"])
				require.NotEqual(t, after.Token, checkAcceptedModule(t, f.client, config).Token)
				return
			}
			read, err := f.client.GetModuleConfig(f.ctx, &pb.GetModuleConfigRequest{Name: "test"})
			require.NoError(t, err)
			body, err := pb.EncodeModuleConfigExport(config)
			require.NoError(t, err)
			require.Equal(t, body, read.Page.Chunk)
			if pending == "sibling port" {
				generation, err := f.dataplane.Instance().Pin()
				require.NoError(t, err)
				defer generation.Release()
				module := generation.LookupModule("l3b", "test")
				link := module.Objects.Get()
				original := link.Name
				defer func() { link.Name = original }()
				clear(link.Name[:])
				_, err = f.client.GetModuleConfig(f.ctx, &pb.GetModuleConfigRequest{Name: "test"})
				require.Equal(t, codes.Unavailable, status.Code(err))
			}
		})
	}
}

func Test_Gateway_L3BExcludeRetiringVIPs(t *testing.T) {
	vips := map[string]netip.Addr{"A1": netip.MustParseAddr("192.0.2.20"), "B1": netip.MustParseAddr("192.0.2.21")}
	for _, order := range [][2]string{{"A1", "B1"}, {"B1", "A1"}} {
		t.Run(order[0]+" first", func(t *testing.T) {
			f := newInventoryGateway(t)
			f.config.Owner = 1
			f.publish("A1", "B1")
			require.NoError(t, runInventoryFixture(f.ctx, f.config, f.client))
			f.health("A1")
			f.health("B1")
			before := f.check()
			_, err := f.client.UpdateModuleConfig(f.ctx, &pb.UpdateModuleConfigRequest{
				Config: &pb.ModuleConfig{Name: "test", Metadata: new("shared"), Services: fixtureLinks(t, f.client)}, ExpectedToken: before.Token,
			})
			require.NoError(t, err)
			healthPipeline(t, f.dataplane)
			f.check("A1", "B1")
			for _, name := range order {
				_, err := f.client.RetireVirtualService(f.ctx, &pb.RetireVirtualServiceRequest{Name: name, ExpectedToken: f.read(name).Accepted.Token})
				require.NoError(t, err)
			}
			module := &pb.ObjectRef{Name: "test", Incarnation: before.Incarnation}
			exclude := func(name string) *pb.AcceptedVersion {
				t.Helper()
				version, err := op.ExcludeVIPOnce(f.ctx, f.client, module, vips[name], func() bool { return true })
				require.NoError(t, err)
				return version
			}
			after := exclude(order[0])
			want := &pb.ModuleConfig{Name: "test", Metadata: new("shared"), Services: &pb.ServiceList{}, Confirmed: &pb.BindingList{},
				ExcludedVips: [][]byte{vips["A1"].AsSlice(), vips["B1"].AsSlice()}}
			require.True(t, proto.Equal(after, checkAcceptedModule(t, f.client, want)))
			require.True(t, proto.Equal(after, exclude(order[1])))
		})
	}
}

func Test_Gateway_L3BExcludeRetiringSibling(t *testing.T) {
	f := newInventoryGateway(t)
	f.config.Owner = 1
	f.publish("A1", "B1", "B2")
	require.NoError(t, runInventoryFixture(f.ctx, f.config, f.client))
	for _, name := range []string{"A1", "B1", "B2"} {
		f.health(name)
	}
	before := f.check()
	links := fixtureLinks(t, f.client)
	links = &pb.ServiceList{Members: append([]*pb.ServiceBinding{fixtureBinding(t, f.client, "parent-A1")}, links.GetMembers()...)}
	_, err := f.client.UpdateModuleConfig(f.ctx, &pb.UpdateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Metadata: new("shared"), Services: links}, ExpectedToken: before.Token,
	})
	require.NoError(t, err)
	healthPipeline(t, f.dataplane)
	_, err = f.client.RetireVirtualService(f.ctx, &pb.RetireVirtualServiceRequest{Name: "B1", ExpectedToken: f.read("B1").Accepted.Token})
	require.NoError(t, err)
	module := &pb.ObjectRef{Name: "test", Incarnation: before.Incarnation}
	after, err := op.ExcludeVIPOnce(f.ctx, f.client, module, netip.MustParseAddr("192.0.2.20"), func() bool { return true })
	require.NoError(t, err)
	want := &pb.ModuleConfig{Name: "test", Metadata: new("shared"), Services: fixtureLinks(t, f.client),
		Confirmed: &pb.BindingList{Members: []*pb.ObjectRef{f.refs["B2"]}}, ExcludedVips: [][]byte{{192, 0, 2, 20}}}
	require.True(t, proto.Equal(after, checkAcceptedModule(t, f.client, want)))
}

func Test_Gateway_L3BCompactVIP(t *testing.T) {
	f := newInventoryGateway(t)
	pass := func() {
		t.Helper()
		f.config.Owner++
		require.NoError(t, runInventoryFixture(f.ctx, f.config, f.client))
	}
	f.publish("A1", "B1")
	pass()
	f.health("A1")
	f.health("B1")
	module := f.check()
	_, err := f.client.UpdateModuleConfig(f.ctx, &pb.UpdateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Metadata: new("shared"), Services: fixtureLinks(t, f.client)}, ExpectedToken: module.Token,
	})
	require.NoError(t, err)
	healthPipeline(t, f.dataplane)
	path := f.config.Services
	original, err := os.ReadFile(path + ".source")
	require.NoError(t, err)
	prefix, _, ok := strings.Cut(string(original), "  A1:\n")
	require.True(t, ok)
	_, suffix, ok := strings.Cut(string(original), "  B1:\n")
	require.True(t, ok)
	body := []byte(strings.NewReplacer(
		"version: 1", "version: 2",
		"  - {vip: 192.0.2.20, module: test, virtual_services: [A1]}\n", "",
		"test: [A1, B1]", "test: [B1]",
	).Replace(prefix) + "  B1:\n" + suffix)
	require.NoError(t, os.WriteFile(path+".source", body, 0600))
	require.NoError(t, op.PublishServicesSnapshot(path, path+".source", 1, 2, sha256.Sum256(body)))
	_, err = f.client.RetireVirtualService(f.ctx, &pb.RetireVirtualServiceRequest{Name: "A1", ExpectedToken: f.read("A1").Accepted.Token})
	require.NoError(t, err)
	links := fixtureLinks(t, f.client)
	pass()
	_, err = f.client.GetVirtualService(f.ctx, &pb.GetVirtualServiceRequest{Name: "A1"})
	require.Equal(t, codes.NotFound, status.Code(err))
	want := &pb.ModuleConfig{Name: "test", Metadata: new("shared"), Services: links,
		Confirmed: &pb.BindingList{Members: []*pb.ObjectRef{f.refs["B1"]}}, ExcludedVips: [][]byte{{192, 0, 2, 20}}}
	checkAcceptedModule(t, f.client, want)
	pass()
	want.ExcludedVips = nil
	compacted := checkAcceptedModule(t, f.client, want)
	retry, err := op.ExcludeVIPOnce(f.ctx, f.client, &pb.ObjectRef{Name: "test", Incarnation: compacted.Incarnation}, netip.MustParseAddr("192.0.2.20"), func() bool { return true })
	require.NoError(t, err)
	require.True(t, proto.Equal(compacted, retry))
	checkAcceptedModule(t, f.client, want)
}

func Test_Gateway_L3BPolicyProgress(t *testing.T) {
	f := newInventoryGateway(t)
	f.config.Owner = 1
	f.publish("A1", "B1")
	path := f.config.Services
	body := []byte("version: 2\nparents: [{name: extra, policy_ref: {source: test, key: allow}}, {name: parent, policy_ref: {source: test, key: allow}}]\nservices: []\nbinding_order: {}\nmodules: {}\nvirtual_services: {}\n")
	require.NoError(t, os.WriteFile(path+".source", body, 0600))
	require.NoError(t, op.PublishServicesSnapshot(path, path+".source", 1, 2, sha256.Sum256(body)))
	require.NoError(t, runInventoryFixture(f.ctx, f.config, f.client))
	require.ErrorIs(t, acl.Reconcile(op.WithExportBudget(f.ctx, 1), f.acl, path, f.rules), op.ErrIncomplete)
	client := &delayedOrder{L3BServiceClient: f.acl, onRead: func(ctx context.Context, _ string) { <-ctx.Done() }}
	ctx, cancel := context.WithTimeout(f.ctx, 2*time.Second)
	defer cancel()
	require.ErrorIs(t, acl.Reconcile(ctx, client, path, f.rules), context.DeadlineExceeded)
	lock, _, result, err := op.PolicyIntent(path)
	require.NoError(t, err)
	require.NoError(t, lock.Close())
	require.Empty(t, result.Services["extra"].PolicyToken)
	require.NotEmpty(t, result.Services["parent"].Publication)

	// An interrupted write gets a longer retry even across a writer restart.
	client.onRead = func(ctx context.Context, _ string) {
		deadline, ok := ctx.Deadline()
		require.True(t, ok)
		if time.Until(deadline) < 1200*time.Millisecond {
			<-ctx.Done()
		}
	}
	for range 2 {
		attempt, stop := context.WithTimeout(f.ctx, 2*time.Second)
		err = acl.Reconcile(attempt, client, path, f.rules)
		stop()
		if err == nil {
			break
		}
		require.ErrorIs(t, err, context.DeadlineExceeded)
	}
	require.NoError(t, err)
	check, _, confirmed, err := op.PolicyIntent(path)
	require.NoError(t, err)
	require.NoError(t, check.Close())
	for _, name := range []string{"parent", "extra"} {
		require.NotEmpty(t, confirmed.Services[name].Publication)
	}
	client.onRead = func(ctx context.Context, _ string) { <-ctx.Done() }
	timeout := func() *op.PolicyResults {
		t.Helper()
		attempt, stop := context.WithTimeout(f.ctx, time.Second)
		defer stop()
		require.ErrorIs(t, acl.Reconcile(attempt, client, path, f.rules), context.DeadlineExceeded)
		check, _, failed, err := op.PolicyIntent(path)
		require.NoError(t, err)
		require.NoError(t, check.Close())
		return failed
	}
	unchanged := timeout()
	require.Equal(t, confirmed.Services["extra"], unchanged.Services["extra"])
	f.applyACL(t)
	require.NoError(t, os.WriteFile(f.rules, []byte(`{"complete":true,"policies":[{"policyRef":{"source":"test","key":"allow"},"revision":"2","denyAll":true}]}`), 0600))
	failed := timeout()
	require.Equal(t, "2", failed.Services["extra"].Revision)
	require.Empty(t, failed.Services["extra"].Publication)
	require.NotEmpty(t, failed.Services["parent"].Publication)

	f.applyACL(t)
	client.onRead = nil
	client.readError = status.Error(codes.DeadlineExceeded, "remote deadline")
	require.Error(t, acl.Reconcile(f.ctx, client, path, f.rules))
	check, _, pending, err := op.PolicyIntent(path)
	require.NoError(t, err)
	require.NoError(t, check.Close())
	require.True(t, pending.Retry)
	require.Zero(t, pending.First)

	f.applyACL(t)
	require.NoError(t, os.WriteFile(f.rules, []byte(`{"complete":true,"policies":[{"policyRef":{"source":"test","key":"allow"},"revision":"3","denyAll":true}]}`), 0600))
	lost := &lostPolicyReply{L3BServiceClient: f.acl}
	client.L3BServiceClient = lost
	client.readError = nil
	client.onRead = func(_ context.Context, name string) {
		if lost.request.GetService().GetName() == name {
			client.readError = status.Error(codes.DeadlineExceeded, "remote readback deadline")
		}
	}
	require.Error(t, acl.Reconcile(f.ctx, client, path, f.rules))
	require.Error(t, client.readError)
	check, _, pending, err = op.PolicyIntent(path)
	require.NoError(t, err)
	require.NoError(t, check.Close())
	require.True(t, pending.Retry)
	require.Zero(t, pending.First)
}
