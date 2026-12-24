//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type slowCreation struct {
	pb.L3BServiceClient
	timeouts atomic.Int32
	resume   atomic.Bool
}

func (m *slowCreation) CreateVirtualService(ctx context.Context, request *pb.CreateVirtualServiceRequest, options ...grpc.CallOption) (*pb.CreateVirtualServiceResponse, error) {
	if request.GetVs().GetName() == "A3" && !m.resume.Load() {
		<-ctx.Done()
		if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			m.timeouts.Add(1)
		}
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	return m.L3BServiceClient.CreateVirtualService(ctx, request, options...)
}

// Test_Gateway_L3BSlowCreation verifies that B renews across repeated
// creation timeouts and A recovers after the replacement becomes available.
func Test_Gateway_L3BSlowCreation(t *testing.T) {
	fixture := newInventoryGateway(t)
	via := &slowCreation{L3BServiceClient: fixture.client}
	var observed int32
	checkInventoryTransition(t, fixture, via, func() bool {
		count := via.timeouts.Load()
		if count == observed {
			return false
		}
		require.Equal(t, observed+1, count, "missed B renewal between timeouts")
		observed = count
		fixture.check("B1")
		if count < 3 {
			return false
		}
		via.resume.Store(true)
		return true
	}, "A1", "B1", "A3")
	require.EqualValues(t, 3, observed)
}

type lostModuleDeletion struct {
	pb.L3BServiceClient
	deleted   atomic.Pointer[pb.DeleteModuleConfigRequest]
	replayed  atomic.Bool
	confirmed atomic.Bool
	early     atomic.Bool
}

func (m *lostModuleDeletion) DeleteModuleConfig(ctx context.Context, request *pb.DeleteModuleConfigRequest, options ...grpc.CallOption) (*pb.DeleteModuleConfigResponse, error) {
	if m.deleted.Load() != nil {
		m.replayed.Store(true)
	}
	result, err := m.L3BServiceClient.DeleteModuleConfig(ctx, request, options...)
	if err == nil && m.deleted.CompareAndSwap(nil, request) {
		return nil, status.Error(codes.Unavailable, "lost committed module deletion")
	}
	return result, err
}

func (m *lostModuleDeletion) UpdateModuleConfig(ctx context.Context, request *pb.UpdateModuleConfigRequest, options ...grpc.CallOption) (*pb.UpdateModuleConfigResponse, error) {
	if m.deleted.Load() != nil && !m.confirmed.Load() {
		for _, member := range request.GetConfig().GetServices().Items() {
			if member.GetService().GetName() != "parent" || len(request.Config.ExcludedVips) == 0 {
				m.early.Store(true)
			}
		}
	}
	return m.L3BServiceClient.UpdateModuleConfig(ctx, request, options...)
}

// Test_Gateway_L3BModuleLifecycle verifies that recreating an entire module
// cannot bypass a pending withdrawal or strand the other VIP.
func Test_Gateway_L3BModuleLifecycle(t *testing.T) {
	t.Run("unlink after withdrawals", func(t *testing.T) { checkModuleLifecycle(t, false) })
	t.Run("unlink before removal", func(t *testing.T) { checkModuleLifecycle(t, true) })
}

