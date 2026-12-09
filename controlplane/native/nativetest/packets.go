//go:build linux && (amd64 || arm64)

package nativetest

import (
	"errors"
	"fmt"
	"math"
	"slices"
	"sync"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/gopacket/gopacket"

	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

// The sizes of the mbuf and packet descriptors the packets are built of.
const (
	mbufSize   = int(unsafe.Sizeof(helperproto.RteMbuf{}))
	packetSize = int(unsafe.Sizeof(helperproto.Packet{}))
	headroom   = int(helperproto.MbufHeadroom)
)

// refused returns an error of input the dataplane refuses, the helper
// staying usable.
func refused(errno syscall.Errno, format string, args ...any) error {
	return fmt.Errorf("%s: %w: %w", fmt.Sprintf(format, args...), ErrRefused, errno)
}

// address returns the helper's address of a place in the storage.
func (m *Dataplane) address(pointer unsafe.Pointer) shm.Local {
	return shm.Local(m.helperBase + uint64(uintptr(pointer)-uintptr(unsafe.Pointer(&m.memory.Bytes[0]))))
}

// sliceAddress returns the helper's address of the elements, zero for
// none.
func sliceAddress[T any](m *Dataplane, elements []T) shm.Local {
	if len(elements) == 0 {
		return 0
	}
	return m.address(unsafe.Pointer(&elements[0]))
}

// local returns this process's pointer for the helper's address, nil for
// zero.
func (m *Dataplane) local(address shm.Local) unsafe.Pointer {
	if address == 0 {
		return nil
	}
	return unsafe.Add(unsafe.Pointer(&m.memory.Bytes[0]), uint64(address)-m.helperBase)
}

// scratch holds what one request takes from the packet zone and frees
// after it.
type scratch struct {
	dataplane *Dataplane
	packets   *layout.BlockAllocator
	blocks    []unsafe.Pointer
	sizes     []uintptr
	// Err is the first allocation that failed.
	Err error
}

func (m *Dataplane) newScratch() *scratch {
	return &scratch{dataplane: m, packets: m.packets}
}

// Alloc returns zeroed bytes of the packet zone, nil once one allocation
// failed.
func (m *scratch) Alloc(size int) unsafe.Pointer {
	if m.Err != nil {
		return nil
	}
	block := shmalloc.Alloc(m.packets, uintptr(size))
	if block == nil {
		m.Err = fmt.Errorf("the packet zone has no %d bytes: %w", size, syscall.ENOMEM)
		return nil
	}
	clear(unsafe.Slice((*byte)(block), size))
	m.blocks = append(m.blocks, block)
	m.sizes = append(m.sizes, uintptr(size))
	return block
}

// Free returns every allocation to the packet zone.
func (m *scratch) Free() {
	for idx, block := range m.blocks {
		shmalloc.Free(m.packets, block, m.sizes[idx])
	}
	m.blocks, m.sizes = nil, nil
}

// scratchValue returns a zeroed value in the packet zone.
func scratchValue[T any](m *scratch) *T {
	var value T
	return (*T)(m.Alloc(int(unsafe.Sizeof(value))))
}

// scratchArray returns count zeroed elements in the packet zone, nil for
// none.
func scratchArray[T any](m *scratch, count int) []T {
	var value T
	if count == 0 {
		return nil
	}
	block := m.Alloc(count * int(unsafe.Sizeof(value)))
	if block == nil {
		return nil
	}
	return unsafe.Slice((*T)(block), count)
}

// String returns the helper's address of the text with a terminating NUL.
func (m *scratch) String(text string) shm.Local {
	data := scratchArray[byte](m, len(text)+1)
	copy(data, text)
	return sliceAddress(m.dataplane, data)
}

// Strings returns the helper's address of an array of the texts, zero for
// none.
func (m *scratch) Strings(texts []string) shm.Local {
	table := scratchArray[shm.Local](m, len(texts))
	for idx := range table {
		table[idx] = m.String(texts[idx])
	}
	return sliceAddress(m.dataplane, table)
}

// buffer is the layout of a packet's head mbuf: the offset its bytes start
// at and the length of its buffer.
type buffer struct {
	Offset int
	Length int
}

// contiguous is a buffer of the frame and the headroom a received packet
// starts with, aligned as an mbuf.
func contiguous(length int) buffer {
	align := int(helperproto.MbufAlign)
	return buffer{Offset: headroom, Length: (headroom + length + align - 1) &^ (align - 1)}
}

// exact is a buffer of the frame and the headroom with the tailroom behind
// it.
func exact(tailroom int) func(int) buffer {
	return func(length int) buffer {
		return buffer{Offset: headroom, Length: headroom + length + tailroom}
	}
}

// segment builds an mbuf of the packet zone holding the data at the
// offset of its buffer, which follows it in its block. The mbuf belongs to
// no pool: the harness frees it into the zone.
func (m *Dataplane) segment(data []byte, shape buffer) (*helperproto.RteMbuf, error) {
	if err := fit(len(data), shape); err != nil {
		return nil, err
	}
	size := uintptr(mbufSize + shape.Length)
	block := shmalloc.Alloc(m.packets, size)
	if block == nil {
		return nil, fmt.Errorf("the packet zone has no %d bytes: %w", size, syscall.ENOMEM)
	}
	return m.fill(unsafe.Slice((*byte)(block), size), data, shape), nil
}

// fit refuses a buffer longer than an mbuf's length field holds.
func fit(length int, shape buffer) error {
	if shape.Length > math.MaxUint16 {
		return refused(syscall.EINVAL, "a segment of %d bytes does not fit a buffer", length)
	}
	return nil
}

// fill lays an mbuf out at the start of the memory, its buffer behind it,
// holding the data at the offset of the buffer.
func (m *Dataplane) fill(memory []byte, data []byte, shape buffer) *helperproto.RteMbuf {
	clear(memory)
	copy(memory[mbufSize+shape.Offset:], data)
	mbuf := (*helperproto.RteMbuf)(unsafe.Pointer(&memory[0]))
	mbuf.BufAddr = m.address(unsafe.Add(unsafe.Pointer(&memory[0]), mbufSize))
	mbuf.BufLen = uint16(shape.Length)
	mbuf.DataOff = uint16(shape.Offset)
	mbuf.DataLen = uint16(len(data))
	mbuf.PktLen = uint32(len(data))
	mbuf.Refcnt = 1
	mbuf.NbSegs = 1
	// Any port but the invalid one.
	mbuf.Port = 1
	return mbuf
}

// newPacket builds a packet of the segments in the packet zone, its head
// laid out as the function says, and its descriptor at the start of the
// head's buffer.
func (m *Dataplane) newPacket(segments [][]byte, head func(int) buffer) (*helperproto.Packet, error) {
	total := 0
	for _, segment := range segments {
		total += len(segment)
	}
	if len(segments) == 0 || len(segments) > math.MaxUint16 || total == 0 || total > math.MaxUint16 {
		return nil, refused(syscall.EINVAL, "%d segments of %d bytes make no packet", len(segments), total)
	}
	var mbufs []*helperproto.RteMbuf
	for idx, data := range segments {
		shape := buffer{Length: len(data)}
		if idx == 0 {
			shape = head(len(data))
		}
		mbuf, err := m.segment(data, shape)
		if err != nil {
			for _, built := range mbufs {
				shmalloc.Free(m.packets, unsafe.Pointer(built), uintptr(mbufSize)+uintptr(built.BufLen))
			}
			return nil, err
		}
		if idx > 0 {
			mbufs[idx-1].Next = m.address(unsafe.Pointer(mbuf))
		}
		mbufs = append(mbufs, mbuf)
	}
	mbufs[0].NbSegs = uint16(len(segments))
	mbufs[0].PktLen = uint32(total)
	packet := (*helperproto.Packet)(m.local(mbufs[0].BufAddr))
	packet.Mbuf = m.address(unsafe.Pointer(mbufs[0]))
	return packet, nil
}

// buildLocked builds a packet in the packet zone of each frame's segments,
// the head of each laid out as the function says for its index.
func (m *Dataplane) buildLocked(frames [][][]byte, head func(int) func(int) buffer) ([]*helperproto.Packet, error) {
	packets := make([]*helperproto.Packet, 0, len(frames))
	for idx, segments := range frames {
		packet, err := m.newPacket(segments, head(idx))
		if err != nil {
			return nil, errors.Join(fmt.Errorf("packet %d: %w", idx, err), m.freeLocked(packets))
		}
		packets = append(packets, packet)
	}
	return packets, nil
}

// pooledLocked takes an mbuf of the harness's pool for each frame and
// builds its packet there, as a worker receives one.
//
// A frame larger than a pool's mbuf holds is refused before any is taken;
// a pool short of mbufs refuses them all.
func (m *Dataplane) pooledLocked(frames [][]byte) ([]*helperproto.Packet, error) {
	for idx, frame := range frames {
		if len(frame) > int(helperproto.MbufSize)-headroom {
			return nil, refused(syscall.EMSGSIZE, "frame %d of %d bytes does not fit an mbuf", idx, len(frame))
		}
	}
	if len(frames) == 0 {
		return nil, nil
	}
	scratch := m.newScratch()
	defer scratch.Free()
	mbufs := scratchArray[shm.Local](scratch, len(frames))
	if scratch.Err != nil {
		return nil, scratch.Err
	}
	request := helperproto.Request{Op: uint64(helperproto.OpAlloc), Address: uint64(sliceAddress(m, mbufs)), Count: uint64(len(mbufs))}
	if _, err := m.exchangeLocked("allocate", request); err != nil {
		return nil, err
	}
	// The pool takes its mbufs from blocks this process may have freed.
	Unpoison(m.memory.Bytes[m.cpEnd:])
	packets := make([]*helperproto.Packet, len(frames))
	for idx, frame := range frames {
		mbuf := (*helperproto.RteMbuf)(m.local(mbufs[idx]))
		copy(unsafe.Slice((*byte)(m.local(mbuf.BufAddr)), mbuf.BufLen)[mbuf.DataOff:], frame)
		mbuf.DataLen, mbuf.PktLen = uint16(len(frame)), uint32(len(frame))
		packets[idx] = (*helperproto.Packet)(m.local(mbuf.BufAddr))
		*packets[idx] = helperproto.Packet{Mbuf: mbufs[idx]}
	}
	return packets, nil
}

// link links the packets into a list and puts its ends into the request.
func (m *Dataplane) link(request *helperproto.Request, packets []*helperproto.Packet) {
	for idx, packet := range packets {
		packet.Next = 0
		if idx > 0 {
			packets[idx-1].Next = m.address(unsafe.Pointer(packet))
		}
	}
	if len(packets) != 0 {
		request.First = uint64(m.address(unsafe.Pointer(packets[0])))
		request.Last = uint64(m.address(unsafe.Pointer(&packets[len(packets)-1].Next)))
	}
}

// freeLocked has the helper free the packets.
func (m *Dataplane) freeLocked(packets []*helperproto.Packet) error {
	if len(packets) == 0 {
		return nil
	}
	request := helperproto.Request{Op: uint64(helperproto.OpFree)}
	m.link(&request, packets)
	_, err := m.exchangeLocked("free", request)
	return err
}

// parseLocked has the helper parse the packets and returns a verdict for
// each.
func (m *Dataplane) parseLocked(packets []*helperproto.Packet) ([]bool, error) {
	if len(packets) == 0 {
		return nil, nil
	}
	scratch := m.newScratch()
	defer scratch.Free()
	verdicts := scratchArray[byte](scratch, len(packets))
	if scratch.Err != nil {
		return nil, scratch.Err
	}
	request := helperproto.Request{Op: uint64(helperproto.OpParse), Address: uint64(sliceAddress(m, verdicts))}
	m.link(&request, packets)
	if _, err := m.exchangeLocked("parse", request); err != nil {
		return nil, err
	}
	accepted := make([]bool, len(packets))
	for idx, verdict := range verdicts {
		accepted[idx] = verdict == 1
	}
	return accepted, nil
}

// admitLocked has the helper parse the packets and free them all should
// one not parse.
func (m *Dataplane) admitLocked(packets []*helperproto.Packet) error {
	accepted, err := m.parseLocked(packets)
	if err != nil {
		return errors.Join(err, m.freeLocked(packets))
	}
	if idx := slices.Index(accepted, false); idx >= 0 {
		return errors.Join(refused(syscall.EINVAL, "packet %d does not parse", idx), m.freeLocked(packets))
	}
	return nil
}

// devicesLocked returns the device of each of count packets: the ids
// given, then device zero.
func (m *Dataplane) devicesLocked(scratch *scratch, ids []uint16, count int) ([]uint16, error) {
	for idx, id := range ids {
		if int(id) >= m.devices {
			return nil, refused(syscall.EINVAL, "device id %d at packet %d exceeds topology device count %d", id, idx, m.devices)
		}
	}
	devices := scratchArray[uint16](scratch, count)
	copy(devices, ids)
	return devices, scratch.Err
}

// round describes a round of packets: the request that runs them, the
// devices they arrive on and whether their output is copied whole.
type round struct {
	Name    string
	Request helperproto.Request
	Devices []uint16
	Whole   bool
	// Edit changes the parsed packets before they run.
	Edit func([]*helperproto.Packet)
	// Begin opens a round of the worker first, under the same lock.
	Begin bool
}

// run builds the packets, has the helper admit them, runs the round on
// them and returns what it put out and dropped, the input left on neither
// list freed when the configuration says.
func (m *Dataplane) run(round round, build func() ([]*helperproto.Packet, error)) (*RoundResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if worker := round.Request.Worker; worker >= uint64(m.workers) {
		return nil, refused(syscall.EINVAL, "worker %d exceeds topology worker count %d", int(worker), m.workers)
	}
	if round.Begin {
		begin := helperproto.Request{Op: uint64(helperproto.OpBeginRound), Worker: round.Request.Worker}
		if _, err := m.exchangeLocked("begin round", begin); err != nil {
			return nil, err
		}
	}
	packets, err := build()
	if err == nil {
		err = m.admitLocked(packets)
	}
	if err != nil {
		return nil, err
	}
	if round.Edit != nil {
		round.Edit(packets)
	}
	scratch := m.newScratch()
	defer scratch.Free()
	request := round.Request
	devices, err := m.devicesLocked(scratch, round.Devices, len(packets))
	if err != nil {
		return nil, errors.Join(err, m.freeLocked(packets))
	}
	request.Address = uint64(sliceAddress(m, devices))
	m.link(&request, packets)
	report, runErr := m.exchangeLocked(round.Name, request)
	if m.failure.Load() != nil {
		return nil, runErr
	}
	result, lost := m.resultLocked(report, round.Whole, packets)
	// The lost inputs go first, so the release counts what remains.
	if m.reclaimLostPackets {
		err = m.freeLocked(lost)
	}
	release, releaseErr := m.exchangeLocked("release", helperproto.Request{Op: uint64(helperproto.OpRelease)})
	if err = errors.Join(runErr, err, releaseErr); err != nil {
		return nil, err
	}
	result.OutstandingMbufs = release.Outstanding
	return result, nil
}

// resultLocked reads the lists of the round's report in place and returns
// them with the input on neither.
func (m *Dataplane) resultLocked(report helperproto.Report, whole bool, input []*helperproto.Packet) (*RoundResult, []*helperproto.Packet) {
	// The helper's pool takes its mbufs from blocks this process may have
	// freed.
	Unpoison(m.memory.Bytes[m.cpEnd:])
	listed := map[*helperproto.Packet]bool{}
	result := &RoundResult{HeldMbufs: report.Outstanding}
	result.Output, result.OutputDescriptors, result.OutputFlags = m.readList(shm.Local(report.Output), whole, listed)
	result.Drop, result.DropDescriptors, _ = m.readList(shm.Local(report.Drop), whole, listed)
	var lost []*helperproto.Packet
	for _, packet := range input {
		if !listed[packet] {
			lost = append(lost, packet)
		}
	}
	return result, lost
}

// readList copies the bytes of each packet of the list, of its head
// segment alone unless whole, its descriptor and flags, and notes the
// packet.
func (m *Dataplane) readList(first shm.Local, whole bool, listed map[*helperproto.Packet]bool) ([][]byte, []helperproto.PacketDescriptor, []uint16) {
	var frames [][]byte
	var descriptors []helperproto.PacketDescriptor
	var flags []uint16
	for address := first; address != 0; {
		packet := (*helperproto.Packet)(m.local(address))
		listed[packet] = true
		mbuf := (*helperproto.RteMbuf)(m.local(packet.Mbuf))
		var frame []byte
		for segment := mbuf; segment != nil; segment = (*helperproto.RteMbuf)(m.local(segment.Next)) {
			frame = append(frame, m.segmentData(segment)...)
			if !whole {
				break
			}
		}
		frames = append(frames, frame)
		descriptors = append(descriptors, helperproto.PacketDescriptor{
			NetworkOffset:   packet.NetworkHeader.Offset,
			TransportOffset: packet.TransportHeader.Offset,
			RecircRemaining: packet.RecircRemaining,
			Headroom:        uint16(max(int(mbuf.DataOff)-packetSize, 0)),
			Tailroom:        mbuf.BufLen - mbuf.DataOff - mbuf.DataLen,
			TransportType:   packet.TransportHeader.Type,
		})
		flags = append(flags, packet.Flags)
		address = packet.Next
	}
	return frames, descriptors, flags
}

// segmentData returns the bytes of a segment in place.
func (m *Dataplane) segmentData(mbuf *helperproto.RteMbuf) []byte {
	return unsafe.Slice((*byte)(m.local(mbuf.BufAddr)), mbuf.BufLen)[mbuf.DataOff : mbuf.DataOff+mbuf.DataLen]
}

// whole makes each frame a packet of one segment.
func whole(frames [][]byte) [][][]byte {
	segments := make([][][]byte, len(frames))
	for idx, frame := range frames {
		segments[idx] = [][]byte{frame}
	}
	return segments
}

// every lays every packet's head out the same.
func every(shape func(int) buffer) func(int) func(int) buffer {
	return func(int) func(int) buffer { return shape }
}

// Round runs one round of the frames on a worker, all received on one
// device, and returns the frames it put out and dropped.
//
// Each frame is a packet in an mbuf of the harness's pool, as a worker
// receives it. A round without frames lets the workers acknowledge the
// published generation and publish the time.
func (m *Dataplane) Round(worker int, device uint16, frames ...[]byte) (*RoundResult, error) {
	return m.run(round{
		Name:    "round",
		Request: helperproto.Request{Op: uint64(helperproto.OpRound), Worker: uint64(worker)},
		Devices: slices.Repeat([]uint16{device}, len(frames)),
		Whole:   true,
	}, func() ([]*helperproto.Packet, error) { return m.pooledLocked(frames) })
}

// SegmentedRound runs a round with each frame's segments kept as separate
// mbufs and returns only the head segment's bytes for outputs and drops.
//
// Every frame is parsed before the round runs. An empty segment list, a
// zero-length payload or a parse failure refuses the request and releases
// the whole batch; a later valid round can still run.
func (m *Dataplane) SegmentedRound(worker int, device uint16, frames ...[][]byte) (*RoundResult, error) {
	return m.segmentedRound(worker, device, nil, nil, frames)
}

// SegmentedRoundWithTailroom leaves each first mbuf exactly the specified
// room to grow. Omitted entries leave zero bytes.
func (m *Dataplane) SegmentedRoundWithTailroom(worker int, device uint16, tailroom []uint16, frames ...[][]byte) (*RoundResult, error) {
	return m.segmentedRound(worker, device, tailroom, nil, frames)
}

// SegmentedRoundWithHeadroom limits the prepend space of the leading frames.
//
// Omitted entries keep their default headroom. A limit larger than the
// available space or more limits than frames refuses the entire round.
func (m *Dataplane) SegmentedRoundWithHeadroom(worker int, device uint16, headroom []uint16, frames ...[][]byte) (*RoundResult, error) {
	return m.segmentedRound(worker, device, nil, headroom, frames)
}

func (m *Dataplane) segmentedRound(worker int, device uint16, tailroom, limits []uint16, frames [][][]byte) (*RoundResult, error) {
	if len(tailroom) > len(frames) || len(limits) > len(frames) || slices.ContainsFunc(limits, func(limit uint16) bool { return int(limit) > headroom-packetSize }) {
		return nil, refused(syscall.EINVAL, "%d tailroom entries and headroom limits %v for %d packets of %d bytes of headroom", len(tailroom), limits, len(frames), headroom-packetSize)
	}
	return m.run(round{
		Name:    "segmented round",
		Request: helperproto.Request{Op: uint64(helperproto.OpRound), Worker: uint64(worker)},
		Devices: slices.Repeat([]uint16{device}, len(frames)),
		// A limit moves the parsed frame towards the start of its buffer.
		Edit: func(packets []*helperproto.Packet) {
			for idx, limit := range limits {
				mbuf := (*helperproto.RteMbuf)(m.local(packets[idx].Mbuf))
				buffer := unsafe.Slice((*byte)(m.local(mbuf.BufAddr)), mbuf.BufLen)
				offset := uint16(packetSize) + limit
				copy(buffer[offset:], buffer[mbuf.DataOff:mbuf.DataOff+mbuf.DataLen])
				mbuf.DataOff = offset
			}
		},
	}, func() ([]*helperproto.Packet, error) {
		return m.buildLocked(frames, func(idx int) func(int) buffer {
			if idx < len(tailroom) {
				return exact(int(tailroom[idx]))
			}
			return exact(0)
		})
	})
}

// ParseFrames reports whether the dataplane parser accepts each contiguous
// frame, in input order, without dispatching it.
//
// Each frame's buffer holds the headroom and the frame alone, unaligned, so
// a frame takes the largest buffer an mbuf has.
func (m *Dataplane) ParseFrames(frames ...[]byte) ([]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	packets, err := m.buildLocked(whole(frames), every(exact(0)))
	if err != nil {
		return nil, err
	}
	accepted, err := m.parseLocked(packets)
	return accepted, errors.Join(err, m.freeLocked(packets))
}

// Stage is a device entry a stage runs: the worker it runs on, the
// device's slot in the published generation, which may lie past the
// topology's ports, and its direction.
type Stage struct {
	Worker      int
	Device      uint16
	Output      bool
	PacketFlags uint16
}

// RunStage runs a published device entry on the frames, with the entries
// its modules route them to, after a round that polls no entry, and
// returns the frames it put out and dropped.
func (m *Dataplane) RunStage(stage Stage, frames ...[]byte) (*RoundResult, error) {
	return m.runStage(stage, true, frames)
}

// BeginRound opens one worker iteration without polling its entries.
func (m *Dataplane) BeginRound(worker int) error {
	if worker < 0 || worker >= m.workers {
		return refused(syscall.EINVAL, "worker %d exceeds topology worker count %d", worker, m.workers)
	}
	_, err := m.exchange("begin round", helperproto.Request{Op: uint64(helperproto.OpBeginRound), Worker: uint64(worker)})
	return err
}

// RunOpenStage executes a placement in the worker's current iteration.
func (m *Dataplane) RunOpenStage(stage Stage, frames ...[]byte) (*RoundResult, error) {
	return m.runStage(stage, false, frames)
}

func (m *Dataplane) runStage(stage Stage, begin bool, frames [][]byte) (*RoundResult, error) {
	request := helperproto.Request{
		Op: uint64(helperproto.OpStage), Worker: uint64(stage.Worker),
		Device: uint64(stage.Device), Flags: uint64(stage.PacketFlags),
	}
	if stage.Output {
		request.Value = 1
	}
	return m.run(round{Name: "stage", Request: request, Begin: begin}, func() ([]*helperproto.Packet, error) {
		return m.buildLocked(whole(frames), every(exact(0)))
	})
}

// Result contains the decoded Ethernet frames from a packet round.
type Result struct {
	Output []*framework.PacketInfo
	Drop   []*framework.PacketInfo
}

// DecodePackets decodes both lists after their bytes have left the worker.
func DecodePackets(output, drop [][]byte) (*Result, error) {
	parse := func(frames [][]byte) ([]*framework.PacketInfo, error) {
		packets := make([]*framework.PacketInfo, len(frames))
		for idx, frame := range frames {
			packet, err := framework.NewPacketParser().ParsePacket(frame)
			if err != nil {
				return nil, fmt.Errorf("packet %d: %w", idx, err)
			}
			packets[idx] = packet
		}
		return packets, nil
	}
	parsedOutput, err := parse(output)
	if err != nil {
		return nil, fmt.Errorf("failed to parse output packets: %w", err)
	}
	parsedDrop, err := parse(drop)
	if err != nil {
		return nil, fmt.Errorf("failed to parse dropped packets: %w", err)
	}
	return &Result{Output: parsedOutput, Drop: parsedDrop}, nil
}

// HandlePackets runs one round of contiguous test packets on worker zero.
func (m *Dataplane) HandlePackets(packets ...gopacket.Packet) (*Result, error) {
	return m.HandlePacketsOnWorker(0, packets...)
}

// HandlePacketsOnWorker uses the selected worker and ingress device zero.
func (m *Dataplane) HandlePacketsOnWorker(worker int, packets ...gopacket.Packet) (*Result, error) {
	return m.packetRound(worker, nil, packets)
}

// HandlePacketsWithHashes overrides the hashes of the leading packets in order.
func (m *Dataplane) HandlePacketsWithHashes(hashes []uint32, packets ...gopacket.Packet) (*Result, error) {
	if len(hashes) > len(packets) {
		return nil, fmt.Errorf("hashes length %d exceeds packets length %d", len(hashes), len(packets))
	}
	return m.packetRound(0, hashes, packets)
}

func (m *Dataplane) packetRound(worker int, hashes []uint32, packets []gopacket.Packet) (*Result, error) {
	frames := xpacket.PacketsGoPayload(packets...)
	result, err := m.run(round{
		Name:    "packet round",
		Request: helperproto.Request{Op: uint64(helperproto.OpRound), Worker: uint64(worker)},
		Whole:   true,
		Edit: func(packets []*helperproto.Packet) {
			for idx, hash := range hashes {
				packets[idx].Hash = hash
			}
		},
	}, func() ([]*helperproto.Packet, error) { return m.buildLocked(whole(frames), every(contiguous)) })
	if err != nil {
		return nil, err
	}
	return DecodePackets(result.Output, result.Drop)
}

// BenchConfig selects ingress devices and whether to restore frame bytes
// and first-segment geometry between iterations.
type BenchConfig struct {
	DeviceIDs     []uint16
	ResetPayload  bool
	ResetGeometry bool
}

var warnUnoptimizedOnce sync.Once

// WarnUnoptimized labels unrepresentative benchmark numbers once per process.
func WarnUnoptimized(b *testing.B, optimized bool) {
	if !optimized {
		warnUnoptimizedOnce.Do(func() {
			b.Log("WARNING: dataplane built without optimizations (or with sanitizers); benchmark numbers are NOT representative — rebuild meson with buildtype=debugoptimized or release and b_sanitize=none.")
		})
	}
}

// benchBatch is a batch of packets the helper recycles, built of the
// frames and lent to the harness until released.
type benchBatch struct {
	Packets []*helperproto.Packet
	// Scratch holds the packets and their devices.
	Scratch *scratch
	// Frames are the packets' bytes in place.
	Frames [][]byte
}

// prepareBench builds a packet of each frame and lends the batch to the
// harness.
//
// The packets lie back to back in one block of the batch's own, as a
// driver's receive ring keeps them, and go with the batch.
func (m *Dataplane) prepareBench(frames [][]byte, config BenchConfig) (*benchBatch, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	batch := &benchBatch{Scratch: m.newScratch()}
	size := 0
	for idx, frame := range frames {
		if err := fit(len(frame), contiguous(len(frame))); err != nil {
			return nil, fmt.Errorf("packet %d: %w", idx, err)
		}
		size += mbufSize + contiguous(len(frame)).Length
	}
	block := batch.Scratch.Alloc(max(size, 1))
	if batch.Scratch.Err != nil {
		return nil, batch.Scratch.Err
	}
	for _, frame := range frames {
		shape := contiguous(len(frame))
		memory := unsafe.Slice((*byte)(block), mbufSize+shape.Length)
		block = unsafe.Add(block, len(memory))
		mbuf := m.fill(memory, frame, shape)
		packet := (*helperproto.Packet)(m.local(mbuf.BufAddr))
		packet.Mbuf = m.address(unsafe.Pointer(mbuf))
		batch.Packets = append(batch.Packets, packet)
		batch.Frames = append(batch.Frames, m.segmentData(mbuf))
	}
	accepted, err := m.parseLocked(batch.Packets)
	if idx := slices.Index(accepted, false); err == nil && idx >= 0 {
		err = refused(syscall.EINVAL, "packet %d does not parse", idx)
	}
	request := helperproto.Request{Op: uint64(helperproto.OpBenchPrepare), Count: uint64(len(frames))}
	if config.ResetPayload {
		request.Flags |= uint64(helperproto.ResetPayload)
	}
	if config.ResetGeometry {
		request.Flags |= uint64(helperproto.ResetGeometry)
	}
	if err == nil {
		var devices []uint16
		devices, err = m.devicesLocked(batch.Scratch, config.DeviceIDs, len(frames))
		request.Address = uint64(sliceAddress(m, devices))
	}
	if err == nil {
		m.link(&request, batch.Packets)
		_, err = m.exchangeLocked("prepare benchmark", request)
	}
	if err != nil {
		batch.Scratch.Free()
		return nil, err
	}
	return batch, nil
}

// runBench runs the rounds of the prepared batch and returns the time the
// helper took on them.
func (m *Dataplane) runBench(rounds uint64) (time.Duration, error) {
	report, err := m.exchange("benchmark", helperproto.Request{Op: uint64(helperproto.OpBenchRun), Value: rounds})
	return time.Duration(report.Value), err
}

// releaseBench takes the batch back from the harness and frees it.
func (m *Dataplane) releaseBench(batch *benchBatch) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, err := m.exchangeLocked("release benchmark", helperproto.Request{Op: uint64(helperproto.OpBenchRelease)})
	batch.Scratch.Free()
	return err
}

