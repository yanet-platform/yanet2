//go:build cgo && linux && (amd64 || arm64)

package main

//#include "lib/dataplane/packet/packet.h"
//#include "lib/utils/packet.h"
import "C"
import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"syscall"
	"unsafe"
)

type Packet C.struct_packet

var errParseRefused = errors.New("dataplane parser refused the frame")

// NewPacketFromSegments builds a chained (multi-segment) packet from the given
// segments, each copied into an mbuf segment of its own.
//
// Each input slice becomes one mbuf segment holding that segment alone,
// in a buffer rounded up to the alignment of the mbuf: an over-read past a
// segment's bytes is detectable by AddressSanitizer once past that rounding.
// The assembled head mbuf is parsed before the packet is returned.
// Returns an error if the segment count or total payload is zero or exceeds
// 65535, the first segment does not fit its mbuf buffer, or the C call fails.
func NewPacketFromSegments(segments [][]byte) (*Packet, error) {
	return newPacketFromSegments(segments, 0, false)
}

// NewPacketFromSegmentsWithTailroom is NewPacketFromSegments leaving tailroom
// bytes behind the first segment.
//
// A module that grows a packet takes the room behind its first segment before
// it chains another one. The buffer ends where that room does, none asked for
// as well, so a write past it, like a read past a segment, is detectable by
// AddressSanitizer. A first segment whose bytes and tailroom do not fit the
// buffer an mbuf can hold is refused.
func NewPacketFromSegmentsWithTailroom(
	segments [][]byte,
	tailroom uint16,
) (*Packet, error) {
	return newPacketFromSegments(segments, tailroom, true)
}

// newPacketFromSegments builds the packet, its first segment's buffer ending
// where its allocation does when bufferAtEnd.
func newPacketFromSegments(
	segments [][]byte,
	tailroom uint16,
	bufferAtEnd bool,
) (*Packet, error) {
	if len(segments) == 0 {
		return nil, fmt.Errorf("no segments provided: %w", syscall.EINVAL)
	}
	if len(segments) > math.MaxUint16 {
		return nil, fmt.Errorf("more than %d segments: %w", math.MaxUint16, syscall.EINVAL)
	}

	// Concatenate all segments into one contiguous payload buffer.
	total := 0
	for idx := range segments {
		if len(segments[idx]) > math.MaxUint16-total {
			return nil, fmt.Errorf("payload exceeds %d bytes: %w", math.MaxUint16, syscall.EINVAL)
		}
		total += len(segments[idx])
	}
	if total == 0 {
		return nil, fmt.Errorf("total payload size is zero: %w", syscall.EINVAL)
	}

	payload := make([]byte, 0, total)
	for idx := range segments {
		payload = append(payload, segments[idx]...)
	}

	// Build the per-segment size array.
	segSizes := make([]uint16, len(segments))
	for idx := range segments {
		segSizes[idx] = uint16(len(segments[idx]))
	}

	var pinner runtime.Pinner
	defer pinner.Unpin()
	pinner.Pin(&payload[0])
	pinner.Pin(&segSizes[0])

	packet := C.struct_packet{}
	packetInfo := C.struct_packet_info{
		data: (*C.uint8_t)(&payload[0]),
		size: C.uint16_t(len(payload)),
	}

	var rc C.int
	var err error
	if bufferAtEnd {
		rc, err = C.fill_packet_from_segments_with_tailroom(
			&packet,
			&packetInfo,
			(*C.uint16_t)(&segSizes[0]),
			C.size_t(len(segSizes)),
			C.uint16_t(tailroom),
		)
	} else {
		rc, err = C.fill_packet_from_segments(
			&packet,
			&packetInfo,
			(*C.uint16_t)(&segSizes[0]),
			C.size_t(len(segSizes)),
		)
	}
	if rc != 0 {
		// Only the parser receives a fully constructed chain.
		if packet.mbuf != nil {
			C.free_packet(&packet)
			return nil, errParseRefused
		}
		return nil, fmt.Errorf("create segmented packet: %w", err)
	}

	return (*Packet)(&packet), nil
}

