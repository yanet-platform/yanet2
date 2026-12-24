package l3boperator_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type processProbe struct {
	pb.L3BServiceClient
	reads   atomic.Int32
	started chan struct{}
	modules chan string
}

func (m *processProbe) GetModuleConfig(ctx context.Context, request *pb.GetModuleConfigRequest, _ ...grpc.CallOption) (*pb.GetModuleConfigResponse, error) {
	if m.modules != nil {
		select {
		case m.modules <- request.Name:
		case <-ctx.Done():
		}
		<-ctx.Done()
		return nil, ctx.Err()
	}
	if m.reads.Add(1) == 1 && m.started != nil {
		close(m.started)
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return nil, status.Error(codes.Unavailable, "offline")
}

// Test_Process_StartupBarrier verifies that one ACK cannot release either VIP.
func Test_Process_StartupBarrier(t *testing.T) {
	dir := t.TempDir()
	config := &op.Config{
		Services: filepath.Join(dir, "services.yaml"), Socket: filepath.Join(dir, "out"),
		Managed: map[string]string{"192.0.2.7": "a", "192.0.2.8": "b"}, Owner: 7,
		Bindings: map[string]op.BindingIdentity{
			"192.0.2.7": {Module: "01", Services: map[string]string{"vs-a": "02"}},
			"192.0.2.8": {Module: "03", Services: map[string]string{"vs-b": "04"}},
		},
		Timeout: 5 * time.Second, Interval: time.Second,
	}
	data := []byte(`version: 1
services:
  - {vip: 192.0.2.7, module: a, virtual_services: [vs-a]}
  - {vip: 192.0.2.8, module: b, virtual_services: [vs-b]}
`)
	source := filepath.Join(dir, "desired")
	require.NoError(t, os.WriteFile(source, data, 0600))
	require.NoError(t, op.PublishServicesSnapshot(config.Services, source, 0, 1, sha256.Sum256(data)))
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: config.Socket, Net: "unix"})
	require.NoError(t, err)
	defer listener.Close()
	require.NoError(t, listener.SetDeadline(time.Now().Add(10*time.Second)))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	started := make(chan string, 2)
	operator := op.NewProcess(config, &processProbe{modules: started})
	done := make(chan error, 1)
	go func() { done <- operator.Run(ctx) }()
	var claimed []byte
	for idx := range 2 {
		connection, err := listener.Accept()
		require.NoError(t, err)
		defer connection.Close()
		require.NoError(t, connection.SetDeadline(time.Now().Add(5*time.Second)))
		var command op.RouteCommand
		require.NoError(t, json.NewDecoder(connection).Decode(&command))
		require.Equal(t, "withdraw", command.Action)
		if idx == 0 {
			claimed, err = os.ReadFile(config.Services + ".state")
			require.NoError(t, err)
			require.Greater(t, len(claimed), sha256.Size)
			var state op.Checkpoint
			require.NoError(t, json.Unmarshal(claimed[sha256.Size:], &state))
			require.Zero(t, state.Version)
		} else {
			select {
			case module := <-started:
				t.Fatalf("%s started before the second ACK", module)
			case <-time.After(100 * time.Millisecond):
			}
			current, err := os.ReadFile(config.Services + ".state")
			require.NoError(t, err)
			require.Equal(t, claimed, current, "snapshot accepted before the second ACK")
		}
		require.NoError(t, json.NewEncoder(connection).Encode(command.WithdrawalID))
		require.NoError(t, connection.Close())
	}
	var modules []string
	for range 2 {
		select {
		case module := <-started:
			modules = append(modules, module)
		case <-time.After(3 * time.Second):
			t.Fatal("startup barrier did not release both VIPs")
		}
	}
	require.ElementsMatch(t, []string{"a", "b"}, modules)
	cancel()
	require.NoError(t, <-done)
}

