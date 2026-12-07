//go:build linux && (amd64 || arm64)

package helperproto_test

import (
	"math"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
)

// Test_FrameMapping_DistinctBases verifies that frame and mark locations refer
// to the same bytes across independently placed mappings.
func Test_FrameMapping_DistinctBases(t *testing.T) {
	file, err := helperproto.NewFile("frame-locations")
	require.NoError(t, err)
	defer file.Close()
	offsets := []uint64{64, 256}
	lengths := []uint16{61, 70}
	layout, err := helperproto.NewFrameLayout(offsets, lengths, 512, 3)
	require.NoError(t, err)
	clear(offsets)
	clear(lengths)
	require.NoError(t, file.Truncate(layout.Size()))
	open := func() *helperproto.FrameMapping {
		mapping, err := layout.Map(file)
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, mapping.Close()) })
		return mapping
	}
	client, worker := open(), open()
	require.NotEqual(t, uintptr(unsafe.Pointer(client.MarkCount)), uintptr(unsafe.Pointer(worker.MarkCount)))
	*client.MarkCount = 1
	client.Marks[0] = helperproto.Range{Offset: 256, Size: 64}
	require.Equal(t, client.Marks[:1], worker.Marks[:*worker.MarkCount])
	for idx, frame := range client.Frames {
		frame[0] = byte(idx + 1)
		require.Equal(t, frame, worker.Frames[idx])
		require.Equal(t, len(frame), cap(frame))
	}
}

// Test_FrameMapping_RejectsInvalidRoom verifies that locations must fit both
// the shared file and the packet portion before the mark table.
func Test_FrameMapping_RejectsInvalidRoom(t *testing.T) {
	file, err := helperproto.NewFile("short-frame-arena")
	require.NoError(t, err)
	defer file.Close()
	layout, err := helperproto.NewFrameLayout([]uint64{0}, []uint16{60}, 64, 0)
	require.NoError(t, err)
	_, err = layout.Map(file)
	require.Error(t, err)
	require.NoError(t, file.Truncate(128))
	_, err = helperproto.NewFrameLayout([]uint64{16}, []uint16{60}, 64, 1)
	require.Error(t, err)
	_, err = helperproto.NewFrameLayout(nil, nil, 8, math.MaxUint64)
	require.Error(t, err)
}