// MeasureRounds returns the time spent recycling the frames in the C worker.
func (m *Dataplane) MeasureRounds(rounds uint64, frames [][]byte, config BenchConfig) (time.Duration, error) {
	if !m.benchMu.TryLock() {
		return 0, errors.New("a benchmark batch is already prepared")
	}
	defer m.benchMu.Unlock()
	batch, err := m.prepareBench(frames, config)
	if err != nil {
		return 0, err
	}
	var elapsed time.Duration
	if len(frames) != 0 {
		elapsed, err = m.runBench(rounds)
	}
	return elapsed, errors.Join(err, m.releaseBench(batch))
}

// Bench times the worker loop in the helper, excluding request and reply I/O.
func (m *Dataplane) Bench(b *testing.B, packets []gopacket.Packet, config BenchConfig) {
	b.Helper()
	frames := xpacket.PacketsGoPayload(packets...)
	b.ResetTimer()
	b.StartTimer()
	elapsed, err := m.MeasureRounds(uint64(b.N), frames, config)
	b.StopTimer()
	if err != nil {
		b.Fatal(err)
	}
	WarnUnoptimized(b, m.buildOptimized)
	// The timed worker loop is entirely C. Go allocations during the
	// exchange belong to IPC; only its wall time is used for calibration.
	b.ReportMetric(0, "B/op")
	b.ReportMetric(0, "allocs/op")
	reportBenchMetrics(b, frames, elapsed)
}