// Test_Process_Shutdown verifies that cancellation interrupts the current
// operation and only an outstanding withdrawal is retried on shutdown.
func Test_Process_Shutdown(t *testing.T) {
	for _, scenario := range []string{"exact", "foreign", "silent", "blocked RPC"} {
		t.Run(scenario, func(t *testing.T) {
			dir := t.TempDir()
			const address = "192.0.2.7"
			config := &op.Config{
				Services: filepath.Join(dir, "services.yaml"), Socket: filepath.Join(dir, "out"),
				Managed: map[string]string{address: "m"}, Owner: 7,
				Bindings: map[string]op.BindingIdentity{address: {Module: "01", Services: map[string]string{"vs": "02"}}},
				Timeout:  500 * time.Millisecond, Interval: 10 * time.Second,
			}
			if scenario == "blocked RPC" {
				// Prove cancellation, not expiry, even with a slow checkpoint sync.
				config.Timeout = 30 * time.Second
			}
			data := []byte("version: 1\nservices: [{vip: 192.0.2.7, module: m, virtual_services: [vs]}]\n")
			source := filepath.Join(dir, "desired")
			require.NoError(t, os.WriteFile(source, data, 0600))
			require.NoError(t, op.PublishServicesSnapshot(config.Services, source, 0, 1, sha256.Sum256(data)))
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: config.Socket, Net: "unix"})
			require.NoError(t, err)
			defer listener.Close()
			probe := &processProbe{started: make(chan struct{})}
			operator := op.NewProcess(config, probe)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- operator.Run(ctx) }()
			id := op.WithdrawalID{VIP: address + "/32", Owner: 7, Serial: 1}
			accept := func(limit time.Duration) net.Conn {
				t.Helper()
				require.NoError(t, listener.SetDeadline(time.Now().Add(limit)))
				connection, err := listener.Accept()
				require.NoError(t, err)
				t.Cleanup(func() { _ = connection.Close() })
				require.NoError(t, connection.SetDeadline(time.Now().Add(2*time.Second)))
				var command op.RouteCommand
				require.NoError(t, json.NewDecoder(connection).Decode(&command))
				require.Equal(t, op.RouteCommand{WithdrawalID: id, Action: "withdraw"}, command)
				return connection
			}
			first := accept(10 * time.Second)
			if scenario == "blocked RPC" {
				require.NoError(t, json.NewEncoder(first).Encode(id))
				require.NoError(t, first.Close())
				select {
				case <-probe.started:
				case err := <-done:
					t.Fatalf("operator exited before RPC: %v", err)
				case <-time.After(10 * time.Second):
					t.Fatal("RPC did not start")
				}
			}
			cancel()
			if scenario != "blocked RPC" {
				last := accept(config.Timeout / 2)
				require.Zero(t, probe.reads.Load())
				if scenario == "foreign" {
					id.Owner++
				}
				if scenario != "silent" {
					require.NoError(t, json.NewEncoder(last).Encode(id))
					require.NoError(t, last.Close())
				}
			}
			select {
			case err := <-done:
				switch scenario {
				case "foreign":
					require.ErrorIs(t, err, op.ErrIncomplete)
				case "silent":
					require.Error(t, err)
				default:
					require.NoError(t, err)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("operator did not return after cancellation")
			}
		})
	}
}