func parseFrames(frames [][]byte) ([]byte, error) {
	accepted := make([]byte, len(frames))
	for idx, frame := range frames {
		packet, err := NewPacketFromSegments([][]byte{frame})
		if errors.Is(err, errParseRefused) {
			continue
		}
		if err != nil {
			return nil, fmt.Errorf("frame %d: %w", idx, err)
		}
		packet.Free()
		accepted[idx] = 1
	}
	return accepted, nil
}

func newPacket(frame []byte) (*Packet, error) {
	if len(frame) == 0 || len(frame) > math.MaxUint16 {
		return nil, fmt.Errorf("invalid packet length %d", len(frame))
	}
	packet := C.struct_packet{}
	var pinner runtime.Pinner
	defer pinner.Unpin()
	pinner.Pin(&frame[0])
	packetData := C.struct_packet_info{
		data: (*C.uint8_t)(&frame[0]),
		size: C.uint16_t(len(frame)),
	}

	rc := C.fill_packet_from_data(&packet, &packetData)
	if rc != 0 {
		return nil, fmt.Errorf("failed to create packet: rc=%d", rc)
	}

	return (*Packet)(&packet), nil
}

func (m *Packet) Data() []byte {
	data := C.packet_info((*C.struct_packet)(m))
	return unsafe.Slice((*byte)(data.data), data.size)
}

func (m *Packet) Next() *Packet {
	return (*Packet)((*C.struct_packet)(m).next)
}

// fragmentMetadata reports how the parser classified the packet: whether it
// carries real fragmentation, the fragment offset in the header's own units
// (IPv4: eight-byte blocks, IPv6: a byte offset), the transport type — the
// declared protocol with an unavailable-header tag for non-initial
// fragments — and the packet hash.
//
// It lives here because cgo is unavailable in _test.go files, and lets tests
// pin the parser's fragment contract through the CGO boundary without
// re-parsing frames independently.
func (m *Packet) fragmentMetadata() (
	fragmented bool,
	offset uint16,
	transportType uint16,
	hash uint32,
) {
	cPacket := (*C.struct_packet)(m)
	fragmented = cPacket.flags&(1<<C.PACKET_FLAG_FRAGMENTED) != 0
	offset = uint16(cPacket.fragment_offset)
	transportType = uint16(cPacket.transport_header._type)
	hash = uint32(cPacket.hash)
	return fragmented, offset, transportType, hash
}

func (m *Packet) Free() {
	C.free_packet((*C.struct_packet)(m))
}

type PacketList C.struct_packet_list

func (m *PacketList) First() *Packet {
	return (*Packet)((*C.struct_packet_list)(m).first)
}

func (m *PacketList) Count() int {
	count := 0
	for packet := m.First(); packet != nil; packet = packet.Next() {
		count++
	}
	return count
}

func (m *PacketList) Add(packet *Packet) {
	C.packet_list_add((*C.struct_packet_list)(m), (*C.struct_packet)(packet))
}

func NewPacketList(pinner *runtime.Pinner, packets []*Packet) *PacketList {
	packetList := PacketList{}
	pinner.Pin(&packetList)

	C.packet_list_init((*C.struct_packet_list)(&packetList))
	for _, packet := range packets {
		packetList.Add(packet)
	}

	return &packetList
}

func newFrameList(pinner *runtime.Pinner, frames [][]byte) (*PacketList, error) {
	list := NewPacketList(pinner, nil)
	for idx, frame := range frames {
		packet, err := newPacket(frame)
		if err != nil {
			list.Free()
			return nil, fmt.Errorf("packet %d: %w", idx, err)
		}
		pinner.Pin(packet)
		list.Add(packet)
	}
	return list, nil
}

func (m *PacketList) Free() {
	C.free_packet_list((*C.struct_packet_list)(m))
}
