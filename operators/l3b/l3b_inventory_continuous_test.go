//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type delayedOrder struct {
	pb.L3BServiceClient
	onRead    func(context.Context, string)
	readError error
	pauseName string
	blocked   atomic.Bool
	attempts  atomic.Int32
	expire    bool
	foreign   bool
	export    atomic.Pointer[[]byte]
	exported  chan struct{}
	release   chan struct{}
}

func (m *delayedOrder) GetService(ctx context.Context, req *pb.GetServiceRequest, opts ...grpc.CallOption) (*pb.GetServiceResponse, error) {
	if m.onRead != nil && (req.Name == "extra" || req.Name == m.pauseName) {
		m.onRead(ctx, req.Name)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	if m.readError != nil && req.Name == "extra" {
		return nil, m.readError
	}
	return m.L3BServiceClient.GetService(ctx, req, opts...)
}

func (m *delayedOrder) GetVirtualService(ctx context.Context, req *pb.GetVirtualServiceRequest, opts ...grpc.CallOption) (*pb.GetVirtualServiceResponse, error) {
	if m.onRead != nil {
		m.onRead(ctx, req.Name)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	return m.L3BServiceClient.GetVirtualService(ctx, req, opts...)
}

// Test_Process_InventoryResume verifies that cancellation retries the first
// unfinished service, but a new snapshot starts from the beginning.
func Test_Process_InventoryResume(t *testing.T) {
	fixture := newInventoryGateway(t)
	fixture.publish("A1", "B1")
	path := fixture.config.Services
	desired := strings.TrimPrefix(string(inventoryBytes(t, path+".source")), "version: 1\n")
	publish := func(version uint64, body string) {
		t.Helper()
		data := fmt.Appendf(nil, "version: %d\n%s", version, body)
		require.NoError(t, os.WriteFile(path+".source", data, 0600))
		require.NoError(t, op.PublishServicesSnapshot(path, path+".source", version-1, version, sha256.Sum256(data)))
	}
	publish(2, "parents: [{name: extra, policy_ref: {source: test, key: allow}}]\nservices: []\nbinding_order: {}\nmodules: {}\nvirtual_services: {}\n")
	require.NoError(t, deletionPass(fixture.ctx, fixture, fixture.client))
	publish(3, desired)
	fixture.config.Owner++
	fixture.config.Timeout = 15 * time.Second
	client := &delayedOrder{L3BServiceClient: fixture.client}
	runner := op.NewProcess(fixture.config, client)
	release, err := runner.Claim()
	require.NoError(t, err)
	defer release()
	pass := func(interrupt string, expected ...string) {
		t.Helper()
		ctx, cancel := context.WithCancel(fixture.ctx)
		defer cancel()
		var reads []string
		client.onRead = func(_ context.Context, name string) {
			if len(reads) == 0 || reads[len(reads)-1] != name {
				reads = append(reads, name)
			}
			if name == interrupt {
				cancel()
			}
		}
		err := runner.ReconcileOnce(ctx)
		if interrupt != "" {
			require.ErrorIs(t, err, context.Canceled)
		} else {
			require.NoError(t, err)
		}
		require.Equal(t, expected, reads)
	}
	pass("B1", "A1", "B1")
	pass("test", "B1", "test")
	pass("extra", "test", "extra")
	require.NotNil(t, fixture.check())
	pass("", "extra")
	_, err = fixture.client.GetService(fixture.ctx, &pb.GetServiceRequest{Name: "extra"})
	require.Equal(t, codes.NotFound, status.Code(err))
	pass("B1", "test", "A1", "B1")
	pass("", "B1")
	pass("B1", "test", "A1", "B1")
	publish(4, desired)
	pass("", "test", "A1", "B1")
	client.onRead = nil
	fixture.config.ConfigMaxExportBytes = 1
	require.ErrorIs(t, runner.ReconcileOnce(fixture.ctx), op.ErrIncomplete)
}

func Test_Process_RetirementResume(t *testing.T) {
	f := newInventoryGateway(t)
	f.publish("A1", "A2", "A3", "B1")
	f.config.Owner++
	client := &delayedOrder{L3BServiceClient: f.client}
	runner := op.NewProcess(f.config, client)
	release, err := runner.Claim()
	require.NoError(t, err)
	defer release()
	require.NoError(t, runner.ReconcileOnce(f.ctx))
	f.publish("A1", "B1")
	interrupt := func(at string, expected ...string) {
		t.Helper()
		ctx, cancel := context.WithCancel(f.ctx)
		defer cancel()
		var reads []string
		client.onRead = func(_ context.Context, name string) {
			if len(reads) == 0 || reads[len(reads)-1] != name {
				reads = append(reads, name)
			}
			if name == at {
				cancel()
			}
		}
		require.ErrorIs(t, runner.ReconcileOnce(ctx), context.Canceled)
		require.Equal(t, expected, reads)
	}
	interrupt("A3", "A2", "A3")
	interrupt("test", "A3", "test")
	f.publish("A1", "B1")
	interrupt("test", "A2", "A3", "test")
	client.onRead = nil
	require.NoError(t, runner.ReconcileOnce(f.ctx))
	for _, name := range []string{"A2", "A3"} {
		_, err := deletionVersion(f, name)
		require.Equal(t, codes.NotFound, status.Code(err))
	}
}

func (m *delayedOrder) GetModuleConfig(ctx context.Context, req *pb.GetModuleConfigRequest, opts ...grpc.CallOption) (*pb.GetModuleConfigResponse, error) {
	if m.onRead != nil {
		m.onRead(ctx, req.Name)
		if err := ctx.Err(); err != nil {
			return nil, err
		}
	}
	reply, err := m.L3BServiceClient.GetModuleConfig(ctx, req, opts...)
	if body := m.export.Load(); err == nil && body != nil {
		reply.Page.Chunk = *body
		reply.Page.TotalBytes = uint64(len(*body))
		select {
		case m.exported <- struct{}{}:
		default:
		}
		select {
		case <-m.release:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
	return reply, err
}

func (m *delayedOrder) UpdateModuleConfig(ctx context.Context, req *pb.UpdateModuleConfigRequest, opts ...grpc.CallOption) (*pb.UpdateModuleConfigResponse, error) {
	if m.blocked.Load() {
		m.attempts.Add(1)
		return nil, status.Error(codes.Unavailable, "order pending")
	}
	return m.L3BServiceClient.UpdateModuleConfig(ctx, req, opts...)
}

func Test_Gateway_L3BDelayedOrder(t *testing.T) {
	for _, name := range []string{"apply", "expire", "foreign after retiring"} {
		t.Run(name, func(t *testing.T) {
			fixture := newInventoryGateway(t)
			via := &delayedOrder{L3BServiceClient: fixture.client, expire: name == "expire", foreign: name == "foreign after retiring"}
			if via.foreign {
				checkInventoryTransition(t, fixture, via, nil, "A1", "B1")
				return
			}
			checkInventoryTransition(t, fixture, via, nil, "A2", "B1", "A1")
		})
	}
}

// Test_Gateway_L3BInventoryContinuous verifies that a lost withdrawal reply
// delays the new group while its neighbour keeps renewing the same lease.
func Test_Gateway_L3BInventoryContinuous(t *testing.T) {
	t.Run("replace A2 with A3", func(t *testing.T) {
		checkContinuousInventory(t, "A1", "B1", "A3")
	})
	t.Run("remove A2 and retain A1", func(t *testing.T) {
		checkContinuousInventory(t, "A1", "B1")
	})
}

// checkContinuousInventory starts with no objects or static bindings and
// keeps one owner from the initial withdrawals through recovery.
func checkContinuousInventory(t *testing.T, next ...string) {
	t.Helper()
	fixture := newInventoryGateway(t)
	checkInventoryTransition(t, fixture, fixture.client, nil, next...)
}

// checkInventoryTransition lets a failed creation recover only after B renews
// while A is withdrawn and the module contains B alone.
func checkInventoryTransition(t *testing.T, fixture inventoryGateway, via pb.L3BServiceClient, recoverOnRenew func() bool, next ...string) {
	t.Helper()
	const group = "192.0.2.20/32"
	const neighbour = "192.0.2.21/32"
	config, client := fixture.config, fixture.client
	config.Owner = 1
	fixture.publish("A1", "B1", "A2")
	fixture.runACL(t)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: config.Socket, Net: "unix"})
	require.NoError(t, err)

	// Capture attempted writes, including rejected ones invisible in exports.
	var changing, acknowledged atomic.Bool
	var removal, admission atomic.Pointer[pb.UpdateModuleConfigRequest]
	observed := readmitClient{L3BServiceClient: via, before: func(request *pb.UpdateModuleConfigRequest) {
		if !changing.Load() {
			return
		}
		if !acknowledged.Load() {
			members := request.GetConfig().GetServices().GetMembers()
			if len(members) != 1 || members[0].GetService().GetName() != "parent" || len(request.Config.ExcludedVips) == 0 || !removal.CompareAndSwap(nil, proto.CloneOf(request)) {
				t.Errorf("unexpected module write before withdrawal confirmation: %v", request)
			}
		} else if !admission.CompareAndSwap(nil, proto.CloneOf(request)) {
			t.Errorf("duplicate readmission: %v", request)
		}
	}}
	ctx, cancel := context.WithCancel(fixture.ctx)
	done := make(chan struct{})
	var failure error
	resume := make(chan struct{})
	if delay, ok := via.(*delayedOrder); ok && delay.foreign {
		delay.exported = make(chan struct{}, 1)
		delay.release = make(chan struct{})
		_, original, err := config.Snapshot()
		require.NoError(t, err)
		// Publication drains old readers. Hold the new reads until the foreign export is installed.
		delay.onRead = func(readCtx context.Context, _ string) {
			if !delay.blocked.Load() {
				return
			}
			_, current, err := config.Snapshot()
			if err != nil {
				t.Errorf("read inventory at publication barrier: %v", err)
				cancel()
				return
			}
			if current.Version() != original.Version() {
				select {
				case <-resume:
				case <-readCtx.Done():
				}
				if ctx.Err() == nil && readCtx.Err() != nil {
					t.Errorf("inventory read expired at publication barrier: %v", readCtx.Err())
				}
			}
		}
	}
	go func() {
		defer close(done)
		failure = op.NewProcess(config, observed).Run(ctx)
	}()
	defer func() {
		cancel()
		listener.Close()
		<-done
	}()

	// Only the changed VIP's socket stays open during the lost reply.
	receive := func(phase string) (*net.UnixConn, op.RouteCommand) {
		t.Helper()
		for {
			select {
			case <-done:
				t.Fatalf("operator stopped during %s: %v", phase, failure)
			default:
			}
			require.NoError(t, fixture.ctx.Err(), "%s", phase)
			require.NoError(t, listener.SetDeadline(time.Now().Add(config.Interval)))
			connection, err := listener.AcceptUnix()
			if errors.Is(err, os.ErrDeadlineExceeded) {
				continue
			}
			require.NoError(t, err, "%s", phase)
			t.Cleanup(func() { connection.Close() })
			require.NoError(t, connection.SetDeadline(time.Now().Add(2*config.Timeout)))
			var command op.RouteCommand
			err = json.NewDecoder(connection).Decode(&command)
			if ctx.Err() != nil && errors.Is(err, io.EOF) {
				connection.Close()
				continue
			}
			require.NoError(t, err, "%s", phase)
			require.Equal(t, config.Owner, command.Owner)
			require.Contains(t, []string{group, neighbour}, command.VIP)
			return connection, command
		}
	}
	confirm := func(connection *net.UnixConn, command op.RouteCommand) {
		t.Helper()
		require.Equal(t, "withdraw", command.Action)
		require.NoError(t, json.NewEncoder(connection).Encode(command.WithdrawalID))
		require.NoError(t, connection.Close())
	}
	initial := map[string]op.WithdrawalID{}
	for len(initial) < 2 {
		connection, command := receive("startup withdrawal")
		require.EqualValues(t, 1, command.Serial)
		initial[command.VIP] = command.WithdrawalID
		confirm(connection, command)
	}
	// The route loops can start before the inventory writer creates the module.
	for {
		_, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "test"})
		if status.Code(err) != codes.NotFound {
			require.NoError(t, err)
			break
		}
		select {
		case <-done:
			t.Fatalf("operator stopped before module creation: %v", failure)
		case <-ctx.Done():
			t.Fatal(ctx.Err())
		case <-time.After(config.Interval):
		}
	}
	fixture.check()
	healthPipeline(t, fixture.dataplane)
	for _, name := range []string{"A1", "A2", "B1"} {
		fixture.health(name)
	}
	original := fixture.read("B1")
	last := map[string]op.RouteCommand{}
	observe := func(command op.RouteCommand) {
		t.Helper()
		previous, live := last[command.VIP]
		if live {
			require.Equal(t, "renew", command.Action, "%+v", command)
			require.Equal(t, previous.WithdrawalID, command.WithdrawalID)
		} else {
			require.Equal(t, "announce", command.Action, "%+v", command)
			require.Equal(t, initial[command.VIP], command.WithdrawalID)
		}
		var now unix.Timespec
		require.NoError(t, unix.ClockGettime(unix.CLOCK_BOOTTIME, &now))
		require.Greater(t, command.Until, time.Duration(now.Nano()), "%+v", command)
		require.Greater(t, command.Ready, previous.Ready)
		if live {
			require.Less(t, time.Duration(now.Nano()), previous.Until, "lease gap for %s", command.VIP)
			require.Greater(t, command.Until, previous.Until)
		}
		last[command.VIP] = command
	}
	for len(last) < 2 {
		connection, command := receive("cold admission")
		connection.Close()
		observe(command)
	}
	full := fixture.check("A1", "B1", "A2")
	if delay, ok := via.(*delayedOrder); ok {
		drain := func(wait time.Duration, latest time.Duration) {
			t.Helper()
			require.NoError(t, listener.SetDeadline(time.Now().Add(wait)))
			for {
				conn, err := listener.AcceptUnix()
				if errors.Is(err, os.ErrDeadlineExceeded) {
					break
				}
				require.NoError(t, err)
				var cmd op.RouteCommand
				err = json.NewDecoder(conn).Decode(&cmd)
				conn.Close()
				require.NoError(t, err)
				if latest != 0 {
					require.LessOrEqual(t, cmd.Until, latest)
				}
				observe(cmd)
			}
		}

		delay.blocked.Store(true)
		fixture.publish(next...)
		if delay.foreign {
			drain(config.Interval, 0)
			// A2 is still owned but retiring. The following X1 is not owned.
			body, err := pb.EncodeModuleConfigExport(&pb.ModuleConfig{
				Name: "test", Metadata: new("shared"),
				Services: &pb.ServiceList{}, Confirmed: &pb.BindingList{Members: []*pb.ObjectRef{
					fixture.refs["A2"], {Name: "X1", Incarnation: fixture.refs["A2"].Incarnation},
					fixture.refs["A1"], fixture.refs["B1"],
				}},
			})
			require.NoError(t, err)
			delay.export.Store(&body)
			close(resume)
			select {
			case <-delay.exported:
			case <-time.After(config.Timeout):
				t.Fatal("foreign export was not requested")
			}
			// A queued withdrawal of B cannot have been caused by the held reply.
			drain(config.Interval, 0)
			close(delay.release)
			for {
				conn, cmd := receive("foreign binding")
				if cmd.Action == "withdraw" {
					confirm(conn, cmd)
					if cmd.VIP == neighbour {
						var now unix.Timespec
						require.NoError(t, unix.ClockGettime(unix.CLOCK_BOOTTIME, &now))
						require.Less(t, time.Duration(now.Nano()), last[neighbour].Until)
						return
					}
				} else {
					conn.Close()
					require.Equal(t, group, cmd.VIP)
				}
			}
		}
		var published unix.Timespec
		require.NoError(t, unix.ClockGettime(unix.CLOCK_BOOTTIME, &published))
		require.Eventually(t, func() bool { return delay.attempts.Load() >= 2 }, 3*time.Second, config.Interval)
		ip := &layers.IPv4{Version: 4, TTL: 64, SrcIP: net.IPv4(10, 0, 0, 1), DstIP: net.IPv4(192, 0, 2, 20), Protocol: layers.IPProtocolUDP}
		udp := &layers.UDP{SrcPort: 12000, DstPort: 801}
		require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
		buf := gopacket.NewSerializeBuffer()
		eth := &layers.Ethernet{SrcMAC: make(net.HardwareAddr, 6), DstMAC: make(net.HardwareAddr, 6), EthernetType: layers.EthernetTypeIPv4}
		require.NoError(t, gopacket.SerializeLayers(buf, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}, eth, ip, udp, gopacket.Payload("udp")))
		result, err := fixture.dataplane.Round(0, 0, buf.Bytes())
		require.NoError(t, err)
		require.Len(t, result.Output, 1)
		drain(3*config.Interval, time.Duration(published.Nano())+config.Lease)
		delay.blocked.Store(delay.expire)
		seen := map[string]bool{}
		for len(seen) < 2 {
			connection, cmd := receive("pending order")
			if delay.expire {
				var now unix.Timespec
				require.NoError(t, unix.ClockGettime(unix.CLOCK_BOOTTIME, &now))
				require.GreaterOrEqual(t, time.Duration(now.Nano()), last[cmd.VIP].Until)
				confirm(connection, cmd)
			} else {
				connection.Close()
				observe(cmd)
			}
			seen[cmd.VIP] = true
		}
		if !delay.expire {
			fixture.check(next...)
		}
		return
	}
	changing.Store(true)
	fixture.publish(next...)

	// An emergency withdrawal may arrive before the block. Lose every reply
	// until the entire old group is absent and the new one can pass quorum.
	var pending op.RouteCommand
	var blocked *pb.AcceptedVersion
	var silent *net.UnixConn
	var renewals int
	for {
		connection, command := receive("withdrawal retry")
		if command.VIP == neighbour {
			connection.Close()
			observe(command)
			if recoverOnRenew != nil && pending.Action == "withdraw" && recoverOnRenew() {
				recoverOnRenew = nil
			}
			if silent != nil {
				renewals++
			}
			continue
		}
		if pending.Action == "" && command.Action == "renew" {
			connection.Close()
			observe(command)
			continue
		}
		require.Equal(t, "withdraw", command.Action)
		if pending.Action == "" {
			pending = command
			require.Equal(t, initial[group].Serial+1, pending.Serial)
		} else {
			require.Equal(t, pending, command)
		}
		if recoverOnRenew != nil {
			connection.Close()
			continue
		}
		if blocked == nil {
			connection.Close()
			_, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: "A2"})
			if err == nil {
				continue
			}
			require.Equal(t, codes.NotFound, status.Code(err))
			blocked = fixture.check("B1")
			require.Equal(t, full.Incarnation, blocked.Incarnation)
			require.NotEqual(t, full.Token, blocked.Token)
			require.Equal(t, full.Token, removal.Load().GetExpectedToken())
			if len(next) == 3 {
				created, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: "A3"})
				if status.Code(err) == codes.NotFound {
					blocked = nil
					continue
				}
				require.NoError(t, err)
				// The replacement is created disabled and enabled in a later RPC.
				_, _, states, err := pb.DecodeVirtualServiceExport(created.Page.Chunk)
				require.NoError(t, err)
				if len(states) != 2 || !*states[0].AdminEnabled && !*states[1].AdminEnabled {
					blocked = nil
					continue
				}
				fixture.health("A3")
			}
			continue
		}
		require.True(t, proto.Equal(blocked, fixture.check("B1")))
		if silent == nil {
			silent = connection
			defer silent.Close()
			continue
		}
		// The operator closed the silent attempt at its own deadline.
		require.NoError(t, silent.SetReadDeadline(time.Now().Add(config.Interval)))
		trailing, err := io.ReadAll(io.LimitReader(silent, 2))
		require.NoError(t, err)
		require.Contains(t, []string{"", "\n"}, string(trailing))
		require.GreaterOrEqual(t, renewals, 2, "B stopped while A waited for its reply")
		require.Nil(t, admission.Load())
		require.NoError(t, json.NewEncoder(connection).Encode(command.WithdrawalID))
		acknowledged.Store(true)
		require.NoError(t, connection.Close())
		break
	}
	previous := last[group]
	delete(last, group)
	initial[group] = pending.WithdrawalID
	var renewed bool
	for !renewed || last[group].Action != "renew" {
		connection, command := receive("readmission")
		connection.Close()
		observe(command)
		if command.VIP == group && command.Action == "announce" {
			require.Greater(t, command.Ready, previous.Ready)
			restored := fixture.check(next...)
			require.Equal(t, full.Incarnation, restored.Incarnation)
			require.NotEqual(t, blocked.Token, restored.Token)
			request := admission.Load()
			require.Equal(t, blocked.Token, request.GetExpectedToken())
			require.NotEmpty(t, request.GetExpectedPublication())
			require.Positive(t, request.GetAdmitBeforeMs())
		}
		if command.VIP == neighbour && len(last) == 2 {
			renewed = true
		}
	}
	require.True(t, proto.Equal(original, fixture.read("B1")))
	cancel()
	for len(last) != 0 {
		connection, command := receive("shutdown")
		if command.Action == "renew" {
			connection.Close()
			observe(command)
			continue
		}
		require.Equal(t, last[command.VIP].Serial+1, command.Serial)
		confirm(connection, command)
		delete(last, command.VIP)
	}
	<-done
	require.NoError(t, failure)
}
