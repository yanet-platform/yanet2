//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// Test_Process_EmergencyDuringCheckpoint verifies that checkpoint IO cannot block withdrawal.
func Test_Process_EmergencyDuringCheckpoint(t *testing.T) {
	vip := netip.MustParseAddr("192.0.2.1")
	cfg := &op.Config{Owner: 1, ManageParents: true, ManageInventory: true, Services: filepath.Join(t.TempDir(), "published"), Managed: map[string]string{vip.String(): "test"}, Socket: filepath.Join(t.TempDir(), "out"), Timeout: 3 * time.Second}
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: cfg.Socket, Net: "unix"})
	require.NoError(t, err)
	defer listener.Close()
	require.NoError(t, listener.SetDeadline(time.Now().Add(cfg.Timeout)))
	body := []byte("version: 2\nparents: []\nmodules: {}\nvirtual_services: {}\nbinding_order: {}\nservices: []\n")
	source := filepath.Join(t.TempDir(), "source")
	require.NoError(t, os.WriteFile(source, body, 0600))
	require.NoError(t, op.PublishServicesSnapshot(cfg.Services, source, 0, 2, sha256.Sum256(body)))
	snapshot, _, err := cfg.Snapshot()
	require.NoError(t, err)
	p := op.NewProcess(cfg, nil)
	release, err := p.Claim()
	require.NoError(t, err)
	defer func() { require.NoError(t, release()) }()
	p.SetAdvertised(vip, true)
	loop := p.NewVIPLoop(vip, "test", op.ResumeRouteController(op.WithdrawalID{VIP: "192.0.2.1/32", Owner: 1}, 1))
	loop.UseParentReconciler(true)
	// Keep the checkpoint critical section occupied through the receiver ACK.
	unlock := p.LockCheckpoint()
	defer unlock()
	done := make(chan error, 1)
	go func() {
		_, _, err := p.Projection(t.Context(), snapshot, op.VIPService{VIP: vip, Module: "test"})
		done <- err
	}()
	select {
	case err := <-done:
		require.ErrorIs(t, err, op.ErrCheckpointBusy)
	case <-time.After(cfg.Timeout):
		t.Fatal("projection blocked on checkpoint")
	}
	go func() { done <- loop.Cycle(t.Context()) }()
	conn, err := listener.Accept()
	require.NoError(t, err)
	defer conn.Close()
	require.NoError(t, conn.SetDeadline(time.Now().Add(cfg.Timeout)))
	var command op.RouteCommand
	require.NoError(t, json.NewDecoder(conn).Decode(&command))
	require.Equal(t, "withdraw", command.Action)
	require.NoError(t, json.NewEncoder(conn).Encode(command.WithdrawalID))
	require.NoError(t, conn.Close())
	select {
	case err := <-done:
		require.ErrorIs(t, err, context.DeadlineExceeded)
	case <-time.After(cfg.Timeout):
		t.Fatal("withdrawal blocked after ACK")
	}
	require.False(t, p.Advertised(vip))
}