func TestProcessWithdrawalAndSnapshot(t *testing.T) {
	dir := t.TempDir()
	cfg := &op.Config{
		Services: filepath.Join(dir, "services.yaml"),
		Socket:   filepath.Join(dir, "out"),
		Managed:  map[string]string{"192.0.2.7": "m"},
		Bindings: map[string]op.BindingIdentity{"192.0.2.7": {Module: "01", Services: map[string]string{"vs": "02"}}},
		Owner:    7,
		Interval: 25 * time.Millisecond,
		Timeout:  300 * time.Millisecond,
		Lease:    2 * time.Second,
	}
	publish := func(path, body string) {
		t.Helper()
		require.NoError(t, os.WriteFile(path+".tmp", []byte(body), 0600))
		require.NoError(t, os.Rename(path+".tmp", path))
	}
	data := "version: 8\nservices: [{vip: 192.0.2.7, module: m, virtual_services: [vs]}]\n"
	source := filepath.Join(dir, "desired")
	publish(source, data)
	require.NoError(t, op.PublishServicesSnapshot(cfg.Services, source, 0, 8, sha256.Sum256([]byte(data))))
	accepted, err := os.ReadFile(cfg.Services)
	require.NoError(t, err)
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: cfg.Socket, Net: "unix"})
	require.NoError(t, err)
	defer listener.Close()
	probe := &processProbe{}
	core, logs := observer.New(zap.ErrorLevel)
	p := op.NewProcess(cfg, probe, op.WithLog(zap.New(core)))
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan error, 1)
	go func() { done <- p.Run(ctx) }()
	accept := func() net.Conn {
		t.Helper()
		require.NoError(t, listener.SetDeadline(time.Now().Add(3*time.Second)))
		conn, err := listener.Accept()
		require.NoError(t, err)
		t.Cleanup(func() { _ = conn.Close() })
		require.NoError(t, conn.SetDeadline(time.Now().Add(time.Second)))
		var cmd op.RouteCommand
		require.NoError(t, json.NewDecoder(conn).Decode(&cmd))
		require.Equal(t, op.RouteCommand{WithdrawalID: op.WithdrawalID{"192.0.2.7/32", 7, 1}, Action: "withdraw"}, cmd)
		return conn
	}
	id := op.WithdrawalID{"192.0.2.7/32", 7, 1}
	require.NoError(t, accept().Close())
	wrong := accept()
	require.NoError(t, json.NewEncoder(wrong).Encode(op.WithdrawalID{id.VIP, 6, 1}))
	require.NoError(t, wrong.Close())
	silent := accept()
	correct := accept() // The previous reader must time out without an ACK.
	require.NoError(t, silent.Close())
	require.Zero(t, probe.reads.Load())
	publish(cfg.Services, "version: 9\nservices: []\n")
	require.NoError(t, json.NewEncoder(correct).Encode(id))
	require.NoError(t, correct.Close())
	require.Never(t, func() bool { return probe.reads.Load() != 0 }, 3*cfg.Interval, 5*time.Millisecond)
	publish(cfg.Services, string(accepted))
	require.Eventually(t, func() bool { return probe.reads.Load() > 0 }, time.Second, time.Millisecond)
	cancel()
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(2 * time.Second):
		t.Fatal("operator did not stop")
	}
	require.Empty(t, logs.All())
}

// Test_Process_RejectsInvalidInventoryBeforeClaim checks that a rejected
// process leaves no owner, lock or checkpoint files behind.
func Test_Process_RejectsInvalidInventoryBeforeClaim(t *testing.T) {
	dir := t.TempDir()
	config := &op.Config{Services: filepath.Join(dir, "services.yaml")}
	require.Error(t, op.NewProcess(config, nil).Run(t.Context()))
	config.Owner = 1
	for _, managed := range []map[string]string{{"not-an-ip": "m"}, {"192.0.2.7": ""}} {
		config.Managed = managed
		release, err := op.NewProcess(config, nil).Claim()
		require.Error(t, err)
		require.Nil(t, release)
	}
	config.Managed = map[string]string{"192.0.2.7": "m"}
	config.Timeout = time.Second
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.Error(t, op.NewProcess(config, &processProbe{}).Run(ctx))
	config.Socket = filepath.Join(dir, "out")
	config.Timeout = 0
	require.Error(t, op.NewProcess(config, &processProbe{}).Run(ctx))
	config.Timeout = time.Second
	require.Error(t, op.NewProcess(config, nil).Run(ctx))
	config.Managed = nil
	config.ManageParents = true
	require.Error(t, op.NewProcess(config, nil).Run(ctx))
	entries, err := os.ReadDir(dir)
	require.NoError(t, err)
	require.Empty(t, entries)
}

