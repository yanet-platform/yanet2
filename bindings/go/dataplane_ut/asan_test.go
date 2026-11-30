//go:build asan

// The slack of a buffer is exact under AddressSanitizer alone, which sizes an
// allocation as asked; these cases run there only.

package dataplaneut_test

import (
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
)

// Test_HandleSegmentedPacketsWithTailroom_EndsEveryAskedBufferAtItsAllocation
// verifies that a packet of the tailroom entry point gets a first segment
// whose buffer ends where its allocation does, asked for no tailroom as much
// as for some.
//
// A write past such a buffer is outside the allocation, where the padding of a
// plain packet would absorb it.
func Test_HandleSegmentedPacketsWithTailroom_EndsEveryAskedBufferAtItsAllocation(
	t *testing.T,
) {
	harness, err := dataplaneut.NewHarness(dataplaneut.Config{
		CPMemory:    uint64(datasize.MB * 32),
		DPMemory:    uint64(datasize.MB * 4),
		WorkerCount: 1,
	})
	require.NoError(t, err)
	t.Cleanup(harness.Free)
	// One length for each padding the alignment of an allocation can call
	// for behind such a buffer, none included.
	packets := make([][][]byte, 5)
	for idx := range packets {
		packets[idx] = [][]byte{make([]byte, 60+idx)}
	}

	for _, tc := range []struct {
		name    string
		entries []uint16
	}{
		{name: "an entry asking for none", entries: []uint16{0}},
		{name: "no list at all"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			result, err := harness.HandleSegmentedPacketsWithTailroom(
				tc.entries,
				packets...,
			)

			require.NoError(t, err)
			require.Len(t, result.Drop, len(packets))
			for idx := range packets {
				require.Equal(t, packets[idx][0], result.Drop[idx], "the bytes of the frame")
			}
			require.Len(t, result.InputSlack, len(packets))
			for idx := range packets {
				require.Zero(t, result.InputSlack[idx], "the first segment ends where its allocation does")
			}
			for _, descriptor := range result.DropDescriptors {
				require.Zero(t, descriptor.Tailroom, "the tailroom asked for")
			}
		})
	}

	// A plain packet keeps that padding behind its buffer.
	plain, err := harness.HandleSegmentedPackets(packets...)

	require.NoError(t, err)
	require.Len(t, plain.InputSlack, len(packets))
	require.NotZero(t, plain.InputSlack[0], "the padding behind a plain first segment")
	require.Zero(t, plain.InputSlack[len(packets)-1], "a buffer needing no padding")
}
