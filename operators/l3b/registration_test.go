package l3boperator_test

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

// Test_Operator_FirstPublication verifies that registration and publication
// can finish in either order without overwriting each other's evidence.
func Test_Operator_FirstPublication(t *testing.T) {
	initialOwner := sha256.Sum256([]byte("l3b: first operator registration"))
	for _, scenario := range []string{
		"operator first", "adapter first", "simultaneous", "retry registration", "lost checkpoint",
		"torn operator", "torn adapter", "rolled back snapshot", "rollback during partial write",
		"pending operator", "short first receipt", "interrupted first registration",
	} {
		t.Run(scenario, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "services.yaml")
			lock := path + ".lock"
			read := func(name string) []byte {
				t.Helper()
				data, err := os.ReadFile(name)
				require.NoError(t, err)
				return data
			}
			register := func(owner uint64) error {
				return (op.ProcessFixture{Config: &op.Config{Owner: owner, Services: path}}.New()).Run(t.Context())
			}
			publish := func(previous, version uint64) error {
				body := fmt.Appendf(nil, "version: %d\nparents: []\nservices: []\n", version)
				if err := os.WriteFile(path+".source", body, 0600); err != nil {
					return err
				}
				return op.PublishServicesSnapshot(path, path+".source", previous, version, sha256.Sum256(body))
			}
			check := func(version uint64) []byte {
				t.Helper()
				state := read(path + ".state")
				require.Greater(t, len(state), 32)
				operator := sha256.Sum256(state[32:])
				require.Equal(t, operator[:], state[:32])
				header, _, ok := bytes.Cut(read(path), []byte("\n"))
				require.True(t, ok)
				adapter := sha256.Sum256(header)
				data := read(lock)
				require.Len(t, data, 105)
				require.Equal(t, operator[:], data[:32])
				require.Equal(t, version, binary.BigEndian.Uint64(data[32:40]))
				require.Equal(t, adapter[:], data[40:72])
				require.Equal(t, byte(1), data[72])
				require.Equal(t, adapter[:], data[73:105])
				return data
			}
			switch scenario {
			case "interrupted first registration":
				require.NoError(t, publish(0, 3))
				before := read(lock)
				owner := path + ".owner"
				require.NoError(t, os.WriteFile(owner, nil, 0600))
				require.Error(t, register(7), "missing state is not a new registration")
				require.NoError(t, os.WriteFile(owner, initialOwner[:], 0600))
				require.NoError(t, register(7))
				committed := check(3)
				for count := range sha256.Size + 1 {
					marker := initialOwner
					copy(marker[:count], committed)
					require.NoError(t, os.WriteFile(lock, before, 0600))
					require.NoError(t, os.WriteFile(owner, marker[:], 0600))
					require.ErrorIs(t, register(7), op.ErrIncomplete)
					require.Equal(t, committed, check(3))
					require.Empty(t, read(owner))
				}
			case "simultaneous":
				start := make(chan struct{})
				registered, published := make(chan error, 1), make(chan error, 1)
				go func() { <-start; registered <- register(7) }()
				go func() { <-start; published <- publish(0, 3) }()
				close(start)
				registrationErr, publicationErr := <-registered, <-published
				if registrationErr != nil {
					require.NoError(t, register(7), "first registration: %v", registrationErr)
				}
				if publicationErr != nil {
					require.NoError(t, publish(0, 3), "first publication: %v", publicationErr)
				}
			case "operator first", "short first receipt":
				require.NoError(t, register(7))
				before := read(lock)
				if scenario == "short first receipt" {
					require.NoError(t, os.WriteFile(lock, before[:16], 0600))
					require.ErrorIs(t, register(8), op.ErrIncomplete)
					require.Equal(t, before[:16], read(lock))
					require.NoError(t, os.WriteFile(path+".owner", before, 0600))
					require.ErrorIs(t, register(7), op.ErrIncomplete)
					require.Equal(t, before, read(lock))
					require.Empty(t, read(path+".owner"))
				}
				require.NoError(t, publish(0, 3))
				require.Equal(t, before[:32], read(lock)[:32])
			default:
				if scenario == "retry registration" {
					require.NoError(t, os.Mkdir(lock, 0700))
					require.Error(t, register(7))
					require.NoFileExists(t, path+".state")
					require.NoError(t, os.Remove(lock))
				}
				require.NoError(t, publish(0, 3))
				before := read(lock)
				require.NoError(t, register(7))
				require.Equal(t, before[32:], read(lock)[32:])
			}
			first := check(3)
			old := read(path)
			require.Error(t, register(7))
			require.NoError(t, publish(3, 9))
			current := check(9)
			require.Equal(t, first[:32], current[:32])
			require.NoError(t, register(8))
			latest := check(9)
			require.Equal(t, current[32:], latest[32:])
			require.NotEqual(t, current[:32], latest[:32])
			switch scenario {
			case "interrupted first registration":
				cleared := bytes.Clone(latest)
				clear(cleared[:sha256.Size])
				require.NoError(t, os.WriteFile(lock, cleared, 0600))
				require.NoError(t, os.WriteFile(path+".owner", initialOwner[:], 0600))
				require.ErrorIs(t, register(9), op.ErrIncomplete, "a successor needs its predecessor")
				require.Equal(t, cleared, read(lock))
			case "pending operator":
				checkpoint := read(path + ".state")
				for count := range sha256.Size + 1 {
					for _, writingReceipt := range []bool{false, true} {
						partial := bytes.Clone(current)
						marker := latest[:count]
						if writingReceipt {
							marker = latest[:sha256.Size]
							copy(partial[:count], marker)
						}
						require.NoError(t, os.WriteFile(lock, partial, 0600))
						require.NoError(t, os.WriteFile(path+".owner", marker, 0600))
						// Repair must precede rejection of an already used epoch.
						require.ErrorIs(t, register(8), op.ErrIncomplete)
						require.Equal(t, latest, check(9))
						require.Empty(t, read(path+".owner"))
						require.Equal(t, checkpoint, read(path+".state"))
					}
				}
				partial := bytes.Clone(current)
				copy(partial[:16], latest[:16])
				require.NoError(t, os.WriteFile(path+".owner", latest[:32], 0600))
				for idx := range sha256.Size {
					corrupt := bytes.Clone(partial)
					corrupt[idx] = current[idx] + 1
					if corrupt[idx] == latest[idx] {
						corrupt[idx]++
					}
					require.NoError(t, os.WriteFile(lock, corrupt, 0600))
					require.ErrorIs(t, register(9), op.ErrIncomplete)
					require.Equal(t, corrupt, read(lock))
					require.Equal(t, checkpoint, read(path+".state"))
				}
			case "lost checkpoint":
				require.NoError(t, os.Remove(path+".state"))
				require.Error(t, register(9))
				require.Equal(t, latest, read(lock))
			case "torn operator":
				copy(latest[:16], current[:16])
				require.NoError(t, os.WriteFile(lock, latest, 0600))
				require.NoError(t, publish(3, 9))
				require.Error(t, register(9))
				require.Equal(t, latest, read(lock))
			case "rolled back snapshot":
				require.NoError(t, os.WriteFile(path, old, 0600))
				require.Error(t, publish(0, 3))
				require.Equal(t, latest, read(lock))
			case "torn adapter", "rollback during partial write":
				require.Len(t, latest, 105)
				partial := bytes.Clone(latest)
				copy(partial[49:72], first[49:72])
				partial[72] = 0
				require.NoError(t, os.WriteFile(lock, partial, 0600))
				visible := read(path)
				if scenario == "rollback during partial write" {
					require.NoError(t, os.WriteFile(path, old, 0600))
					require.Error(t, publish(0, 3), "an incomplete receipt must not authorize rollback")
					require.Equal(t, partial, read(lock))
					require.NoError(t, os.WriteFile(path, visible, 0600))
				}
				require.Error(t, publish(9, 10))
				require.Equal(t, partial, read(lock))
				require.NoError(t, publish(3, 9))
				require.Equal(t, latest, check(9))
			}
		})
	}
}