// BenchRewriting returns timed callback work plus the helper's worker round,
// including C recycling and reset copies, excluding setup and synchronization.
//
// Before each round on worker zero the callback receives its zero-based index
// and the recycled frames in input order. Edit only bytes: lengths, header
// positions and the hash parsed from the seed stay fixed. A payload reset
// restores that round's edits; a geometry reset allows the worker to move
// headers. Modules must return every original descriptor without freeing or
// retaining it or changing its segment chain.
//
// The callback has exclusive access to the borrowed frames only until it
// returns. It may make synchronous dataplane calls with them; it must not
// retain the slices or leave another goroutine accessing them.
//
// The callback may pause the timer, even until it returns, but must not call
// ResetTimer. The Go calibration timer includes transport and stops on return.
// Go -benchmem results include client-side transport allocations.
func (m *Dataplane) BenchRewriting(
	b *testing.B,
	packets []gopacket.Packet,
	rewrite func(round int, frames [][]byte),
	config BenchConfig,
) time.Duration {
	b.Helper()
	if !m.benchMu.TryLock() {
		b.Fatal("a benchmark batch is already prepared")
	}
	defer m.benchMu.Unlock()
	batch, err := m.prepareBench(xpacket.PacketsGoPayload(packets...), config)
	if err != nil {
		b.Fatal(err)
	}
	defer func() {
		if err := m.releaseBench(batch); err != nil {
			b.Errorf("release benchmark batch: %v", err)
		}
	}()
	frames := slices.Clone(batch.Frames)
	var elapsed time.Duration
	b.ResetTimer()
	b.StartTimer()
	defer b.StopTimer()
	for round := range b.N {
		start := b.Elapsed()
		rewrite(round, frames)
		elapsed += b.Elapsed() - start
		b.StartTimer()
		for idx, frame := range frames {
			if len(frame) != len(batch.Frames[idx]) || unsafe.SliceData(frame) != unsafe.SliceData(batch.Frames[idx]) {
				b.Fatalf("round %d: callback replaced benchmark frame %d", round, idx)
			}
		}

		workerTime, err := m.runBench(1)
		if err != nil {
			b.Fatalf("round %d: %v", round, err)
		}
		elapsed += workerTime
	}
	b.StopTimer()
	WarnUnoptimized(b, m.buildOptimized)
	reportBenchMetrics(b, frames, elapsed)
	return elapsed
}

func reportBenchMetrics(b *testing.B, frames [][]byte, elapsed time.Duration) {
	b.ReportMetric(float64(elapsed.Nanoseconds())/float64(b.N), "ns/op")
	if elapsed > 0 {
		var bytes int64
		for _, frame := range frames {
			bytes += int64(len(frame))
		}
		seconds := elapsed.Seconds()
		b.ReportMetric(float64(b.N)*float64(bytes)*8/seconds/1e9, "Gbit/s")
		b.ReportMetric(float64(b.N)*float64(len(frames))/seconds/1e6, "Mpps")
	}
}