// checkModuleLifecycle uses one operator from initial admission through recreation.
func checkModuleLifecycle(t *testing.T, detachFirst bool) {
	t.Helper()
	const group = "192.0.2.20/32"
	const neighbour = "192.0.2.21/32"
	fixture := newInventoryGateway(t)
	config, client := fixture.config, fixture.client
	config.Owner = 1
	fixture.publish("A1", "B1")
	fixture.runACL(t)
	require.NoError(t, runInventoryFixture(fixture.ctx, config, client))
	healthPipeline(t, fixture.dataplane)
	fixture.health("A1")
	fixture.health("B1")
	oldA, oldB := fixture.refs["A1"], fixture.refs["B1"]
	wire := func(active bool) {
		t.Helper()
		modules := []cpconfig.ChainModuleConfig{{Type: "forward", Name: "sink"}}
		if active {
			modules = append([]cpconfig.ChainModuleConfig{{Type: "l3b", Name: "test"}}, modules...)
		}
		chain := cpconfig.ChainConfig{Name: "test", Modules: modules}
		function := cpconfig.FunctionConfig{Name: "test", Chains: []cpconfig.FunctionChainConfig{{Chain: chain, Weight: 1}}}
		require.NoError(t, cpconfig.UpdateFunctions(fixture.dataplane.Instance(), []cpconfig.FunctionConfig{function}, cpconfig.WithDelivery(fixture.dataplane.Deliver)))
	}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: config.Socket, Net: "unix"})
	require.NoError(t, err)
	config.Owner++
	ctx, cancel := context.WithCancel(fixture.ctx)
	via := &lostModuleDeletion{L3BServiceClient: client}
	done := make(chan struct{})
	var failure error
	go func() {
		defer close(done)
		failure = op.NewProcess(config, via).Run(ctx)
	}()
	defer func() {
		cancel()
		listener.Close()
		<-done
	}()
	last := map[string]op.RouteCommand{}
	var removed, restored, reconnect bool
	var withdrawals int
	var full *pb.AcceptedVersion
	for {
		select {
		case <-done:
			require.NoError(t, failure)
			require.ErrorIs(t, ctx.Err(), context.Canceled)
			require.False(t, via.replayed.Load())
			require.False(t, via.early.Load())
			return
		default:
		}
		require.NoError(t, fixture.ctx.Err(), "last commands: %+v", last)
		require.NoError(t, listener.SetDeadline(time.Now().Add(config.Interval)))
		connection, err := listener.AcceptUnix()
		if err != nil && !errors.Is(err, os.ErrDeadlineExceeded) {
			t.Fatal(err)
		}
		if connection != nil {
			require.NoError(t, connection.SetDeadline(time.Now().Add(config.Timeout)))
			var command op.RouteCommand
			err = json.NewDecoder(connection).Decode(&command)
			if ctx.Err() != nil && errors.Is(err, io.EOF) {
				connection.Close()
				continue
			}
			require.NoError(t, err)
			require.Contains(t, []string{group, neighbour}, command.VIP)
			require.Equal(t, config.Owner, command.Owner)
			previous := last[command.VIP]
			if command.Action == "withdraw" {
				if previous.Action == "withdraw" {
					require.Equal(t, previous, command)
				} else {
					require.Equal(t, previous.Serial+1, command.Serial)
					if command.Serial == 2 {
						require.True(t, removed)
						var now unix.Timespec
						require.NoError(t, unix.ClockGettime(unix.CLOCK_BOOTTIME, &now))
						require.Less(t, time.Duration(now.Nano()), previous.Until, "withdrawal waited for expiry: %s", command.VIP)
					}
				}
				hold := command.VIP == group && command.Serial == 2
				if hold {
					withdrawals++
					if reconnect && last[neighbour].Serial == 2 && last[neighbour].Action == "renew" {
						fixture.check("B1")
						require.Greater(t, withdrawals, 1)
						via.confirmed.Store(true)
						hold = false
					}
				}
				if !hold {
					require.NoError(t, json.NewEncoder(connection).Encode(command.WithdrawalID))
				}
			} else {
				require.Equal(t, previous.WithdrawalID, command.WithdrawalID)
				if previous.Action == "withdraw" {
					require.Equal(t, "announce", command.Action)
				} else {
					require.Equal(t, "renew", command.Action)
				}
				require.Greater(t, command.Ready, previous.Ready)
				if command.Serial == 2 {
					require.True(t, reconnect)
					require.True(t, command.VIP == neighbour || via.confirmed.Load())
				}
			}
			connection.Close()
			last[command.VIP] = command
		}
		if ctx.Err() != nil {
			continue
		}
		bothRenew := last[group].Action == "renew" && last[neighbour].Action == "renew"
		switch {
		case !removed && bothRenew:
			full = fixture.check("A1", "B1")
			if detachFirst {
				wire(false)
			}
			fixture.publish()
			removed = true
		case removed && !restored && withdrawals != 0 && last[neighbour].Serial == 2:
			if !detachFirst {
				checkAcceptedModule(t, client, &pb.ModuleConfig{
					Name: "test", Metadata: new("shared"), Services: pb.NewServiceList(nil), Confirmed: &pb.BindingList{},
					ExcludedVips: [][]byte{{192, 0, 2, 20}, {192, 0, 2, 21}},
				})
				wire(false)
				detachFirst = true
			}
			if via.deleted.Load() == nil {
				continue
			}
			_, err := client.GetService(ctx, &pb.GetServiceRequest{Name: "parent"})
			if err == nil {
				continue
			}
			require.Equal(t, codes.NotFound, status.Code(err))
			_, err = client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "test"})
			require.Equal(t, codes.NotFound, status.Code(err))
			require.NotEqual(t, full.Token, via.deleted.Load().ExpectedToken)
			fixture.publish("A1", "B1")
			restored = true
		case restored && !reconnect:
			_, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: "test"})
			if status.Code(err) == codes.NotFound {
				continue
			}
			require.NoError(t, err)
			require.NotEqual(t, full.Incarnation, fixture.check().Incarnation)
			fixture.health("A1")
			fixture.health("B1")
			require.NotEqual(t, oldA.Incarnation, fixture.refs["A1"].Incarnation)
			require.NotEqual(t, oldB.Incarnation, fixture.refs["B1"].Incarnation)
			wire(true)
			reconnect = true
		case reconnect && bothRenew:
			fixture.check("A1", "B1")
			cancel()
		}
	}
}
