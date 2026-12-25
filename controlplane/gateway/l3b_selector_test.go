//go:build linux && (amd64 || arm64)

package gateway_test

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/binary"
	"errors"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"math"
	"net"
	"path/filepath"
	"slices"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/gateway"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
	"github.com/yanet-platform/yanet2/operators/l3b"
)

// Test_Gateway_L3BSelectorGrowth checks WRR continuity across growth with worker-written sessions.
func Test_Gateway_L3BSelectorGrowth(t *testing.T) {
	checkPublishedSelector(t, false, false)
}

// Test_Gateway_L3BPairedGrowth verifies that both workers copy their pins
// into the new front before delivery returns.
func Test_Gateway_L3BPairedGrowth(t *testing.T) {
	checkPublishedSelector(t, false, true)
}

// Test_Gateway_L3BWLCGeometry verifies that two-worker weighted sampling
// builds the expected weights and ring, keeps fallback on refusal, and rejects stale samples.
func Test_Gateway_L3BWLCGeometry(t *testing.T) {
	checkPublishedSelector(t, true, false)
}

// Test_Gateway_L3BWLCSlotSwitch verifies that a late reply cannot update a new generation.
func Test_Gateway_L3BWLCSlotSwitch(t *testing.T) {
	checkPublishedSelector(t, true, true)
}

