package guest_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// TestRouteReceiver runs in a separate guest process for one scenario.
func TestRouteReceiver(t *testing.T) {
	dir := os.Getenv("L3B_RECEIVER_DIR")
	if dir == "" {
		t.Skip("requires an isolated guest directory")
	}
	ctx, cancel := signal.NotifyContext(t.Context(), syscall.SIGTERM, os.Interrupt)
	defer cancel()
	log, err := os.OpenFile(filepath.Join(dir, "commands.jsonl"), os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	require.NoError(t, err)
	defer log.Close()
	listener, err := net.Listen("unix", filepath.Join(dir, "route.sock"))
	require.NoError(t, err)
	defer listener.Close()
	stop := context.AfterFunc(ctx, func() { _ = listener.Close() })
	defer stop()
	last := make(map[string]op.RouteCommand)
	var held net.Conn
	var renewals int
	defer func() {
		if held != nil {
			_ = held.Close()
		}
	}()
	delayed := op.WithdrawalID{VIP: "198.51.100.10/32", Owner: 2, Serial: 2}
	startup := delayed
	startup.Serial = 1
	var startupLost bool
	for {
		conn, err := listener.Accept()
		if ctx.Err() != nil && errors.Is(err, net.ErrClosed) {
			return
		}
		require.NoError(t, err)
		func() {
			defer func() {
				if held != conn {
					_ = conn.Close()
				}
			}()
			require.NoError(t, conn.SetDeadline(time.Now().Add(2*time.Second)))
			decoder := json.NewDecoder(io.LimitReader(conn, 4096))
			decoder.DisallowUnknownFields()
			var cmd op.RouteCommand
			require.NoError(t, decoder.Decode(&cmd))
			require.NotEmpty(t, cmd.VIP)
			require.NotZero(t, cmd.Owner)
			require.NotZero(t, cmd.Serial)
			previous := last[cmd.VIP]
			switch cmd.Action {
			case "withdraw":
				require.True(t, cmd.Owner > previous.Owner || (cmd.Owner == previous.Owner && cmd.Serial > previous.Serial) || cmd == previous)
			case "announce", "renew":
				require.Equal(t, previous.WithdrawalID, cmd.WithdrawalID)
				require.Equal(t, previous.Action == "withdraw", cmd.Action == "announce")
				require.Greater(t, cmd.Ready, previous.Ready)
				millis, err := l3bshm.MonotonicMillis()
				require.NoError(t, err)
				now := time.Duration(millis) * time.Millisecond
				require.Less(t, now, cmd.Until)
				if cmd.Action == "renew" {
					require.Less(t, now, previous.Until)
				}
			default:
				t.Fatalf("unknown route action %q", cmd.Action)
			}
			last[cmd.VIP] = cmd
			require.NoError(t, json.NewEncoder(log).Encode(cmd))
			require.NoError(t, log.Sync())
			// Lose the initial reply only after the other VIP has renewed.
			if held != nil && !startupLost {
				require.Equal(t, "2001:db8:1::10/128", cmd.VIP)
				if cmd.Action == "renew" {
					require.NoError(t, held.Close())
					held = nil
					startupLost = true
				}
			} else if held != nil {
				require.Equal(t, "2001:db8:1::10/128", cmd.VIP)
				require.Equal(t, "renew", cmd.Action)
				renewals++
				if renewals == 2 {
					require.NoError(t, json.NewEncoder(held).Encode(cmd.WithdrawalID))
					require.NoError(t, held.Close())
					held = nil
				}
				return
			}
			if cmd.Action == "withdraw" {
				if cmd.WithdrawalID == startup && !startupLost {
					held = conn
					return
				}
				if cmd.WithdrawalID == delayed && renewals == 0 {
					held = conn
					return
				}
				if cmd.Owner == 3 && cmd.VIP == delayed.VIP && cmd.Serial == 2 {
					return // Lose the final reply after committing the withdrawal.
				}
				if err := json.NewEncoder(conn).Encode(cmd.WithdrawalID); err != nil {
					t.Logf("withdrawal applied, reply lost: %v", err)
				}
			}
		}()
	}
}
