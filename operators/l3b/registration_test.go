package l3boperator_test

import (
	"bytes"
	"crypto/sha256"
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
	for _, scenario := range []string{
		"operator first", "adapter first", "simultaneous", "retry registration", "lost checkpoint",
		"torn operator", "torn adapter", "rolled back snapshot", "rollback during partial write",
		"pending operator", "short first receipt", "interrupted first registration",
	} {
		t.Run(scenario, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "services.yaml")
			var initialOwner [sha256.Size]byte
			lock := path + ".lock"
			read := func(name string) []byte {
				t.Helper()
				data, err := os.ReadFile(name)
				require.NoError(t, err)
				return data
			}
			register := func(owner uint64) error {
				return op.NewProcess(&op.Config{Owner: owner, Services: path}, nil).Run(t.Context())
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
				require.Greater(t, len(state), sha256.Size)
				operator := sha256.Sum256(state[sha256.Size:])
				require.Equal(t, operator[:], state[:sha256.Size])
				config := op.Config{Services: path, ManageParents: true}
				_, stamp, err := config.Snapshot()
				require.NoError(t, err)
				require.Equal(t, version, stamp.Version())
				file, err := op.LockIntent(path)
				require.NoError(t, err)
				defer file.Close()
				require.True(t, stamp.Confirmed(file))
				data := read(lock)
				require.Equal(t, operator[:], data[:sha256.Size])
				return data
			}
			switch scenario {
			case "interrupted first registration":
				require.NoError(t, publish(0, 3))
				before := read(lock)
				owner := path + ".owner"
				require.NoError(t, os.WriteFile(owner, nil, 0600))
				require.Error(t, register(7), "missing state is not a new registration")
				require.NoError(t, os.Remove(owner))
				require.NoError(t, os.WriteFile(lock, before[:len(before)-1], 0600))
				require.ErrorIs(t, register(7), op.ErrIncomplete)
				require.NoError(t, os.WriteFile(lock, before, 0600))
				marker := read(owner)
				require.Len(t, marker, sha256.Size)
				copy(initialOwner[:], marker)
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
					require.NoError(t, os.WriteFile(lock, before[:sha256.Size/2], 0600))
					require.ErrorIs(t, register(8), op.ErrIncomplete)
					require.Equal(t, before[:sha256.Size/2], read(lock))
					require.NoError(t, os.WriteFile(path+".owner", before, 0600))
					require.ErrorIs(t, register(7), op.ErrIncomplete)
					require.Equal(t, before, read(lock))
					require.Empty(t, read(path+".owner"))
				}
				require.NoError(t, publish(0, 3))
				require.Equal(t, before[:sha256.Size], read(lock)[:sha256.Size])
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
				require.Equal(t, before[sha256.Size:], read(lock)[sha256.Size:])
			}
			first := check(3)
			old := read(path)
			require.Error(t, register(7))
			require.NoError(t, publish(3, 9))
			current := check(9)
			require.Equal(t, first[:sha256.Size], current[:sha256.Size])
			require.NoError(t, register(8))
			latest := check(9)
			require.Equal(t, current[sha256.Size:], latest[sha256.Size:])
			require.NotEqual(t, current[:sha256.Size], latest[:sha256.Size])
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
				copy(partial[:sha256.Size/2], latest[:sha256.Size/2])
				require.NoError(t, os.WriteFile(path+".owner", latest[:sha256.Size], 0600))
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
				copy(latest[:sha256.Size/2], current[:sha256.Size/2])
				require.NoError(t, os.WriteFile(lock, latest, 0600))
				require.NoError(t, publish(3, 9))
				require.Error(t, register(9))
				require.Equal(t, latest, read(lock))
			case "rolled back snapshot":
				require.NoError(t, os.WriteFile(path, old, 0600))
				require.Error(t, publish(0, 3))
				require.Equal(t, latest, read(lock))
			case "torn adapter", "rollback during partial write":
				header, _, ok := bytes.Cut(read(path), []byte("\n"))
				require.True(t, ok)
				digest := sha256.Sum256(header)
				payload := bytes.Index(latest, digest[:])
				require.GreaterOrEqual(t, payload, sha256.Size)
				ready := payload + sha256.Size
				require.Equal(t, ready+1, bytes.LastIndex(latest, digest[:]))
				partial := bytes.Clone(latest)
				copy(partial[payload+9:ready], first[payload+9:ready])
				partial[ready] = 0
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
