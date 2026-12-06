package dataplane

//#cgo CFLAGS: -I../../..
//
//#include "lib/dataplane/packet/packet.h"
//#include "lib/dataplane/module/packet_front.h"
//#include "lib/utils/packet.h"
import "C"
import (
	"fmt"
	"math"
	"runtime"
	"unsafe"

	"github.com/gopacket/gopacket"
)

type PacketData struct {
	Payload []uint8
}

func NewPacketData(packet gopacket.Packet) PacketData {
	return PacketData{Payload: packet.Data()}
}

func PacketsData(packets ...gopacket.Packet) []PacketData {
	payload := make([]PacketData, 0, len(packets))
	for idx := range packets {
		payload = append(
			payload,
			PacketData{
				Payload: packets[idx].Data(),
			},
		)
	}
	return payload
}

type Packet C.struct_packet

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
		return nil, fmt.Errorf("failed to create segmented packet: no segments provided")
	}
	if len(segments) > math.MaxUint16 {
		return nil, fmt.Errorf("failed to create segmented packet: more than %d segments", math.MaxUint16)
	}

	// Concatenate all segments into one contiguous payload buffer.
	total := 0
	for idx := range segments {
		if len(segments[idx]) > math.MaxUint16-total {
			return nil, fmt.Errorf("failed to create segmented packet: payload exceeds %d bytes", math.MaxUint16)
		}
		total += len(segments[idx])
	}
	if total == 0 {
		return nil, fmt.Errorf("failed to create segmented packet: total payload size is zero")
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
	if bufferAtEnd {
		rc = C.fill_packet_from_segments_with_tailroom(
			&packet,
			&packetInfo,
			(*C.uint16_t)(&segSizes[0]),
			C.size_t(len(segSizes)),
			C.uint16_t(tailroom),
		)
	} else {
		rc = C.fill_packet_from_segments(
			&packet,
			&packetInfo,
			(*C.uint16_t)(&segSizes[0]),
			C.size_t(len(segSizes)),
		)
	}
	if rc != 0 {
		C.free_packet(&packet)
		return nil, fmt.Errorf("failed to create segmented packet: rc=%d", rc)
	}

	return (*Packet)(&packet), nil
}

func NewPacketFromData(data PacketData) (*Packet, error) {
	if len(data.Payload) == 0 || len(data.Payload) > math.MaxUint16 {
		return nil, fmt.Errorf("invalid packet length %d", len(data.Payload))
	}
	packet := C.struct_packet{}
	packetData := C.struct_packet_info{
		data: (*C.uint8_t)(&data.Payload[0]),
		size: C.uint16_t(len(data.Payload)),
	}

	rc := C.fill_packet_from_data(&packet, &packetData)
	if rc != 0 {
		return nil, fmt.Errorf("failed to create packet: rc=%d", rc)
	}

	return (*Packet)(&packet), nil
}

func (packet *Packet) Data() PacketData {
	data := C.packet_info((*C.struct_packet)(packet))
	size := data.size
	bytes := unsafe.Slice((*uint8)(data.data), size)
	return PacketData{
		Payload: bytes,
	}
}

