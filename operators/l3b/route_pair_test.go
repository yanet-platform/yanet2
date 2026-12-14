//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"net"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// Test_Gateway_L3BRoutePair verifies that active routes renew during withdrawal
// and only durably retired routes disappear on restart.
func Test_Gateway_L3BRoutePair(t *testing.T) {
	for _, scenario := range []string{"confirmed", "rename refused"} {
		t.Run(scenario, func(t *testing.T) { checkRoutePair(t, scenario == "rename refused") })
	}
}

func checkRoutePair(t *testing.T, refuse bool) {
	t.Helper()
	const first, second = "192.0.2.77", "2001:db8::77"
	const left, right = "192.0.2.20", "192.0.2.21"
	fixture := newInventoryGateway(t)
	config := fixture.config
	config.Owner = 1
	config.Managed[first], config.Managed[second] = "test", "test"
	fixture.publish("A1", "B1")
	require.NoError(t, op.RunInventoryFixture(fixture.ctx, config, fixture.client))
	delete(config.Managed, first)
	delete(config.Managed, second)
	healthPipeline(t, fixture.dataplane)
	fixture.health("A1")
	fixture.health("B1")
	listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: config.Socket, Net: "unix"})
	require.NoError(t, err)
	defer listener.Close()
	path := config.Services + ".state"
	checkpoint := func(owner uint64, retired ...string) {
		t.Helper()
		want := map[string]bool{left: true, right: true}
		for _, address := range retired {
			want[address] = true
		}
		require.Eventually(t, func() bool {
			data, err := os.ReadFile(path)
			if err != nil || len(data) <= sha256.Size || len(data) > 4<<20 {
				return false
			}
			body := data[sha256.Size:]
			digest := sha256.Sum256(body)
			witness, err := os.ReadFile(config.Services + ".lock")
			var state struct {
				Owner  uint64
				Routes map[string]bool
			}
			if err != nil || !bytes.Equal(data[:sha256.Size], digest[:]) || !bytes.HasPrefix(witness, digest[:]) ||
				json.Unmarshal(body, &state) != nil || state.Owner != owner || len(state.Routes) != len(want) {
				return false
			}
			for address := range want {
				if !state.Routes[address] {
					return false
				}
			}
			return true
		}, time.Second, time.Millisecond, "owner %d routes %v", owner, want)
	}
	checkpoint(1, first, second)
	for _, owner := range []uint64{2, 3} {
		config.Owner = owner
		ctx, cancel := context.WithCancel(fixture.ctx)
		done := make(chan struct{})
		var failure error
		go func() {
			defer close(done)
			failure = op.RunInventoryRoutes(ctx, config, fixture.client)
		}()
		func() {
			defer func() {
				cancel()
				<-done
			}()
			held := map[string]net.Conn{}
			defer func() {
				for _, connection := range held {
					_ = connection.Close()
				}
			}()
			ack := func(connection net.Conn, id op.WithdrawalID) {
				t.Helper()
				require.NoError(t, json.NewEncoder(connection).Encode(id))
				require.NoError(t, connection.Close())
			}
			const removed4, removed6 = first + "/32", second + "/128"
			lost := op.WithdrawalID{VIP: removed6, Owner: owner, Serial: 1}
			started, stopped := map[string]bool{}, map[string]bool{}
			ready := map[string]uint64{}
			attempts, renewals := 0, 0
			closing := false
			limit := time.Now().Add(8 * time.Second)
			for len(stopped) < 2 {
				require.NoError(t, listener.SetDeadline(limit))
				connection, err := listener.Accept()
				require.NoError(t, err)
				require.NoError(t, connection.SetDeadline(limit))
				var cmd op.RouteCommand
				require.NoError(t, json.NewDecoder(connection).Decode(&cmd))
				require.Equal(t, owner, cmd.Owner)
				switch cmd.VIP {
				case removed4, removed6:
					require.False(t, closing)
					require.Equal(t, op.RouteCommand{Action: "withdraw", WithdrawalID: op.WithdrawalID{VIP: cmd.VIP, Owner: owner, Serial: 1}}, cmd)
					require.Nil(t, held[cmd.VIP])
					if cmd.VIP == removed4 {
						require.EqualValues(t, 2, owner)
					} else {
						attempts++
						require.Equal(t, lost, cmd.WithdrawalID)
					}
					if owner == 3 {
						require.True(t, refuse)
						require.Equal(t, 1, attempts)
						ack(connection, lost)
					} else {
						held[cmd.VIP] = connection
					}
				case left + "/32", right + "/32":
					if cmd.Action == "withdraw" {
						if !started[cmd.VIP] {
							require.EqualValues(t, 1, cmd.Serial)
							started[cmd.VIP] = true
						} else {
							require.True(t, closing)
							require.EqualValues(t, 2, cmd.Serial)
							require.False(t, stopped[cmd.VIP])
							stopped[cmd.VIP] = true
						}
						ack(connection, cmd.WithdrawalID)
						continue
					}
					require.NoError(t, connection.Close())
					require.True(t, started[cmd.VIP] && !stopped[cmd.VIP])
					require.EqualValues(t, 1, cmd.Serial)
					require.Greater(t, cmd.Ready, ready[cmd.VIP])
					if ready[cmd.VIP] == 0 {
						require.Equal(t, "announce", cmd.Action)
					} else {
						require.Equal(t, "renew", cmd.Action)
						if cmd.VIP == right+"/32" && (owner == 3 || held[removed6] != nil && (attempts == 2 || held[removed4] != nil)) {
							renewals++
						}
					}
					ready[cmd.VIP] = cmd.Ready
				default:
					t.Fatalf("unexpected command: %+v", cmd)
				}
				if closing || renewals < 2 || len(ready) != 2 {
					continue
				}
				if owner == 2 && attempts == 1 {
					checkpoint(owner, first, second)
					ack(held[removed4], op.WithdrawalID{VIP: removed4, Owner: owner, Serial: 1})
					delete(held, removed4)
					checkpoint(owner, second)
					require.NoError(t, held[removed6].Close())
					delete(held, removed6)
					renewals = 0
					continue
				}
				if owner == 3 && refuse && attempts == 0 {
					continue
				}
				closing = true
				if owner == 2 {
					require.Equal(t, 2, attempts)
					checkpoint(owner, second)
					if refuse {
						// A directory at the destination makes rename fail even under root.
						require.NoError(t, os.Rename(path, path+".saved"))
						require.NoError(t, os.Mkdir(path, 0700))
					}
					ack(held[removed6], lost)
					delete(held, removed6)
					if refuse {
						continue
					}
				}
				checkpoint(owner)
				cancel()
			}
		}()
		if owner == 2 && refuse {
			var rename *os.LinkError
			require.ErrorAs(t, failure, &rename)
			require.Equal(t, "rename", rename.Op)
			require.Equal(t, path, rename.New)
			require.True(t, errors.Is(rename, syscall.EISDIR) || errors.Is(rename, syscall.EEXIST), "%v", rename)
			require.NoError(t, os.Remove(path))
			require.NoError(t, os.Rename(path+".saved", path))
			checkpoint(owner, second)
		} else {
			require.NoError(t, failure)
			checkpoint(owner)
		}
	}
}