// Two workers share a three-real service across growth or a slot switch.
func checkPublishedSelector(t *testing.T, checkWLC, checkSwitch bool) {
	t.Helper()
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Workers: 2, CPMemory: uint64(128 * datasize.MB), Devices: []string{"port0"}, DeviceTypes: []string{"plain"}, Modules: []string{"l3b", "forward"}, ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table", "l3b_ownership"}})
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	domain, err := objectshm.ClockDomain()
	require.NoError(t, err)
	assignment := l3b.HealthAssignment{ID: "checks", VS: "edge", ClockDomain: domain, Revision: "r1", LeaseMs: 30000}
	members := make([]*pb.Real, 3)
	assignment.Checks = []l3b.HealthCheck{{ID: "http", Retries: new(uint8(0)), MaxAgeMs: 20000}}
	for idx := range members {
		address := net.IP{192, 0, 2, byte(idx + 1)}
		members[idx] = &pb.Real{Key: &pb.RealKey{DestinationAddress: address}}
	}
	if checkWLC && checkSwitch {
		assignment.Checks[0].MaxAgeMs = 10000
	}
	config := l3b.DefaultConfig()
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.Health = []l3b.HealthAssignment{assignment}
	var publisher *l3b.ModulePublisher
	var observe atomic.Bool
	var during *pb.VsStatusPage
	var readErr error
	capture := func() {
		if observe.Swap(false) {
			response, err := publisher.GetVirtualServiceStatus(t.Context(), &pb.GetVirtualServiceStatusRequest{Name: assignment.VS})
			during, readErr = response.GetPage(), err
		}
	}
	var beforeDelivery func()
	delivery := cpconfig.WithDelivery(dataplane.BeforeSwitch(func(*layout.DpConfig, *layout.CpConfigGen) {
		capture()
		if beforeDelivery != nil {
			beforeDelivery()
		}
	}))
	var refuse atomic.Bool
	var expireAt atomic.Uint64
	gate := cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
		if deadline := expireAt.Swap(0); deadline != 0 {
			now, err := objectshm.MonotonicMillis()
			if err != nil || now >= deadline {
				return errors.New("renewal missed pre-expiry gate")
			}
			time.Sleep(time.Duration(deadline-now) * time.Millisecond)
		}
		if refuse.Swap(false) {
			capture()
			return errors.New("test refusal of WLC activation")
		}
		return nil
	})
	module, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(delivery, gate))
	require.NoError(t, err)
	dataplane.BindModule(t, module)
	publisher = module.Publisher()
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, delivery))
	authority := tlscert.NewCA(t)
	settings := gateway.DefaultConfig()
	settings.Auth = newX509AuthConfig(t, authority)
	address := startX509Gateway(t, authority, settings, gateway.WithService(struct{ gateway.Service }{module}))
	connection, err := grpc.NewClient(address, grpc.WithTransportCredentials(credentials.NewTLS(&tls.Config{RootCAs: authority.Pool(), MinVersion: tls.VersionTLS12, Certificates: []tls.Certificate{authority.IssueClient(t, "route-operator").Certificate}})))
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	client := registeredL3BClient(t, connection)
	ctx := t.Context()
	prepare := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.GetPermit()
	}
	parent, err := client.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: "parent", Permit: prepare(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	_, err = client.ApplyServicePolicy(ctx, &pb.ApplyServicePolicyRequest{Service: &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation}, ExpectedToken: parent.Accepted.Token, Policy: &pb.PolicyBinding{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Revision: "1", Rules: []*aclpb.Rule{{Kind: aclpb.RuleKind_RULE_KIND_L2, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}}})
	require.NoError(t, err)
	service := &pb.VirtualService{Name: assignment.VS, Parent: &pb.ObjectRef{Name: "parent", Incarnation: parent.GetAccepted().GetIncarnation()}, Key: &pb.VsKey{Vip: []byte{192, 0, 2, 20}, Protocol: pb.Transport_TRANSPORT_UDP.Enum(), Port: new(uint32(80))}, Scheduler: pb.Scheduler_SCHEDULER_WRR.Enum(), SourceBaseIpv4: []byte{192, 0, 2, 30}, MaxSessionSlots: new(uint32(1024)), Reals: &pb.RealList{Members: members}}
	created, err := client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: service, Permit: prepare(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name), InitialSessionSlots: new(uint32(64))})
	require.NoError(t, err)
	ref := &pb.ObjectRef{Name: service.Name, Incarnation: created.GetAccepted().GetIncarnation()}
	token := created.GetAccepted().GetToken()
	read := func() *pb.VsStatusPage {
		t.Helper()
		result, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: ref.Name, Incarnation: ref.Incarnation})
		require.NoError(t, err)
		require.Equal(t, token, result.GetPage().GetAcceptedToken())
		require.Len(t, result.GetPage().GetReals(), 3)
		return result.GetPage()
	}
	page := read()
	activation := page.GetVsState().GetHealthActivationId()
	refs := make([]*pb.RealRef, 3)
	states := &pb.UpdateRealServerStateRequest{Name: ref.Name, ExpectedToken: token}
	for _, row := range page.Reals {
		refs[row.Real.Key.DestinationAddress[3]-1] = row.Real
		states.Targets = append(states.Targets, &pb.SetState{Real: row.Real, Enabled: new(true)})
	}
	enabled, err := client.UpdateRealServerState(ctx, states)
	require.NoError(t, err)
	token = enabled.Accepted.Token
	stream, err := client.OpenHealthStream(ctx, &pb.OpenHealthStreamRequest{AssignmentId: []byte(assignment.ID), ActivationId: activation})
	require.NoError(t, err)
	view := &pb.SubmitHealthViewRequest{Context: &pb.HealthContext{AssignmentId: []byte(assignment.ID), ActivationId: activation, StreamId: stream.StreamId, Seq: 1, ConfigRevision: []byte(assignment.Revision)}}
	now, err := objectshm.MonotonicMillis()
	require.NoError(t, err)
	started := []uint64{now, now, now}
	if checkWLC && checkSwitch {
		// Stagger probes so only the second real expires during the slot switch test.
		time.Sleep(time.Second)
		later, err := objectshm.MonotonicMillis()
		require.NoError(t, err)
		started[0], started[2] = later, later
	}
	for idx, real := range refs {
		view.Checks = append(view.Checks, &pb.CheckerEvidence{Vs: ref, Real: real, CheckerId: []byte("http"), ProbeId: []byte{byte(idx + 1)}, ProbeStartedMs: started[idx], ProbeCompletedMs: started[idx], Success: new(true)})
	}
	_, err = client.SubmitHealthView(ctx, view)
	require.NoError(t, err)
	_, err = client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: &pb.ModuleConfig{Name: "test", Services: gatewayLinks(t, client, service.Parent)}, Permit: prepare(pb.Kind_KIND_MODULE_CONFIG, "test")})
	require.NoError(t, err)
	healthPipeline(t, dataplane)
	weights := []uint32{1, 1, 1}
	set := func(a, b, c uint32) {
		t.Helper()
		weights = []uint32{a, b, c}
		request := &pb.UpdateRealServerWeightRequest{Name: ref.Name, ExpectedToken: token}
		for idx, real := range refs {
			request.Targets = append(request.Targets, &pb.SetWeight{Real: real, Weight: &weights[idx]})
		}
		result, err := client.UpdateRealServerWeight(ctx, request)
		require.NoError(t, err)
		token = result.Accepted.Token
	}
	replace := func(mode pb.Scheduler, order string) {
		t.Helper()
		service.Scheduler = mode.Enum()
		service.Reals = &pb.RealList{}
		for _, label := range order {
			service.Reals.Members = append(service.Reals.Members, members[label-'A'])
		}
		result, err := client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: token})
		require.NoError(t, err)
		require.Equal(t, ref.Incarnation, result.Accepted.Incarnation)
		token = result.Accepted.Token
	}
	ring := func(expected string) {
		t.Helper()
		status := read()
		require.Equal(t, activation, status.VsState.HealthActivationId)
		for idx, row := range status.Reals {
			require.True(t, proto.Equal(refs[idx], row.Real))
			require.True(t, row.AdminEnabled)
			require.True(t, row.GetHealthEligible())
			require.Equal(t, started[idx]+uint64(assignment.Checks[0].MaxAgeMs), row.GetDeadlineMs())
			require.Equal(t, weights[idx], row.ConfiguredWeight)
		}
		generation, err := dataplane.Instance().Pin()
		require.NoError(t, err)
		defer generation.Release()
		for _, entry := range generation.Objects() {
			if entry.Type != objectshm.SessionTableObjectType {
				continue
			}
			object := generation.LookupObject(objectshm.VirtualServiceObjectType, entry.Name)
			require.NotNil(t, object)
			working := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(object)).VirtualService
			require.EqualValues(t, 3, working.RealServerCount)
			servers := unsafe.Slice(working.RealServers.Get(), 3)
			var order, vector []byte
			for idx := range servers {
				label := service.Reals.GetMembers()[idx].Key.DestinationAddress[3] - 1
				require.Equal(t, refs[label].Incarnation, servers[idx].Incarnation[:])
				order = append(order, 'A'+label)
			}
			slots := &working.RealRing
			require.LessOrEqual(t, slots.Count, slots.Capacity)
			for _, idx := range unsafe.Slice(slots.ServerIndexes.Get(), slots.Count) {
				require.Less(t, idx, uint32(3))
				vector = append(vector, order[idx])
			}
			t.Logf("%s order=%s weights(A,B,C)=%v slots=%d vector=%s", service.GetScheduler(), order, weights, slots.Count, vector)
			require.Equal(t, expected, string(vector))
			return
		}
		t.Fatal("missing published service")
	}
	set(4, 3, 2)
	ring("AABABCABC")
	set(6, 4, 0)
	ring("AABABAABAB")
	replace(pb.Scheduler_SCHEDULER_WRR, "CBA")
	ring("ABABAABABA")
	replace(pb.Scheduler_SCHEDULER_HASH, "CBA")
	ring("BBBBAAAAAA")
	set(4, 3, 2)
	ring("CCBBBAAAA")
	replace(pb.Scheduler_SCHEDULER_HASH, "ABC")
	ring("AAAABBBCC")
	set(0, 0, 0)
	ring("")
	replace(pb.Scheduler_SCHEDULER_WRR, "ABC")
	ring("")
	set(2, 2, 0)
	ring("ABAB")
	if !checkWLC {
		// Only the first layer should expire during the takeover test.
		service.SessionTimeouts = &pb.SessionTimeouts{Udp: new(uint32(2000))}
		replace(pb.Scheduler_SCHEDULER_WRR, "ABC")
	}
	frame := func(port layers.UDPPort) []byte {
		t.Helper()
		network := &layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: net.IPv4(10, 0, 0, 1), DstIP: service.Key.Vip}
		transport := &layers.UDP{SrcPort: port, DstPort: 80}
		require.NoError(t, transport.SetNetworkLayerForChecksum(network))
		buffer := gopacket.NewSerializeBuffer()
		require.NoError(t, gopacket.SerializeLayers(buffer, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}, &layers.Ethernet{SrcMAC: net.HardwareAddr{0, 1, 2, 3, 4, 5}, DstMAC: net.HardwareAddr{6, 7, 8, 9, 10, 11}, EthernetType: layers.EthernetTypeIPv4}, network, transport, gopacket.Payload("selector")))
		return buffer.Bytes()
	}
	packetOn := func(worker int, port layers.UDPPort) string {
		t.Helper()
		result, err := dataplane.Round(worker, 0, frame(port))
		require.NoError(t, err)
		require.Len(t, result.Output, 1)
		decoded := gopacket.NewPacket(result.Output[0], layers.LayerTypeEthernet, gopacket.Default)
		return decoded.NetworkLayer().NetworkFlow().Dst().String()
	}
	packet := func(port layers.UDPPort) string { return packetOn(0, port) }
	first := packet(12345)
	hit := packet(12345)
	next := packet(12346)
	t.Logf("first=%s pin=%s next=%s", first, hit, next)
	require.Equal(t, first, hit)
	require.NotEqual(t, first, next, "a pin hit must not consume a WRR selection")
	require.Equal(t, "192.0.2.2", first)
	require.Equal(t, "192.0.2.1", next)
	require.Equal(t, first, packet(12347))
	list := func() []*pb.SessionRecord {
		t.Helper()
		result, err := client.ListSessions(ctx, &pb.ListSessionsRequest{Name: ref.Name})
		require.NoError(t, err)
		require.True(t, result.GetPage().GetComplete())
		return result.GetPage().GetRecords()
	}
	old := list()
	require.Len(t, old, 3)
	var watermark uint64
	for _, record := range old {
		require.Equal(t, pb.LayerRole_LAYER_ROLE_FRONT, record.LayerRole)
		watermark = max(watermark, record.ExpiresAtMs)
	}
	checkTable := func(cursor uint64, grown bool) {
		t.Helper()
		generation, err := dataplane.Instance().Pin()
		require.NoError(t, err)
		defer generation.Release()
		for _, entry := range generation.Objects() {
			if entry.Type != objectshm.SessionTableObjectType {
				continue
			}
			table := (*layout.L3bSessionTableObject)(unsafe.Pointer(generation.LookupObject(entry.Type, entry.Name)))
			require.Positive(t, table.WorkerCount)
			require.Equal(t, cursor, *table.WorkerCursors.Get())
			layer := table.Table.Head.Load()
			if grown {
				require.EqualValues(t, 128, layer.IndexSize)
				layer = layer.Next.Load()
				require.NotNil(t, layer)
			}
			require.EqualValues(t, 64, layer.IndexSize)
			require.Equal(t, watermark, statemap.MaxDeadline(layer))
			return
		}
		t.Fatal("missing session table")
	}
	checkTable(3, false)
	require.Equal(t, new(uint32(3)), read().VsState.FrontOccupiedSlots)
	// Three slots out of 64 cross 4%, but not 5%.
	skipped, err := l3boperator.AutoGrowOnce(ctx, client, ref.Name, ref.Incarnation, 5)
	require.NoError(t, err)
	require.Nil(t, skipped)
	growth, err := l3boperator.AutoGrowOnce(ctx, client, ref.Name, ref.Incarnation, 4)
	require.NoError(t, err)
	require.NotNil(t, growth)
	require.NotEqual(t, token, growth.Token)
	token = growth.Token
	checkTable(3, true)
	require.Equal(t, new(uint32(0)), read().VsState.FrontOccupiedSlots)
	back := list()
	require.Len(t, back, len(old))
	for idx, record := range old {
		record.LayerRole = pb.LayerRole_LAYER_ROLE_BACK
		require.True(t, proto.Equal(record, back[idx]))
	}
	if !checkWLC {
		service.SessionTimeouts = nil
		replace(pb.Scheduler_SCHEDULER_WRR, "ABC")
	}
	require.Equal(t, first, packet(12345))
	checkTable(3, true)
	require.Equal(t, new(uint32(1)), read().VsState.FrontOccupiedSlots)
	copies := list()
	require.Len(t, copies, 4)
	require.Equal(t, pb.LayerRole_LAYER_ROLE_FRONT, copies[0].LayerRole)
	require.EqualValues(t, 12345, copies[0].Key.GetClientPort())
	require.True(t, proto.Equal(refs[1], copies[0].Real))
	t.Logf("three live UDP pins demoted, historical maximum %d preserved, copy-forward kept WRR cursor 3", watermark)
	forwarded := func(expected [3]uint64) []*pb.CounterGroup {
		t.Helper()
		page := read()
		require.Len(t, page.Groups, 4)
		for idx, packets := range expected {
			group := page.Groups[idx+1]
			require.True(t, proto.Equal(refs[idx], page.Reals[idx].Real))
			require.Equal(t, page.VsState.Publication, group.Provenance)
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
			require.Len(t, group.Values, 15)
			require.Equal(t, "forwarded", group.Values[0].Metric)
			require.Equal(t, &packets, group.Values[0].Packets)
			require.Equal(t, "incoming", group.Values[13].Metric)
			require.Equal(t, &packets, group.Values[13].Packets)
			require.Equal(t, "drop", group.Values[14].Metric)
			require.Equal(t, new(uint64), group.Values[14].Packets)
			require.Equal(t, new(uint64), group.Values[14].Bytes)
			for offset, reason := range []string{"encap_length", "encap_buffer", "real_disabled", "invalid_pin", "deadline", "session_insert", "session_refresh", "session_copy", "session_rebind", "revalidation", "repreparation", "reverse_expired"} {
				metric := group.Values[offset+1]
				require.Equal(t, reason, metric.Metric)
				require.Equal(t, new(uint64), metric.Packets)
				require.Equal(t, new(uint64), metric.Bytes)
			}
		}
		return page.Groups[1:]
	}
	beforeReorder := forwarded([3]uint64{1, 4, 0})
	replace(pb.Scheduler_SCHEDULER_WRR, "CBA")
	ring("BABA")
	for idx, group := range forwarded([3]uint64{1, 4, 0}) {
		require.NotEqual(t, beforeReorder[idx].Provenance, group.Provenance)
		require.Equal(t, beforeReorder[idx].SemanticId, group.SemanticId)
		require.Equal(t, beforeReorder[idx].AccumulationId, group.AccumulationId)
	}
	require.Equal(t, first, packet(12348))
	forwarded([3]uint64{1, 5, 0})
	t.Log("ABC to CBA preserved forwarded counts [1,4,0] and the next packet incremented only B")
	checkTable(4, true)
	set(2, 0, 0)
	ring("AA")
	require.Equal(t, first, packet(12345))
	require.Equal(t, next, packet(12349))
	set(2, 2, 0)
	service.Ops = new(true)
	replace(pb.Scheduler_SCHEDULER_WRR, "CBA")
	ring("BABA")
	require.Equal(t, first, packet(12345))
	require.Equal(t, next, packet(12345))
	replace(pb.Scheduler_SCHEDULER_HASH, "CBA")
	hashed := packet(12345)
	require.Equal(t, hashed, packet(12345))
	checkTable(7, true)
	replace(pb.Scheduler_SCHEDULER_WRR, "CBA")
	require.Equal(t, first, packet(12345))
	t.Logf("ABI %d: WRR advanced on selection only, survived reorder and HASH, UDP OPS bypassed the pin", layout.ModuleABIVersion)
	checkTable(8, true)
	if !checkWLC {
		replace(pb.Scheduler_SCHEDULER_WRR, "ABC")
		set(1, 1, 1)
		ring("ABC")
		instance := dataplane.Instance()
		pinned, err := instance.Pin()
		require.NoError(t, err)
		defer pinned.Release()
		var table *layout.L3bSessionTableObject
		for _, entry := range pinned.Objects() {
			if entry.Type == objectshm.SessionTableObjectType {
				table = (*layout.L3bSessionTableObject)(unsafe.Pointer(pinned.LookupObject(entry.Type, entry.Name)))
				break
			}
		}
		require.NotNil(t, table)
		require.EqualValues(t, 2, table.WorkerCount)
		positions := unsafe.Slice(table.WorkerCursors.Get(), table.WorkerCount)
		check := func(left, right uint64) {
			t.Helper()
			require.Equal(t, []uint64{left, right}, positions)
		}
		check(8, 0)
		// Seed only between synchronous rounds. UDP OPS forces a new selection.
		positions[1] = math.MaxUint64 - 1
		require.Equal(t, "192.0.2.1", packetOn(1, 12345))
		check(8, math.MaxUint64)
		require.Equal(t, "192.0.2.1", packetOn(1, 12345))
		check(8, 0)
		set(4, 3, 2)
		ring("AABABCABC")
		positions[0] = math.MaxUint64 - 2
		require.Equal(t, "192.0.2.3", packet(12345))
		check(math.MaxUint64-1, 0)
		require.Equal(t, "192.0.2.1", packetOn(1, 12345))
		check(math.MaxUint64-1, 1)

		beforeUpdate := list()
		require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
		require.Greater(t, instance.Cp.CpConfigGen.Load().Gen, pinned.Gen.Gen)
		check(math.MaxUint64-1, 1)
		require.Equal(t, "192.0.2.2", packetOn(1, 12345))
		check(math.MaxUint64-1, 2)
		for _, position := range []uint64{math.MaxUint64, 0, 1} {
			require.Equal(t, "192.0.2.1", packet(12345))
			check(position, 2)
		}
		t.Log("independent WRR positions survived publication: worker 0 wrapped CAAA at length 9, worker 1 wrapped AA at length 3")

		service.Ops = new(false)
		updated, err := publisher.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{
			Vs: service, ExpectedToken: token,
		})
		require.NoError(t, err)
		readPage := func(cursor []byte, limit uint32) *pb.SessionPage {
			t.Helper()
			response, err := publisher.ListSessions(ctx, &pb.ListSessionsRequest{Name: ref.Name, Cursor: cursor, Limit: limit})
			require.NoError(t, err)
			require.NoError(t, response.Page.Validate())
			require.True(t, proto.Equal(ref, response.Page.Vs))
			return response.Page
		}
		physical := func() []*pb.SessionRecord {
			t.Helper()
			page := readPage(nil, 0)
			require.True(t, page.Complete)
			return page.Records
		}
		require.True(t, slices.EqualFunc(beforeUpdate, physical(), func(left, right *pb.SessionRecord) bool {
			return proto.Equal(left, right)
		}))
		// The second worker must copy the old pins without selecting again.
		for idx, want := range []string{first, next, first, first, next} {
			require.Equal(t, want, packetOn(1, 12345+layers.UDPPort(idx)))
		}
		check(1, 2)
		front := table.Table.Head.Load()
		require.Equal(t, watermark, statemap.MaxDeadline(front.Next.Load()))
		require.NoError(t, publisher.ReclaimSessions(ctx))
		require.NotNil(t, front.Next.Load())
		require.Eventually(t, func() bool {
			now, err := objectshm.MonotonicMillis()
			return err == nil && now >= watermark
		}, 3*time.Second, 10*time.Millisecond)
		require.NoError(t, publisher.ReclaimSessions(ctx))
		require.Nil(t, front.Next.Load())
		require.NotNil(t, table.Table.Stale.Load())
		request := &pb.ResizeVirtualServiceSessionsRequest{
			Name: ref.Name, ExpectedToken: updated.Accepted.Token, NewSlots: new(uint32(256)),
		}
		_, err = publisher.ResizeVirtualServiceSessions(ctx, request)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		pinned.Release()
		require.NoError(t, publisher.ReclaimSessions(ctx))
		frames := [2][]byte{frame(12345), frame(12346)}
		paired := func() {
			t.Helper()
			now, err := objectshm.MonotonicMillis()
			require.NoError(t, err)
			results, err := dataplane.TimedRoundPair(0, frames, [2][]uint64{{now, now}, {now, now}}, [2]uint32{1, 1})
			require.NoError(t, err)
			for idx, want := range []string{first, next} {
				result := results[idx]
				require.Empty(t, result.Drop)
				require.Len(t, result.Output, 1)
				decoded := gopacket.NewPacket(result.Output[0], layers.LayerTypeEthernet, gopacket.Default)
				require.NotNil(t, decoded.NetworkLayer())
				require.Equal(t, want, decoded.NetworkLayer().NetworkFlow().Dst().String())
				// The Ethernet padding is outside the inner datagram.
				inner := frames[idx][14:]
				require.Equal(t, inner[:binary.BigEndian.Uint16(inner[2:])], decoded.NetworkLayer().LayerPayload())
			}
		}
		paired()
		check(1, 2)
		retained := physical()
		require.Len(t, retained, 5)
		workers := unsafe.Slice(instance.Dp.Workers.Get(), 2)
		previousGeneration := instance.Cp.CpConfigGen.Load().Gen
		var delayedGeneration uint64
		beforeDelivery = func() {
			if checkSwitch {
				require.Same(t, front, table.Table.Head.Load().Next.Load())
				paired()
				check(1, 2)
				require.Equal(t, previousGeneration, atomic.LoadUint64(&workers[0].Get().Gen))
			} else {
				require.Equal(t, first, packetOn(0, 12345))
			}
			delayedGeneration = atomic.LoadUint64(&workers[1].Get().Gen)
		}
		grown, err := publisher.ResizeVirtualServiceSessions(ctx, request)
		require.NoError(t, err)
		beforeDelivery = nil
		require.Equal(t, previousGeneration, delayedGeneration)
		latest, err := instance.Pin()
		require.NoError(t, err)
		defer latest.Release()
		require.Greater(t, latest.Gen.Gen, previousGeneration)
		for _, entry := range latest.Objects() {
			if entry.Type == objectshm.SessionTableObjectType {
				require.Same(t, &table.CpObject, latest.LookupObject(entry.Type, entry.Name))
			}
		}
		require.EqualValues(t, 256, table.Table.Head.Load().IndexSize)
		require.Same(t, front, table.Table.Head.Load().Next.Load())
		demoted := physical()
		if checkSwitch {
			require.Len(t, demoted, len(retained)+2)
			var ports []uint32
			for _, copied := range demoted[:2] {
				require.Equal(t, pb.LayerRole_LAYER_ROLE_FRONT, copied.LayerRole)
				ports = append(ports, copied.Key.GetClientPort())
				position := slices.IndexFunc(retained, func(row *pb.SessionRecord) bool {
					return proto.Equal(row.Key, copied.Key)
				})
				require.NotEqual(t, -1, position)
				require.True(t, proto.Equal(retained[position].Real, copied.Real))
				require.GreaterOrEqual(t, copied.ExpiresAtMs, retained[position].ExpiresAtMs)
			}
			require.ElementsMatch(t, []uint32{12345, 12346}, ports)
			for idx, row := range retained {
				row.LayerRole = pb.LayerRole_LAYER_ROLE_BACK
				require.True(t, proto.Equal(row, demoted[idx+2]))
			}
			paired()
			for idx := range workers {
				require.Equal(t, latest.Gen.Gen, atomic.LoadUint64(&workers[idx].Get().Gen))
			}
			check(1, 2)
			require.Len(t, physical(), 7)
			t.Log("paired growth 128 -> 256: both pins copied before delivery, five retained back records")
			return
		}
		require.Len(t, demoted, len(retained)+1)
		require.Equal(t, pb.LayerRole_LAYER_ROLE_FRONT, demoted[0].LayerRole)
		require.EqualValues(t, 12345, demoted[0].Key.GetClientPort())
		for idx, record := range retained {
			require.Equal(t, pb.LayerRole_LAYER_ROLE_FRONT, record.LayerRole)
			record.LayerRole = pb.LayerRole_LAYER_ROLE_BACK
			require.True(t, proto.Equal(record, demoted[idx+1]))
		}
		require.NoError(t, publisher.ReclaimSessions(ctx))
		require.Same(t, front, table.Table.Head.Load().Next.Load())
		// The continuation must skip later front inserts even at the layer boundary.
		firstPage := readPage(nil, 1)
		require.Len(t, firstPage.Records, 1)
		require.True(t, proto.Equal(demoted[0], firstPage.Records[0]))
		require.NotEmpty(t, firstPage.NextCursor)
		require.Equal(t, next, packetOn(1, 12346))
		require.Equal(t, latest.Gen.Gen, atomic.LoadUint64(&workers[1].Get().Gen))
		check(1, 2)
		require.Equal(t, first, packetOn(0, 12350))
		middle := readPage(firstPage.NextCursor, 2)
		require.Equal(t, firstPage.ChainId, middle.ChainId)
		require.Len(t, middle.Records, 2)
		require.NotEmpty(t, middle.NextCursor)
		require.Equal(t, next, packetOn(1, 12351))
		check(2, 3)
		last := readPage(middle.NextCursor, 0)
		require.Equal(t, firstPage.ChainId, last.ChainId)
		require.True(t, last.Complete)
		require.Empty(t, last.NextCursor)
		require.Len(t, last.Records, 3)
		for idx, row := range slices.Concat(middle.Records, last.Records) {
			require.True(t, proto.Equal(demoted[idx+1], row))
		}
		require.Len(t, physical(), 9)
		t.Log("limits 1, 2, default returned 1 front and 5 back records; fresh scan returned 9")
		t.Log("64 -> 128 -> 256: five retained pins, two copies and two new flows across two workers")
		// Both workers must still use the same pins across a change of real order.
		paired()
		var deliveries int
		beforeDelivery = func() {
			paired()
			deliveries++
		}
		slices.Reverse(service.Reals.GetMembers())
		reordered, err := publisher.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: grown.Accepted.Token})
		beforeDelivery = nil
		require.NoError(t, err)
		require.Equal(t, 1, deliveries)
		require.NotEqual(t, grown.Accepted.Token, reordered.Accepted.Token)
		paired()
		check(2, 3)
		require.Len(t, physical(), 9)
		t.Log("paired UDP hits before growth and across ABC -> CBA preserved both pins and WRR positions")
		return
	}
	service.Ops = new(false)
	for _, power := range []uint32{0, 10, 100} {
		service.WlcPower = &power
		replace(pb.Scheduler_SCHEDULER_WLC, "ABC")
		response, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: ref.Name})
		require.NoError(t, err)
		vs, _, _, err := pb.DecodeVirtualServiceExport(response.GetPage().GetChunk())
		require.NoError(t, err)
		require.Equal(t, power, vs.GetWlcPower())
		t.Logf("requested power=%d, WLC status=%v", power, read().GetVsState().GetWlc())
	}
	service.WlcPower = new(uint32(101))
	_, err = client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: service, ExpectedToken: token})
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	read()
	generation, err := dataplane.Instance().Pin()
	require.NoError(t, err)
	defer generation.Release()
	for _, entry := range generation.Objects() {
		if entry.Type != objectshm.SessionTableObjectType {
			continue
		}
		object := generation.LookupObject(objectshm.VirtualServiceObjectType, entry.Name)
		require.NotNil(t, object)
		working := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(object)).VirtualService
		t.Logf("WLC: %d configured reals, weights %v, count %d capacity %d", working.RealServerCount, weights, working.RealRing.Count, working.RealRing.Capacity)
		require.EqualValues(t, 4800, working.RealRing.Count)
		// Only worker zero received packets. Both workers must still reply.
		const (
			complete = iota
			missingWorker
			refusedActivation
			generationSwitch
			workerChanged
			backDetached
			entryChanged
			backResized
		)
		checkNotReady := func(page *pb.VsStatusPage) {
			t.Helper()
			state := page.VsState
			var scopes []pb.ReadinessScope
			for _, group := range state.Readiness {
				if group.Scope == pb.ReadinessScope_READINESS_SCOPE_WLC || group.Scope == pb.ReadinessScope_READINESS_SCOPE_SERVING {
					scopes = append(scopes, group.Scope)
					require.Equal(t, new(false), group.Ready)
				}
			}
			require.ElementsMatch(t, []pb.ReadinessScope{pb.ReadinessScope_READINESS_SCOPE_WLC, pb.ReadinessScope_READINESS_SCOPE_SERVING}, scopes)
		}
		checkUnavailable := func(page *pb.VsStatusPage) {
			t.Helper()
			require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, page.VsState.Wlc.Availability)
			checkNotReady(page)
		}
		type ringSnapshot struct {
			sequence uint32
			indexes  []uint32
		}
		activeRing := func() ringSnapshot {
			t.Helper()
			pinned, err := dataplane.Instance().Pin()
			require.NoError(t, err)
			defer pinned.Release()
			object := pinned.LookupObject(objectshm.VirtualServiceObjectType, entry.Name)
			require.NotNil(t, object)
			ring := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(object)).VirtualService.RealRing
			require.EqualValues(t, 4800, ring.Count)
			return ringSnapshot{
				sequence: atomic.LoadUint32(&ring.Sequence),
				indexes:  slices.Clone(unsafe.Slice(ring.ServerIndexes.Get(), ring.Count)),
			}
		}
		expectedCounts := [3]uint64{2, 3, 0}
		var lastSerial uint64
		sample := func(scenario int) *pb.VsStatusPage {
			t.Helper()
			current, err := dataplane.Instance().Pin()
			require.NoError(t, err)
			defer current.Release()
			roots := unsafe.Slice(current.Gen.ConfigGenEctxs.Get(), current.Gen.ConfigGenEctxCount)
			require.Len(t, roots, 2)
			object := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(current.LookupObject(objectshm.VirtualServiceObjectType, entry.Name)))
			slots := unsafe.Slice(object.Samples.Get(), object.SampleCount)
			done := make(chan error, 1)
			go func() { done <- publisher.RecomputeWLC(ctx) }()
			for idx := range roots {
				require.Eventually(t, func() bool { return atomic.LoadUint64(&roots[idx].Get().PendingObject) != 0 }, 500*time.Millisecond, time.Millisecond)
				if idx == 1 {
					require.EqualValues(t, 2, atomic.LoadUint64(&slots[0].Ticket)&3)
					require.EqualValues(t, 0, atomic.LoadUint64(&slots[1].Ticket)&3)
					require.Equal(t, current.Gen.Gen, dataplane.Instance().Cp.CpConfigGen.Load().Gen)
					read()
					// Change only the context between synchronous rounds, keeping both replies valid.
					switch scenario {
					case workerChanged:
						first := dataplane.Instance().Dp.Workers.Get().Get()
						require.NotNil(t, first)
						require.Zero(t, first.Idx)
						defer atomic.StoreUint64(&first.Idx, first.Idx)
						atomic.StoreUint64(&first.Idx, 1)
					case backDetached:
						front := object.VirtualService.SessionTable.Get().Table.Head.Load()
						require.NotNil(t, front)
						back := front.Next.Load()
						require.NotNil(t, back)
						defer front.Next.Store(back)
						front.Next.Store(nil)
					case entryChanged:
						root := roots[0].Get()
						index := atomic.LoadUint64(&roots[1].Get().PendingObject) - 1
						binding := unsafe.Slice(root.Objects.Get(), root.ObjectCount)[index].Get()
						require.Same(t, &object.CpObject, binding.CpObject.Get())
						defer binding.CpObject.Set(&object.CpObject)
						binding.CpObject.Set(nil)
						checkUnavailable(read())
					case backResized:
						back := object.VirtualService.SessionTable.Get().Table.Head.Load().Next.Load()
						require.NotNil(t, back)
						defer func(size uint32) { back.IndexSize = size }(back.IndexSize)
						back.IndexSize /= 2
						checkUnavailable(read())
					}
				}
				capacity := slots[idx].Capacity
				if scenario == missingWorker && idx == 1 {
					slots[idx].Capacity = 0
				}
				if scenario == generationSwitch && idx == 1 {
					// Cancellation may beat the last round of the retired generation.
					ticket := atomic.LoadUint64(&slots[idx].Ticket)
					var roundErr error
					err = cpconfig.UpdateModules(dataplane.Instance(), nil, cpconfig.WithDelivery(dataplane.BeforeSwitch(func(*layout.DpConfig, *layout.CpConfigGen) {
						_, roundErr = dataplane.Round(idx, 0)
					})))
					require.NoError(t, roundErr)
					if result := atomic.LoadUint64(&slots[idx].Ticket); result == ticket+2 {
						require.EqualValues(t, 1, slots[idx].Valid)
					} else {
						require.Equal(t, ticket+3, result)
					}
					require.Zero(t, atomic.LoadUint64(&roots[idx].Get().PendingObject))
				} else {
					_, err = dataplane.Round(idx, 0)
				}
				slots[idx].Capacity = capacity
				require.NoError(t, err)
			}
			switch scenario {
			case missingWorker:
				require.Error(t, <-done)
			case refusedActivation:
				require.ErrorContains(t, <-done, "test refusal of WLC activation")
				require.False(t, refuse.Load())
			case generationSwitch:
				require.ErrorContains(t, <-done, "incomplete WLC observation")
				require.Equal(t, current.Gen.Gen+1, dataplane.Instance().Cp.CpConfigGen.Load().Gen)
			case workerChanged, backDetached, entryChanged, backResized:
				failure := <-done
				require.Len(t, slots, 2)
				ticket := atomic.LoadUint64(&slots[0].Ticket)
				require.EqualValues(t, 2, ticket&3)
				require.Greater(t, ticket>>2, lastSerial)
				lastSerial = ticket >> 2
				for idx := range slots {
					require.Equal(t, ticket, atomic.LoadUint64(&slots[idx].Ticket))
					require.Equal(t, current.Gen.Gen, slots[idx].Generation)
					require.EqualValues(t, 1, slots[idx].Valid)
				}
				published := dataplane.Instance().Cp.CpConfigGen.Load()
				t.Logf("mixed WLC context: scenario=%d serial=%d generation=%d->%d error=%v", scenario, lastSerial, current.Gen.Gen, published.Gen, failure)
				require.Equal(t, current.Gen.Gen, published.Gen)
				if failure == nil {
					t.Errorf("accepted mixed WLC context for serial %d", lastSerial)
				}
				// Restore the worker or layer before reading status and releasing the pin.
				return nil
			case complete:
				require.NoError(t, <-done)
			}
			if scenario == complete || scenario == refusedActivation {
				serial := atomic.LoadUint64(&slots[0].Ticket) >> 2
				require.Greater(t, serial, lastSerial)
				lastSerial = serial
				var totals [3]uint64
				for idx := range slots {
					require.Equal(t, serial<<2|2, atomic.LoadUint64(&slots[idx].Ticket))
					require.EqualValues(t, 1, slots[idx].Valid)
					for real, count := range unsafe.Slice(slots[idx].Counts.Get(), 3) {
						totals[real] += count
					}
				}
				require.Equal(t, expectedCounts, totals)
			}
			return read()
		}
		observeSample := func(scenario int) *pb.VsStatusPage {
			t.Helper()
			observe.Store(true)
			after := sample(scenario)
			require.False(t, observe.Load())
			require.NoError(t, readErr)
			require.Len(t, during.GetReals(), 3)
			if scenario != refusedActivation {
				require.Equal(t, pb.Adoption_ADOPTION_PENDING, during.VsState.Wlc.Adoption)
				require.Equal(t, after.VsState.Publication, during.VsState.Publication)
				require.Equal(t, after.VsState.Wlc.Freshness, during.VsState.Wlc.Freshness)
				require.Equal(t, after.VsState.Wlc.Applicable, during.VsState.Wlc.Applicable)
				for idx := range after.Reals {
					require.Equal(t, after.Reals[idx].SelectorWeight, during.Reals[idx].SelectorWeight)
				}
			}
			return after
		}
		before := read()
		require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FALLBACK, before.VsState.Wlc.Freshness)
		require.EqualValues(t, 2, before.Reals[0].GetSelectorWeight())
		fallbackRing := activeRing()
		refuse.Store(true)
		refused := sample(refusedActivation)
		require.Equal(t, fallbackRing, activeRing())
		require.True(t, proto.Equal(before, refused))
		fresh := observeSample(complete)
		require.NotEqual(t, before.VsState.Publication, fresh.VsState.Publication)
		require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FRESH, fresh.VsState.Wlc.Freshness)
		published, err := client.GetServiceStatus(ctx, &pb.GetServiceStatusRequest{Name: "parent", Limit: 1})
		require.NoError(t, err)
		require.Len(t, published.Page.Workers, 1)
		require.False(t, published.Page.End.Complete)
		require.Equal(t, published.Page.Cohort, fresh.VsState.Wlc.Cohort)
		invalid := &pb.GetServiceStatusRequest{Name: "parent", Limit: 1}
		field := protowire.AppendTag(nil, 1000, protowire.VarintType)
		invalid.ProtoReflect().SetUnknown(protowire.AppendVarint(field, 1))
		_, err = client.GetServiceStatus(ctx, invalid)
		require.Equal(t, codes.InvalidArgument, status.Code(err))
		require.EqualValues(t, 40, fresh.Reals[0].GetSelectorWeight())
		require.EqualValues(t, 2, fresh.Reals[1].GetSelectorWeight())
		stale := sample(generationSwitch)
		require.NotEqual(t, fresh.VsState.Publication, stale.VsState.Publication)
		require.True(t, proto.Equal(fresh.VsState.Wlc, stale.VsState.Wlc))
		confirmed := sample(complete)
		require.Equal(t, stale.VsState.Publication, confirmed.VsState.Publication)
		require.Equal(t, fresh.VsState.Wlc.ResultPublication, confirmed.VsState.Wlc.ResultPublication)
		require.Equal(t, fresh.VsState.Wlc.Cohort, confirmed.VsState.Wlc.Cohort)
		t.Log("refused activation retried, late second reply discarded, new sample confirmed without republication")
		require.NotEmpty(t, confirmed.VsState.Wlc.ConfirmationId)
		require.NotEqual(t, fresh.VsState.Wlc.SampleId, confirmed.VsState.Wlc.SampleId)
		if checkSwitch {
			for _, scenario := range []string{"busy", "silent", "no_rounds", "requested", "cancel_requested", "running", "cancel_running"} {
				t.Run(scenario, func(t *testing.T) {
					instance := dataplane.Instance()
					before := read()
					old, err := instance.Pin()
					require.NoError(t, err)
					defer old.Release()
					roots := unsafe.Slice(old.Gen.ConfigGenEctxs.Get(), old.Gen.ConfigGenEctxCount)
					object := old.LookupObject(objectshm.VirtualServiceObjectType, entry.Name)
					service := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(object))
					slots := unsafe.Slice(service.Samples.Get(), service.SampleCount)
					request, cancel := context.WithTimeout(ctx, 3*time.Second)
					defer cancel()
					pending := &roots[1].Get().PendingObject
					if scenario == "busy" {
						previous := [2]uint64{slots[0].Ticket, slots[1].Ticket}
						require.True(t, atomic.CompareAndSwapUint64(pending, 0, 1))
						defer atomic.StoreUint64(pending, 0)
						require.ErrorContains(t, publisher.RecomputeWLC(request), "previous WLC request still active")
						require.EqualValues(t, 1, atomic.LoadUint64(pending))
						require.Zero(t, atomic.LoadUint64(&roots[0].Get().PendingObject))
						require.Equal(t, previous, [2]uint64{slots[0].Ticket, slots[1].Ticket})
						require.True(t, proto.Equal(before, read()))
						return
					}
					done := make(chan error, 1)
					go func() { done <- publisher.RecomputeWLC(request) }()
					require.Eventually(t, func() bool { return atomic.LoadUint64(pending) != 0 }, 500*time.Millisecond, time.Millisecond)
					ticket := atomic.LoadUint64(&slots[1].Ticket)
					require.NotZero(t, ticket)
					require.Zero(t, ticket&3)
					if scenario != "no_rounds" {
						_, err = dataplane.Round(0, 0)
						require.NoError(t, err)
						require.Equal(t, ticket+2, atomic.LoadUint64(&slots[0].Ticket))
					}
					if scenario == "silent" {
						require.ErrorContains(t, <-done, "incomplete WLC observation")
						require.NoError(t, request.Err())
						require.Zero(t, atomic.LoadUint64(pending))
						require.Equal(t, ticket+3, atomic.LoadUint64(&slots[1].Ticket))
						after := read()
						require.Equal(t, before.VsState.Publication, after.VsState.Publication)
						require.Equal(t, before.VsState.Wlc.SampleId, after.VsState.Wlc.SampleId)
						require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_DEGRADED, after.VsState.Wlc.Freshness)
						return
					}
					running := scenario == "running" || scenario == "cancel_running"
					if running {
						require.NotZero(t, atomic.SwapUint64(pending, 0))
						require.True(t, atomic.CompareAndSwapUint64(&slots[1].Ticket, ticket, ticket+1))
					}
					if scenario == "cancel_requested" || scenario == "cancel_running" {
						cancel()
						require.ErrorIs(t, <-done, context.Canceled)
						require.True(t, proto.Equal(before, read()))
					}
					require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
					start := time.Now()
					if scenario == "requested" || scenario == "running" || scenario == "no_rounds" {
						select {
						case err = <-done:
							require.ErrorContains(t, err, "incomplete WLC observation")
						case <-time.After(500 * time.Millisecond):
							t.Fatal("obsolete sample waited for admission timeout")
						}
						require.NoError(t, request.Err())
					}
					t.Logf("old serial=%d return after switch=%s", ticket>>2, time.Since(start))
					if scenario == "no_rounds" {
						require.Zero(t, atomic.LoadUint64(&roots[0].Get().PendingObject))
						require.Equal(t, ticket+3, atomic.LoadUint64(&slots[0].Ticket))
					}
					require.Zero(t, atomic.LoadUint64(pending))
					after := read()
					require.NotEqual(t, before.VsState.Publication, after.VsState.Publication)
					require.True(t, proto.Equal(before.VsState.Wlc, after.VsState.Wlc))
					if running {
						busy, stop := context.WithTimeout(ctx, 100*time.Millisecond)
						defer stop()
						require.Error(t, publisher.RecomputeWLC(busy))
						require.NoError(t, busy.Err())
						require.Equal(t, ticket+2, atomic.LoadUint64(&slots[0].Ticket))
						require.True(t, atomic.CompareAndSwapUint64(&slots[1].Ticket, ticket+1, ticket+2))
					} else {
						require.Equal(t, ticket+3, atomic.LoadUint64(&slots[1].Ticket))
					}
					_, err = dataplane.Round(1, 0)
					require.NoError(t, err)
					require.True(t, proto.Equal(after, read()))
				})
				retry := sample(complete)
				require.NotEmpty(t, retry.VsState.Wlc.ConfirmationId)
				require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FRESH, retry.VsState.Wlc.Freshness)
			}
			before := read()
			require.True(t, before.Reals[1].GetHealthEligible())
			require.EqualValues(t, 40, before.Reals[0].GetSelectorWeight())
			require.EqualValues(t, 2, before.Reals[1].GetSelectorWeight())
			ring := activeRing()
			deadline := before.Reals[1].GetDeadlineMs()
			require.Eventually(t, func() bool {
				current, err := objectshm.MonotonicMillis()
				return err == nil && current+500 >= deadline
			}, 11*time.Second, 50*time.Millisecond)
			now, err := objectshm.MonotonicMillis()
			require.NoError(t, err)
			view.Context.Seq++
			for idx, check := range view.Checks {
				check.ProbeId = []byte{byte(idx + 4)}
				check.ProbeStartedMs, check.ProbeCompletedMs = now, now
			}
			renewal := &pb.SubmitHealthDeltaRequest{Context: view.Context, Checks: view.Checks}
			expireAt.Store(deadline)
			_, err = client.SubmitHealthDelta(ctx, renewal)
			require.ErrorContains(t, err, "incomplete WLC observation")
			require.Zero(t, expireAt.Load())
			expired := read()
			require.False(t, expired.Reals[1].GetHealthEligible())
			require.Equal(t, new(uint32(0)), expired.Reals[1].SelectorWeight)
			require.Equal(t, ring, activeRing())
			require.Equal(t, before.VsState.Publication, expired.VsState.Publication)
			checkUnavailable(expired)
			require.True(t, expired.Reals[0].GetEffectiveEnabled())
			require.Equal(t, before.Reals[0].SelectorWeight, expired.Reals[0].SelectorWeight)
			_, err = client.SubmitHealthDelta(ctx, renewal)
			require.NoError(t, err)
			restored := read()
			require.True(t, restored.Reals[1].GetHealthEligible())
			require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FALLBACK, restored.VsState.Wlc.Freshness)
			require.Empty(t, restored.VsState.Wlc.SampleId)
			require.EqualValues(t, 2, restored.Reals[0].GetSelectorWeight())
			require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FRESH, sample(complete).VsState.Wlc.Freshness)
			return
		}
		func() {
			current, err := dataplane.Instance().Pin()
			require.NoError(t, err)
			defer current.Release()
			live := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(current.LookupObject(objectshm.VirtualServiceObjectType, entry.Name)))
			table := live.VirtualService.SessionTable.Get()
			front := table.Table.Head.Load()
			for _, count := range []*uint16{&live.SampleCount, &table.WorkerCount, &front.WorkerCount} {
				func() {
					defer func() { *count++ }()
					*count--
					checkUnavailable(read())
					require.ErrorContains(t, publisher.RecomputeWLC(ctx), "incomplete WLC observation")
				}()
			}
			defer live.Samples.Set(live.Samples.Get())
			live.Samples.Set(nil)
			checkUnavailable(read())
			require.ErrorContains(t, publisher.RecomputeWLC(ctx), "incomplete WLC observation")
		}()
		require.True(t, proto.Equal(confirmed, read()))
		for _, scenario := range []int{workerChanged, backDetached, entryChanged, backResized} {
			prior := read()
			sample(scenario)
			if !proto.Equal(prior, read()) {
				t.Errorf("discarded serial %d changed the active status", lastSerial)
			}
			confirmed = sample(complete)
			require.Equal(t, prior.VsState.Publication, confirmed.VsState.Publication)
			require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FRESH, confirmed.VsState.Wlc.Freshness)
			require.NotEmpty(t, confirmed.VsState.Wlc.ConfirmationId)
			require.NotEqual(t, prior.VsState.Wlc.SampleId, confirmed.VsState.Wlc.SampleId)
		}
		for range 2 {
			degraded := sample(missingWorker)
			require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_DEGRADED, degraded.VsState.Wlc.Freshness)
			require.Equal(t, confirmed.VsState.Publication, degraded.VsState.Publication)
		}
		fallback := observeSample(missingWorker)
		require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FALLBACK, fallback.VsState.Wlc.Freshness)
		require.EqualValues(t, 2, fallback.Reals[0].GetSelectorWeight())
		require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FRESH, sample(complete).VsState.Wlc.Freshness)
		t.Log("two workers counted five logical pins; selector 40/2/0, confirmation, two degraded samples, fallback and recovery")
		for _, scenario := range []string{"cancel_requested", "cancel_running", "slow_running", "resume_running", "running_and_requested", "running_and_invalid", "invalid_and_running", "busy_after_cancel"} {
			var issued uint64
			t.Run(scenario, func(t *testing.T) {
				before := read()
				current, err := dataplane.Instance().Pin()
				require.NoError(t, err)
				defer current.Release()
				roots := unsafe.Slice(current.Gen.ConfigGenEctxs.Get(), current.Gen.ConfigGenEctxCount)
				object := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(current.LookupObject(objectshm.VirtualServiceObjectType, entry.Name)))
				slots := unsafe.Slice(object.Samples.Get(), object.SampleCount)
				require.Len(t, slots, 2)
				request, cancel := context.WithTimeout(ctx, 4*time.Second)
				defer cancel()
				done := make(chan error, 1)
				go func() { done <- publisher.RecomputeWLC(request) }()
				pending := &roots[1].Get().PendingObject
				require.Eventually(t, func() bool { return atomic.LoadUint64(pending) != 0 }, 500*time.Millisecond, time.Millisecond)
				ticket := atomic.LoadUint64(&slots[1].Ticket)
				require.NotZero(t, ticket)
				require.Zero(t, ticket&3)
				issued = ticket >> 2
				if scenario == "running_and_invalid" || scenario == "invalid_and_running" {
					running, invalid := 0, 1
					if scenario == "invalid_and_running" {
						running, invalid = 1, 0
					}
					require.NotZero(t, atomic.SwapUint64(&roots[invalid].Get().PendingObject, 0))
					slots[invalid].Valid = 0
					require.True(t, atomic.CompareAndSwapUint64(&slots[invalid].Ticket, ticket, ticket+2))
					require.NotZero(t, atomic.SwapUint64(&roots[running].Get().PendingObject, 0))
					require.True(t, atomic.CompareAndSwapUint64(&slots[running].Ticket, ticket, ticket+1))
					require.ErrorContains(t, <-done, "WLC sample still running")
					checkUnavailable(read())
					require.ErrorContains(t, publisher.RecomputeWLC(ctx), "incomplete WLC observation")
					after := read()
					require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_DEGRADED, after.VsState.Wlc.Freshness)
					checkNotReady(after)
					require.ErrorContains(t, publisher.RecomputeWLC(ctx), "previous WLC request still active")
					require.True(t, proto.Equal(after, read()))
					require.True(t, atomic.CompareAndSwapUint64(&slots[running].Ticket, ticket+1, ticket+2))
					return
				}
				if scenario == "running_and_requested" {
					// The first worker outlives the second worker's admission window.
					require.NotZero(t, atomic.SwapUint64(&roots[0].Get().PendingObject, 0))
					require.True(t, atomic.CompareAndSwapUint64(&slots[0].Ticket, ticket, ticket+1))
					require.ErrorContains(t, <-done, "incomplete WLC observation")
					require.NoError(t, request.Err())
					require.Zero(t, atomic.LoadUint64(pending))
					require.Equal(t, ticket+3, atomic.LoadUint64(&slots[1].Ticket))
					after := read()
					checkNotReady(after)
					require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_DEGRADED, after.VsState.Wlc.Freshness)
					require.Equal(t, before.VsState.Wlc.SampleId, after.VsState.Wlc.SampleId)
					require.Equal(t, before.VsState.Publication, after.VsState.Publication)
					require.ErrorContains(t, publisher.RecomputeWLC(ctx), "previous WLC request still active")
					require.True(t, proto.Equal(after, read()))
					require.True(t, atomic.CompareAndSwapUint64(&slots[0].Ticket, ticket+1, ticket+2))
					return
				}
				_, err = dataplane.Round(0, 0)
				require.NoError(t, err)
				require.Equal(t, ticket+2, atomic.LoadUint64(&slots[0].Ticket))
				if scenario == "cancel_requested" {
					cancel()
					require.ErrorIs(t, <-done, context.Canceled)
					require.Zero(t, atomic.LoadUint64(pending))
					_, err = dataplane.Round(1, 0)
					require.NoError(t, err)
					require.Equal(t, ticket+3, atomic.LoadUint64(&slots[1].Ticket))
					require.True(t, proto.Equal(before, read()))
					return
				}
				// Simulate the second worker after acquisition. No helper round writes this slot.
				require.NotZero(t, atomic.SwapUint64(pending, 0))
				slot := &slots[1]
				require.True(t, atomic.CompareAndSwapUint64(&slot.Ticket, ticket, ticket+1))
				slot.StartedMs, err = objectshm.MonotonicMillis()
				require.NoError(t, err)
				finish := func() {
					t.Helper()
					// The fixture has no traffic since the last complete native sample.
					slot.CompletedMs, err = objectshm.MonotonicMillis()
					require.NoError(t, err)
					slot.Valid = 1
					require.True(t, atomic.CompareAndSwapUint64(&slot.Ticket, ticket+1, ticket+2))
				}
				if scenario == "resume_running" {
					require.ErrorContains(t, <-done, "WLC sample still running")
					require.NoError(t, request.Err())
					waiting := read()
					require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, waiting.VsState.Wlc.Availability)
					require.Equal(t, before.VsState.Publication, waiting.VsState.Publication)
					require.Equal(t, before.Reals[0].GetSelectorWeight(), waiting.Reals[0].GetSelectorWeight())
					require.ErrorContains(t, publisher.RecomputeWLC(ctx), "WLC sample still running")
					require.True(t, proto.Equal(waiting, read()))
					require.Equal(t, ticket+1, atomic.LoadUint64(&slot.Ticket))
					finish()
					require.NoError(t, publisher.RecomputeWLC(ctx))
					after := read()
					require.NotEqual(t, before.VsState.Wlc.SampleId, after.VsState.Wlc.SampleId)
					require.Equal(t, before.VsState.Publication, after.VsState.Publication)
					require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FRESH, after.VsState.Wlc.Freshness)
					return
				}
				if scenario == "slow_running" {
					<-time.After(1200 * time.Millisecond)
					for range 2 {
						select {
						case early := <-done:
							t.Fatalf("claimed request ended before completion: %v", early)
						default:
						}
						retry, stop := context.WithTimeout(ctx, 200*time.Millisecond)
						err := publisher.RecomputeWLC(retry)
						stop()
						require.ErrorContains(t, err, "incomplete WLC observation")
						require.Equal(t, ticket+1, atomic.LoadUint64(&slot.Ticket))
						require.Equal(t, ticket+2, atomic.LoadUint64(&slots[0].Ticket))
						require.True(t, proto.Equal(before, read()))
					}
					finish()
					err = <-done
					after := read()
					t.Logf("serial=%d duration=%dms err=%v freshness=%s", ticket>>2, slot.CompletedMs-slot.StartedMs, err, after.VsState.Wlc.Freshness)
					require.NoError(t, err)
					require.NotEqual(t, before.VsState.Wlc.SampleId, after.VsState.Wlc.SampleId)
					require.Equal(t, before.VsState.Publication, after.VsState.Publication)
					require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FRESH, after.VsState.Wlc.Freshness)
					require.NotEmpty(t, after.VsState.Wlc.ConfirmationId)
					return
				}
				cancel()
				require.ErrorIs(t, <-done, context.Canceled)
				require.True(t, proto.Equal(before, read()))
				if scenario == "busy_after_cancel" {
					for idx := range 3 {
						err = publisher.RecomputeWLC(ctx)
						require.Error(t, err)
						require.Equal(t, ticket+1, atomic.LoadUint64(&slot.Ticket))
						require.Equal(t, ticket+2, atomic.LoadUint64(&slots[0].Ticket))
						page := read()
						t.Logf("retry=%d serial=%d RUNNING freshness=%s weightA=%d publicationChanged=%t", idx+1, ticket>>2, page.VsState.Wlc.Freshness, page.Reals[0].GetSelectorWeight(), !bytes.Equal(before.VsState.Publication, page.VsState.Publication))
					}
				}
				prior := read()
				finish()
				require.True(t, proto.Equal(prior, read()), "late reply must not publish")
				require.True(t, proto.Equal(before, prior), "busy polls must not charge invalid attempts")
			})
			require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FRESH, sample(complete).VsState.Wlc.Freshness)
			if issued != 0 {
				require.Equal(t, issued+1, lastSerial, "%s: busy polls must not consume serials", scenario)
			}
		}
		// A second ring writer invalidates the association with the saved builder.
		current, err := dataplane.Instance().Pin()
		require.NoError(t, err)
		defer current.Release()
		live := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(current.LookupObject(objectshm.VirtualServiceObjectType, entry.Name)))
		atomic.AddUint32(&live.VirtualService.RealRing.Sequence, 2)
		unknown := read()
		require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, unknown.VsState.Wlc.Availability)
		require.Nil(t, unknown.Reals[0].SelectorWeight)
		require.NoError(t, publisher.RecomputeWLC(ctx))
		rebuilt := read()
		require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FALLBACK, rebuilt.VsState.Wlc.Freshness)
		require.EqualValues(t, 2, rebuilt.Reals[0].GetSelectorWeight())
		require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FRESH, sample(complete).VsState.Wlc.Freshness)

		checkReady := func(page *pb.VsStatusPage, expected bool) {
			t.Helper()
			var scopes []pb.ReadinessScope
			for _, group := range page.VsState.Readiness {
				if group.Scope == pb.ReadinessScope_READINESS_SCOPE_WLC || group.Scope == pb.ReadinessScope_READINESS_SCOPE_SERVING {
					scopes = append(scopes, group.Scope)
					require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
					require.NotNil(t, group.Ready)
					if group.GetReady() != expected {
						t.Errorf("WLC ready=%t, want %t after serial %d", group.GetReady(), expected, lastSerial)
					}
				}
			}
			require.ElementsMatch(t, []pb.ReadinessScope{pb.ReadinessScope_READINESS_SCOPE_WLC, pb.ReadinessScope_READINESS_SCOPE_SERVING}, scopes)
		}
		// A new UDP pin changes the result without changing the WLC input generation.
		rejectUpdate := func(port layers.UDPPort) *pb.VsStatusPage {
			t.Helper()
			switch destination := packet(port); destination {
			case "192.0.2.1":
				expectedCounts[0]++
			case "192.0.2.2":
				expectedCounts[1]++
			default:
				t.Fatalf("unexpected WLC destination %s", destination)
			}
			active := read()
			checkReady(active, true)
			ring := activeRing()
			refuse.Store(true)
			failed := observeSample(refusedActivation)
			require.True(t, proto.Equal(active.VsState.Wlc, during.VsState.Wlc))
			require.Equal(t, active.VsState.Publication, during.VsState.Publication)
			checkReady(during, true)
			require.Equal(t, ring, activeRing())
			require.Equal(t, active.VsState.Publication, failed.VsState.Publication)
			prior, retained := active.VsState.Wlc, failed.VsState.Wlc
			require.Equal(t, prior.InputPublication, retained.InputPublication)
			require.Equal(t, prior.ResultPublication, retained.ResultPublication)
			require.Equal(t, prior.SampleId, retained.SampleId)
			require.Equal(t, prior.ConfirmationId, retained.ConfirmationId)
			for idx := range active.Reals {
				require.Equal(t, active.Reals[idx].SelectorWeight, during.Reals[idx].SelectorWeight)
				require.Equal(t, active.Reals[idx].SelectorWeight, failed.Reals[idx].SelectorWeight)
			}
			t.Logf("refused serial %d with counts %v retained the active ring and sample", lastSerial, expectedCounts)
			checkReady(failed, false)
			return failed
		}
		accepted, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: ref.Name})
		require.NoError(t, err)
		failed := rejectUpdate(12350)
		retried := sample(complete)
		checkReady(retried, true)
		require.NotEqual(t, failed.VsState.Publication, retried.VsState.Publication)
		require.Equal(t, retried.VsState.Publication, retried.VsState.Wlc.ResultPublication)
		require.Equal(t, failed.VsState.Wlc.InputPublication, retried.VsState.Wlc.InputPublication)
		require.NotEqual(t, failed.VsState.Wlc.SampleId, retried.VsState.Wlc.SampleId)
		require.Empty(t, retried.VsState.Wlc.ConfirmationId)
		// With power 100 the sixth pin gives A weight 2 at 3:3 or 67 at 2:4.
		expectedWeight := uint32(2)
		if expectedCounts[0] == 2 {
			expectedWeight = 67
		}
		require.Equal(t, expectedWeight, retried.Reals[0].GetSelectorWeight())
		require.EqualValues(t, 2, retried.Reals[1].GetSelectorWeight())
		t.Logf("fresh retry serial %d published %d/2/0", lastSerial, expectedWeight)
		equal := sample(complete)
		require.Equal(t, retried.VsState.Publication, equal.VsState.Publication)
		require.NotEmpty(t, equal.VsState.Wlc.ConfirmationId)

		// A valid sample resets both preceding misses even if activation fails.
		for range 2 {
			checkReady(sample(missingWorker), true)
		}
		failed = rejectUpdate(12351)
		for idx := range 3 {
			if idx == 2 {
				ring := activeRing()
				refuse.Store(true)
				retained := sample(missingWorker)
				require.Equal(t, ring, activeRing())
				require.False(t, refuse.Load())
				checkReady(retained, false)
				require.Equal(t, failed.VsState.Publication, retained.VsState.Publication)
				require.Equal(t, failed.VsState.Wlc.SampleId, retained.VsState.Wlc.SampleId)
			}
			page := sample(missingWorker)
			checkReady(page, false)
			t.Logf("miss %d after failed activation: %s", idx+1, page.VsState.Wlc.Freshness)
			if idx < 2 {
				require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_DEGRADED, page.VsState.Wlc.Freshness)
				require.Equal(t, failed.VsState.Publication, page.VsState.Publication)
			} else {
				require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FALLBACK, page.VsState.Wlc.Freshness)
				require.NotEqual(t, failed.VsState.Publication, page.VsState.Publication)
			}
		}
		recovered := sample(complete)
		checkReady(recovered, true)
		require.Equal(t, pb.WlcFreshness_WLC_FRESHNESS_FRESH, recovered.VsState.Wlc.Freshness)
		after, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: ref.Name})
		require.NoError(t, err)
		require.True(t, proto.Equal(accepted, after))
		return
	}
	t.Fatal("missing published service")
}