func (packet *Packet) Next() *Packet {
	return (*Packet)((*C.struct_packet)(packet).next)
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

func (packet *Packet) Free() {
	C.free_packet((*C.struct_packet)(packet))
}

type PacketList C.struct_packet_list

func (packetList *PacketList) First() *Packet {
	return (*Packet)((*C.struct_packet_list)(packetList).first)
}

func (packetList *PacketList) Count() int {
	count := 0
	for packet := packetList.First(); packet != nil; packet = packet.Next() {
		count++
	}
	return count
}

func (packetList *PacketList) Add(packet *Packet) {
	C.packet_list_add((*C.struct_packet_list)(packetList), (*C.struct_packet)(packet))
}

func (packetList *PacketList) Data() []PacketData {
	packet := packetList.First()
	data := make([]PacketData, 0, packetList.Count())
	for {
		if packet == nil {
			break
		}
		data = append(data, packet.Data())
		packet = packet.Next()
	}
	return data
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

func NewPacketListFromPackets(pinner *runtime.Pinner, packets ...gopacket.Packet) (*PacketList, error) {
	data := PacketsData(packets...)
	return NewPacketListFromData(pinner, data...)
}

func NewPacketListFromData(pinner *runtime.Pinner, data ...PacketData) (*PacketList, error) {
	packetList := NewPacketList(pinner, make([]*Packet, 0))
	pinner.Pin(packetList)

	for idx := range data {
		packetData := data[idx]
		if len(packetData.Payload) > 0 {
			pinner.Pin(&packetData.Payload[0])
		}
		packet, err := NewPacketFromData(packetData)
		if err != nil {
			packetList.Free()
			return nil, fmt.Errorf("failed to create new packet from data at index %d: %v, packet_data=%v", idx, err, packetData.Payload)
		}
		pinner.Pin(packet)
		packetList.Add(packet)
	}
	return packetList, nil
}

func (packetList *PacketList) Free() {
	C.free_packet_list((*C.struct_packet_list)(packetList))
}

type PacketFront C.struct_packet_front

type PacketFrontPayload struct {
	Output [][]byte
	Input  [][]byte
	Drop   [][]byte
}

func NewPacketFront(
	pinner *runtime.Pinner,
	input *PacketList,
	output *PacketList,
	drop *PacketList,
) *PacketFront {
	packetFront := C.struct_packet_front{}
	pinner.Pin(&packetFront)

	C.packet_front_init(&packetFront)

	if input != nil {
		packetFront.input = *(*C.struct_packet_list)(input)
		packetFront.input_count = C.packet_list_count(&packetFront.input)
		packetFront.input_bytes = C.packet_list_bytes(&packetFront.input)
	}

	if output != nil {
		packetFront.output = *(*C.struct_packet_list)(output)
		packetFront.output_count = C.packet_list_count(&packetFront.output)
		packetFront.output_bytes = C.packet_list_bytes(&packetFront.output)
	}

	if drop != nil {
		packetFront.drop = *(*C.struct_packet_list)(drop)
		packetFront.drop_count = C.packet_list_count(&packetFront.drop)
		packetFront.drop_bytes = C.packet_list_bytes(&packetFront.drop)
	}

	return (*PacketFront)(&packetFront)
}

func (pf *PacketFront) InputList() *PacketList {
	return (*PacketList)(&(*C.struct_packet_front)(pf).input)
}

func (pf *PacketFront) OutputList() *PacketList {
	return (*PacketList)(&(*C.struct_packet_front)(pf).output)
}

func (pf *PacketFront) DropList() *PacketList {
	return (*PacketList)(&(*C.struct_packet_front)(pf).drop)
}

func (pf *PacketFront) Payload() PacketFrontPayload {
	raw := func(data []PacketData) [][]byte {
		result := make([][]byte, 0, len(data))
		for idx := range data {
			result = append(result, data[idx].Payload)
		}
		return result
	}
	return PacketFrontPayload{
		Output: raw(pf.OutputList().Data()),
		Input:  raw(pf.InputList().Data()),
		Drop:   raw(pf.DropList().Data()),
	}
}

func (pf *PacketFront) Free() {
	pf.OutputList().Free()
	pf.InputList().Free()
	pf.DropList().Free()
}

func NewPacketFrontFromPackets(pinner *runtime.Pinner, packets ...gopacket.Packet) (*PacketFront, error) {
	packetList, err := NewPacketListFromPackets(pinner, packets...)
	if err != nil {
		return nil, fmt.Errorf("failed to create packet list: %w", err)
	}
	return NewPacketFront(pinner, packetList, nil, nil), nil
}

func NewPacketFrontFromPayload(pinner *runtime.Pinner, payload [][]byte) (*PacketFront, error) {
	packets := []PacketData{}
	for idx := range payload {
		packets = append(packets, PacketData{
			Payload: payload[idx],
		})
	}
	packetList, err := NewPacketListFromData(pinner, packets...)
	if err != nil {
		return nil, fmt.Errorf("failed to create new packet list: %w", err)
	}
	return NewPacketFront(pinner, packetList, nil, nil), nil
}
