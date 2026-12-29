package trafgen_test

import (
	"math"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	trafgenfb "github.com/yanet-platform/yanet2/modules/trafgen/controlplane/trafgenfb/v1"
)

// FuzzTrafgen checks that replay emits an unchanged frame or skips it without
// retaining any packet buffers.
func FuzzTrafgen(f *testing.F) {
	harness, service, _ := setupTrafgen(f, &trafgenfb.SettingsT{})
	for _, frame := range frames() {
		f.Add(frame)
	}
	f.Fuzz(func(t *testing.T, frame []byte) {
		if len(frame) > math.MaxUint16 {
			t.Skip()
		}
		publish(t, service, &trafgenfb.SettingsT{RatePps: 2000, Data: frame, Lengths: []uint32{uint32(len(frame))}})
		start := time.Unix(1700000000, 0)
		require.NoError(t, harness.SetTime(start))
		_, err := harness.Round(0, 0)
		require.NoError(t, err)
		require.NoError(t, harness.SetTime(start.Add(time.Millisecond)))
		result, err := harness.Round(0, 0)
		require.NoError(t, err)
		require.Zero(t, result.OutstandingMbufs)
		if len(result.Output) != 0 {
			require.Equal(t, [][]byte{frame}, result.Output)
		}
	})
}
