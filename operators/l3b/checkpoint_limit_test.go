package l3boperator_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// Test_Process_CheckpointLimit verifies that takeover preserves outstanding withdrawals at the size limit.
func Test_Process_CheckpointLimit(t *testing.T) {
	checkCheckpointLimit(t, 1)
}

// Test_Process_AckBurst verifies that all withdrawals reach the receiver before the first reply.
func Test_Process_AckBurst(t *testing.T) {
	var limit syscall.Rlimit
	require.NoError(t, syscall.Getrlimit(syscall.RLIMIT_NOFILE, &limit))
	if limit.Cur < 2200 {
		t.Skip("requires descriptors for both ends of 1025 simultaneous connections")
	}
	checkCheckpointLimit(t, 1024)
}

// checkCheckpointLimit adds new routes to a full checkpoint and withholds the old route's first two replies.
func checkCheckpointLimit(t *testing.T, count int) {
	t.Helper()
	const old, next = "192.0.2.1", "192.0.2.2"
	directory := t.TempDir()
	config := &op.Config{Owner: 9, Services: filepath.Join(directory, "services.yaml"), Socket: filepath.Join(directory, "out"),
		Managed: map[string]string{old: "test"}, Timeout: 2 * time.Second}
	first := op.ProcessFixture{Config: config}.New()
	lock, err := first.Claim()
	require.NoError(t, err)
	first.Checkpoint().Version = 17
	first.Checkpoint().Digest = sha256.Sum256([]byte("intent"))
	worst := *first.Checkpoint()
	worst.Owner = math.MaxUint64
	for idx := range worst.Previous {
		worst.Previous[idx] = 255
	}
	padding := func(length int) {
		first.Checkpoint().Parents = map[string][]byte{strings.Repeat("a", length): {1}}
	}
	padding(0)
	worst.Parents = first.Checkpoint().Parents
	body, err := json.Marshal(worst)
	require.NoError(t, err)
	length := (4 << 20) - sha256.Size - len(body)
	padding(length + 1)
	require.ErrorIs(t, first.SaveCheckpoint(), op.ErrCheckpointFull)
	padding(length)
	require.NoError(t, first.SaveCheckpoint())
	require.NoError(t, first.CloseWitness())
	require.NoError(t, lock.Close())

	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: config.Socket, Net: "unix"})
	require.NoError(t, err)
	defer listener.Close()
	config.Managed = map[string]string{next: "other"}
	owners := []uint64{10, 11}
	if count > 1 {
		// Force withdrawals to compete for a queue smaller than the burst.
		socket, err := listener.SyscallConn()
		require.NoError(t, err)
		var listenErr error
		require.NoError(t, socket.Control(func(descriptor uintptr) {
			listenErr = syscall.Listen(int(descriptor), 64)
		}))
		require.NoError(t, listenErr)
		config.Timeout = 10 * time.Second
		// A single replacement fits as soon as the old route is retired.
		owners = append(owners, 12)
	}
	for idx := range count - 1 {
		config.Managed[fmt.Sprintf("10.1.%d.%d", idx/256, idx%256)] = "other"
	}
	for _, owner := range owners {
		config.Owner = owner
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		done := make(chan error, 1)
		go func() { done <- (op.ProcessFixture{Config: config}.New()).Run(ctx) }()
		accept := func() (net.Conn, op.WithdrawalID) {
			t.Helper()
			require.NoError(t, listener.SetDeadline(time.Now().Add(max(5*time.Second, config.Timeout))))
			connection, err := listener.Accept()
			require.NoError(t, err)
			t.Cleanup(func() { _ = connection.Close() })
			require.NoError(t, connection.SetDeadline(time.Now().Add(config.Timeout)))
			var command op.RouteCommand
			require.NoError(t, json.NewDecoder(connection).Decode(&command))
			id := op.WithdrawalID{VIP: command.VIP, Owner: owner, Serial: 1}
			require.Equal(t, op.RouteCommand{WithdrawalID: id, Action: "withdraw"}, command)
			return connection, id
		}
		connections := map[op.WithdrawalID]net.Conn{}
		var addresses []string
		if owner < 12 {
			addresses = append(addresses, old)
		}
		for address := range config.Managed {
			addresses = append(addresses, address)
		}
		for range addresses {
			connection, id := accept()
			_, duplicate := connections[id]
			require.False(t, duplicate, "duplicate withdrawal: %v", id)
			connections[id] = connection
		}
		t.Logf("owner=%d pending=%d before first ACK", owner, len(connections))
		for _, address := range addresses {
			id := op.WithdrawalID{VIP: address + "/32", Owner: owner, Serial: 1}
			connection := connections[id]
			require.NotNil(t, connection)
			if address == old {
				require.NoError(t, connection.Close())
				retry, repeated := accept()
				require.Equal(t, id, repeated)
				connection = retry
			}
			if address != old || owner == 11 {
				require.NoError(t, json.NewEncoder(connection).Encode(id))
			}
			require.NoError(t, connection.Close())
		}
		require.ErrorIs(t, <-done, op.ErrCheckpointFull)
		data, err := os.ReadFile(config.Services + ".state")
		require.NoError(t, err)
		var saved op.Checkpoint
		require.NoError(t, json.Unmarshal(data[sha256.Size:], &saved))
		require.Equal(t, owner, saved.Owner)
		require.Equal(t, first.Checkpoint().Version, saved.Version)
		require.Equal(t, first.Checkpoint().Digest, saved.Digest)
		require.Equal(t, owner == 10, saved.Routes[old])
		if owner > 10 {
			require.Empty(t, saved.Routes)
		}
	}
	config.Managed = map[string]string{next: "other"}
	config.Owner = math.MaxUint64
	restarted := op.ProcessFixture{Config: config}.New()
	lock, err = restarted.Claim()
	require.NoError(t, err)
	defer lock.Close()
	defer restarted.CloseWitness()
	require.Equal(t, map[string]bool{next: true}, restarted.Checkpoint().Routes)
	require.Equal(t, first.Checkpoint().Parents, restarted.Checkpoint().Parents)
}
