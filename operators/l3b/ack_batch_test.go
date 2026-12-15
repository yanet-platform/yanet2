//go:build linux && (amd64 || arm64)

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
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// Test_Process_EmergencyBatch verifies that the checkpoint drops only acknowledged former routes.
func Test_Process_EmergencyBatch(t *testing.T) {
	for _, scenario := range []string{"lost new ACK", "lost old ACK", "state unavailable"} {
		t.Run(scenario, func(t *testing.T) {
			directory := t.TempDir()
			const count = 128
			config := &op.Config{Owner: 1, Services: filepath.Join(directory, "services.yaml"), Socket: filepath.Join(directory, "out"), Timeout: 5 * time.Second, Managed: map[string]string{}}
			for idx := range count {
				config.Managed[fmt.Sprintf("192.0.2.%d", idx+1)] = "test"
			}
			seed := op.ProcessFixture{Config: config}.New()
			lock, err := seed.Claim()
			require.NoError(t, err)
			worst := *seed.Checkpoint()
			worst.Owner = math.MaxUint64
			for idx := range worst.Previous {
				worst.Previous[idx] = 255
			}
			worst.Parents = map[string][]byte{"": {1}}
			body, err := json.Marshal(worst)
			require.NoError(t, err)
			seed.Checkpoint().Parents = map[string][]byte{strings.Repeat("x", (4<<20)-sha256.Size-len(body)): {1}}
			require.NoError(t, seed.SaveCheckpoint())
			require.NoError(t, seed.CloseWitness())
			require.NoError(t, lock.Close())
			config.Owner++
			config.Managed = map[string]string{"198.51.100.10": "new"}
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: config.Socket, Net: "unix"})
			require.NoError(t, err)
			defer listener.Close()
			require.NoError(t, listener.SetDeadline(time.Now().Add(10*time.Second)))
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			done := make(chan error, 1)
			go func() { done <- (op.ProcessFixture{Config: config}.New()).Run(ctx) }()
			lost := map[string]string{"lost new ACK": "198.51.100.10/32", "lost old ACK": "192.0.2.1/32"}[scenario]
			total := count + 1
			if lost != "" {
				total++
			}
			seen := map[string]int{}
			for idx := range total {
				connection, err := listener.Accept()
				require.NoError(t, err)
				require.NoError(t, connection.SetDeadline(time.Now().Add(3*time.Second)))
				var command op.RouteCommand
				require.NoError(t, json.NewDecoder(connection).Decode(&command))
				require.Equal(t, "withdraw", command.Action)
				require.EqualValues(t, 2, command.Owner)
				require.EqualValues(t, 1, command.Serial)
				seen[command.VIP]++
				if idx == 0 && scenario == "state unavailable" {
					require.NoError(t, os.Rename(config.Services+".state", config.Services+".saved"))
					require.NoError(t, os.Mkdir(config.Services+".state", 0700))
				}
				if command.VIP != lost {
					require.NoError(t, json.NewEncoder(connection).Encode(command.WithdrawalID))
				}
				require.NoError(t, connection.Close())
			}
			require.ErrorIs(t, <-done, op.ErrCheckpointFull)
			require.Len(t, seen, count+1)
			if lost != "" {
				require.Equal(t, 2, seen[lost])
			}
			suffix := ".state"
			if scenario == "state unavailable" {
				suffix = ".saved"
			}
			var saved op.Checkpoint
			data := inventoryBytes(t, config.Services+suffix)
			digest := sha256.Sum256(data[sha256.Size:])
			require.Equal(t, digest[:], data[:sha256.Size])
			require.NoError(t, json.Unmarshal(data[sha256.Size:], &saved))
			require.Equal(t, config.Owner, saved.Owner)
			switch scenario {
			case "state unavailable":
				require.Equal(t, seed.Checkpoint().Routes, saved.Routes)
			case "lost old ACK":
				require.Equal(t, map[string]bool{"192.0.2.1": true}, saved.Routes)
			default:
				require.Empty(t, saved.Routes)
			}
		})
	}
}
