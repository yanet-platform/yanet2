//go:build linux && (amd64 || arm64)

package helperproto

import (
	"errors"
	"math"
	"os"
	"unsafe"
)

// FrameMapping holds the writable seed bytes and optional sanitizer marks.
type FrameMapping struct {
	Frames      [][]byte
	MarkCount   *uint64
	Marks       []Range
	PacketSlots []byte
	data        []byte
}

// FrameLayout describes a file of native packet slots followed by an optional
// count and table of sanitizer ranges.
type FrameLayout struct {
	frames                           []frameSpan
	packetEnd, rangesStart, capacity uint64
	size                             int
}

type frameSpan struct {
	Start, End uint64
}

// NewFrameLayout checks every extent before either endpoint can map a view.
func NewFrameLayout(offsets []uint64, lengths []uint16, packetEnd, capacity uint64) (*FrameLayout, error) {
	size := packetEnd
	const countSize = uint64(unsafe.Sizeof(uint64(0)))
	const rangeSize = uint64(unsafe.Sizeof(Range{}))
	if packetEnd > math.MaxInt {
		return nil, errors.New("benchmark rooms exceed address space")
	}
	var rangesStart uint64
	if capacity != 0 {
		if packetEnd%countSize != 0 || packetEnd > math.MaxInt-countSize || capacity > (math.MaxInt-countSize-packetEnd)/rangeSize {
			return nil, errors.New("invalid benchmark mark extent")
		}
		rangesStart = packetEnd + countSize
		size = rangesStart + capacity*rangeSize
	}
	if len(offsets) != len(lengths) {
		return nil, errors.New("benchmark frame count mismatch")
	}
	frames := make([]frameSpan, len(offsets))
	var end uint64
	for idx, start := range offsets {
		length := uint64(lengths[idx])
		if length == 0 || start < end || start > packetEnd || length > packetEnd-start {
			return nil, errors.New("invalid benchmark frame extent")
		}
		end = start + length
		frames[idx] = frameSpan{Start: start, End: end}
	}
	return &FrameLayout{
		frames: frames, packetEnd: packetEnd, rangesStart: rangesStart,
		capacity: capacity, size: int(size),
	}, nil
}

// Size returns the required file length.
func (m *FrameLayout) Size() int64 { return int64(m.size) }

// Map projects the checked layout into an already-sized file.
func (m *FrameLayout) Map(file *os.File) (*FrameMapping, error) {
	data, err := mapFile(file, 0, m.size, false)
	if err != nil {
		return nil, err
	}
	mapping := &FrameMapping{
		data: data, PacketSlots: data[:m.packetEnd:m.packetEnd],
		Frames: make([][]byte, len(m.frames)),
	}
	for idx, frame := range m.frames {
		mapping.Frames[idx] = data[frame.Start:frame.End:frame.End]
	}
	if m.capacity != 0 {
		mapping.MarkCount = (*uint64)(unsafe.Pointer(&data[m.packetEnd]))
		mapping.Marks = unsafe.Slice((*Range)(unsafe.Pointer(&data[m.rangesStart])), m.capacity)
	}
	return mapping, nil
}

// Close releases this process's view. A failed unmap retains ownership.
func (m *FrameMapping) Close() error {
	if err := unmap(m.data); err != nil {
		return err
	}
	*m = FrameMapping{}
	return nil
}