func TestProcessShutdownWithoutConfirmation(t *testing.T) {
	core, logs := observer.New(zap.ErrorLevel)
	p := op.NewProcess(&op.Config{
		Services: filepath.Join(t.TempDir(), "services.yaml"),
		Managed:  map[string]string{"192.0.2.7": "m"},
		Owner:    7,
		Socket:   filepath.Join(t.TempDir(), "absent"),
		Timeout:  time.Second,
	}, &processProbe{}, op.WithLog(zap.New(core)))
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	err := p.Run(ctx)
	require.Equal(t, 1, logs.FilterMessage("withdrawal failed on shutdown").Len())
	require.Error(t, err, "an unconfirmed shutdown must be observable by the supervisor")
}

// Test_Process_RemovedVIP keeps a missing VIP on the restart list until its
// withdrawal is confirmed, even when the desired snapshot is unavailable.
func Test_Process_RemovedVIP(t *testing.T) {
	directory := t.TempDir()
	config := &op.Config{Services: filepath.Join(directory, "services.yaml"), Socket: filepath.Join(directory, "out"),
		Timeout: time.Second, Interval: 10 * time.Millisecond, Owner: 1,
		Managed: map[string]string{"192.0.2.7": "m", "2001:db8::1": "m"}}
	first := op.NewProcess(config, nil)
	release, err := first.Claim()
	require.NoError(t, err)
	require.NoError(t, release())
	// A rejected restart with only retired VIPs must leave owner 2 available.
	retired := *config
	retired.Owner, retired.Managed, retired.Socket = 2, nil, ""
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	require.ErrorIs(t, op.NewProcess(&retired, nil).Run(ctx), op.ErrIncomplete)
	retired.Socket, retired.Timeout = config.Socket, 0
	require.ErrorIs(t, op.NewProcess(&retired, nil).Run(ctx), op.ErrIncomplete)
	config.Managed = map[string]string{"2001:db8::1": "other"}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: config.Socket, Net: "unix"})
	require.NoError(t, err)
	defer listener.Close()
	const removed = "192.0.2.7/32"
	const retained = "2001:db8::1/128"
	for _, owner := range []uint64{2, 3, 4} {
		config.Owner = owner
		core, logs := observer.New(zap.WarnLevel)
		operator := op.NewProcess(config, &processProbe{}, op.WithLog(zap.New(core)))
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- operator.Run(ctx) }()
		accept := func() (net.Conn, op.WithdrawalID) {
			t.Helper()
			require.NoError(t, listener.SetDeadline(time.Now().Add(2*time.Second)))
			connection, err := listener.Accept()
			require.NoError(t, err, "owner %d", owner)
			t.Cleanup(func() { _ = connection.Close() })
			require.NoError(t, connection.SetDeadline(time.Now().Add(time.Second)))
			var command op.RouteCommand
			require.NoError(t, json.NewDecoder(connection).Decode(&command))
			id := op.WithdrawalID{VIP: command.VIP, Owner: owner, Serial: 1}
			require.Equal(t, op.RouteCommand{WithdrawalID: id, Action: "withdraw"}, command)
			return connection, id
		}
		seen := map[string]bool{}
		for !seen[retained] || owner != 4 && !seen[removed] {
			connection, id := accept()
			require.Contains(t, []string{removed, retained}, id.VIP)
			require.False(t, seen[id.VIP])
			seen[id.VIP] = true
			if owner == 2 && id.VIP == removed {
				continue
			}
			require.NoError(t, json.NewEncoder(connection).Encode(id))
			require.NoError(t, connection.Close())
		}
		require.Equal(t, owner != 4, seen[removed])
		require.Eventually(t, func() bool {
			if logs.FilterField(zap.String("vip", "2001:db8::1")).Len() == 0 {
				return false
			}
			if owner != 3 {
				return true
			}
			data, err := os.ReadFile(config.Services + ".state")
			var state struct{ Routes map[string]bool }
			return err == nil && len(data) > sha256.Size && json.Unmarshal(data[sha256.Size:], &state) == nil &&
				state.Routes["2001:db8::1"] && !state.Routes["192.0.2.7"]
		}, time.Second, time.Millisecond)
		cancel()
		if owner == 2 {
			connection, id := accept()
			require.Equal(t, removed, id.VIP)
			require.NoError(t, connection.Close())
			require.Error(t, <-done)
		} else {
			require.NoError(t, <-done)
		}
	}
}
