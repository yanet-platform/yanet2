//go:build linux && (amd64 || arm64)

package nativetest

import (
	"cmp"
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

// arena takes a request's arrays from the scratch arena, from its start:
// requests run one at a time, so each starts with the whole arena.
type arena struct {
	dataplane *Dataplane
	memory    []byte
	used      int
	// Err is the first allocation that did not fit.
	Err error
}

func (m *Dataplane) newArena() arena {
	return arena{dataplane: m, memory: m.scratch}
}

// Alloc returns zeroed bytes of the arena, aligned to eight, nil once one
// allocation did not fit.
func (m *arena) Alloc(size int) unsafe.Pointer {
	start := (m.used + 7) &^ 7
	if m.Err != nil || size > len(m.memory)-start {
		m.Err = cmp.Or(m.Err, fmt.Errorf("the scratch arena has no %d bytes: %w", size, syscall.ENOMEM))
		return nil
	}
	m.used = start + size
	clear(m.memory[start:m.used])
	return unsafe.Pointer(&m.memory[start])
}

// scratchValue returns a zeroed value in the arena.
func scratchValue[T any](m *arena) *T {
	var value T
	return (*T)(m.Alloc(int(unsafe.Sizeof(value))))
}

// scratchArray returns count zeroed elements in the arena, nil for none.
func scratchArray[T any](m *arena, count int) []T {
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
func (m *arena) String(text string) shm.Local {
	data := scratchArray[byte](m, len(text)+1)
	copy(data, text)
	return sliceAddress(m.dataplane, data)
}

// Strings returns the helper's address of an array of the texts, zero for
// none.
func (m *arena) Strings(texts []string) shm.Local {
	table := scratchArray[shm.Local](m, len(texts))
	for idx := range table {
		table[idx] = m.String(texts[idx])
	}
	return sliceAddress(m.dataplane, table)
}

// bufferSize includes the headroom, frame and any space left to grow.
type bufferSize func(index, length int) int

func alignedBufferSize(_ int, length int) int {
	align := int(helperproto.MbufAlign)
	return (headroom + length + align - 1) &^ (align - 1)
}

// exact leaves no alignment padding after the requested tailroom.
func exact(tailroom []uint16) bufferSize {
	return func(idx, length int) int {
		size := headroom + length
		if idx < len(tailroom) {
			size += int(tailroom[idx])
		}
		return size
	}
}

// fit refuses a buffer longer than an mbuf's length field holds.
func fit(length, size int) error {
	if length > math.MaxUint16 || size > math.MaxUint16 {
		return refused(syscall.EINVAL, "a frame of %d bytes does not fit a buffer", length)
	}
	return nil
}

// newPacket builds one mbuf in the packet zone with the packet descriptor
// at the start of its headroom.
func (m *Dataplane) newPacket(data []byte, bufLen int) (*helperproto.Packet, error) {
	if len(data) == 0 {
		return nil, refused(syscall.EINVAL, "empty frame")
	}
	if err := fit(len(data), bufLen); err != nil {
		return nil, err
	}
	size := uintptr(mbufSize + bufLen)
	block := shmalloc.Alloc(m.packets, size)
	if block == nil {
		return nil, fmt.Errorf("the packet zone has no %d bytes: %w", size, syscall.ENOMEM)
	}
	memory := unsafe.Slice((*byte)(block), size)
	clear(memory)
	copy(memory[mbufSize+headroom:], data)
	mbuf := (*helperproto.RteMbuf)(block)
	buffer := unsafe.Add(block, mbufSize)
	mbuf.BufAddr = m.address(buffer)
	mbuf.BufLen = uint16(bufLen)
	mbuf.DataOff = uint16(headroom)
	mbuf.DataLen = uint16(len(data))
	mbuf.PktLen = uint32(len(data))
	mbuf.Refcnt = 1
	mbuf.NbSegs = 1
	// Any port but the invalid one.
	mbuf.Port = 1

	packet := (*helperproto.Packet)(buffer)
	packet.Mbuf = m.address(block)
	return packet, nil
}

// buildLocked builds a packet in the packet zone for each frame.
func (m *Dataplane) buildLocked(frames [][]byte, size bufferSize) ([]*helperproto.Packet, error) {
	packets := make([]*helperproto.Packet, 0, len(frames))
	for idx, frame := range frames {
		packet, err := m.newPacket(frame, size(idx, len(frame)))
		if err != nil {
			m.freePackets(packets)
			return nil, fmt.Errorf("packet %d: %w", idx, err)
		}
		packets = append(packets, packet)
	}
	return packets, nil
}

// freePackets returns packets this process built, and the helper does not
// hold, to the packet zone.
func (m *Dataplane) freePackets(packets []*helperproto.Packet) {
	for _, packet := range packets {
		mbuf := (*helperproto.RteMbuf)(m.local(packet.Mbuf))
		shmalloc.Free(m.packets, unsafe.Pointer(mbuf), uintptr(mbufSize)+uintptr(mbuf.BufLen))
	}
}

// built returns a round's builder that lists the packets in its request.
func (m *Dataplane) built(frames [][]byte, size bufferSize) func(*arena, *helperproto.Request) ([]*helperproto.Packet, error) {
	return func(_ *arena, request *helperproto.Request) ([]*helperproto.Packet, error) {
		packets, err := m.buildLocked(frames, size)
		m.link(request, packets)
		request.Count = uint64(len(packets))
		return packets, err
	}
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

// freeLocked has the helper free packets it holds.
func (m *Dataplane) freeLocked(packets []*helperproto.Packet) error {
	request := helperproto.Request{Op: uint64(helperproto.OpFree)}
	m.link(&request, packets)
	_, err := m.exchangeLocked("free", request)
	return err
}

// parseLocked has the helper parse the packets and returns a verdict for
// each.
func (m *Dataplane) parseLocked(scratch *arena, packets []*helperproto.Packet) ([]bool, error) {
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

// admitLocked has the helper parse the packets and refuses them should one
// not parse.
func (m *Dataplane) admitLocked(scratch *arena, packets []*helperproto.Packet) error {
	accepted, err := m.parseLocked(scratch, packets)
	if idx := slices.Index(accepted, false); err == nil && idx >= 0 {
		return parseFailure(idx)
	}
	return err
}

func parseFailure(idx int) error {
	return refused(syscall.EINVAL, "packet %d does not parse", idx)
}

// devicesLocked returns the device of each of count packets: the ids
// given, then device zero.
func (m *Dataplane) devicesLocked(scratch *arena, ids []uint16, count int) ([]uint16, error) {
	if err := m.checkDevices(ids); err != nil {
		return nil, err
	}
	devices := scratchArray[uint16](scratch, count)
	copy(devices, ids)
	return devices, scratch.Err
}

func (m *Dataplane) checkDevices(ids []uint16) error {
	for idx, id := range ids {
		if int(id) >= m.devices {
			return refused(syscall.EINVAL, "device id %d at packet %d exceeds topology device count %d", id, idx, m.devices)
		}
	}
	return nil
}

// round describes a round of packets: the request that runs them, the
// devices they arrive on and whether their output is copied whole.
type round struct {
	Name     string
	Request  helperproto.Request
	Devices  []uint16
	Whole    bool
	BootTime []uint64
	// Edit changes the packets once parsed, before they run.
	Edit func([]*helperproto.Packet)
	// Begin opens a round of the worker first, under the same lock.
	Begin bool
}

// run builds the packets, runs the round on them and returns what it put
// out and dropped, the input left on neither list freed when the
// configuration says.
//
// The helper parses the packets as the round takes them, unless an edit
// needs them parsed first.
func (m *Dataplane) run(round round, build func(*arena, *helperproto.Request) ([]*helperproto.Packet, error)) (*RoundResult, error) {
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
	scratch := m.newArena()
	request := round.Request
	if round.BootTime != nil {
		samples := scratchArray[uint64](&scratch, len(round.BootTime)+1)
		if scratch.Err != nil {
			return nil, scratch.Err
		}
		samples[0] = uint64(len(round.BootTime))
		copy(samples[1:], round.BootTime)
		request.Value = uint64(sliceAddress(m, samples))
	}
	packets, err := build(&scratch, &request)
	if err == nil && round.Edit != nil {
		if err = m.admitLocked(&scratch, packets); err == nil {
			round.Edit(packets)
			request.Flags = 1
		}
	}
	var devices []uint16
	if err == nil {
		devices, err = m.devicesLocked(&scratch, round.Devices, int(request.Count))
	}
	if err != nil {
		m.freePackets(packets)
		return nil, err
	}
	request.Address = uint64(sliceAddress(m, devices))
	report, runErr := m.exchangeLocked(round.Name, request)
	if m.failure.Load() != nil {
		return nil, runErr
	}
	result, lost := m.resultLocked(report, round.Whole, packets, m.reclaimLostPackets && runErr == nil)
	// The lost inputs go first, so the release counts what remains.
	if len(lost) != 0 {
		err = m.freeLocked(lost)
	}
	release, releaseErr := m.exchangeLocked("release", helperproto.Request{Op: uint64(helperproto.OpRelease)})
	if err = errors.Join(runErr, err, releaseErr); err != nil {
		return nil, err
	}
	result.OutstandingMbufs = release.Outstanding
	if round.BootTime != nil && report.Value != uint64(len(round.BootTime)) {
		return nil, fmt.Errorf("round used %d of %d boot time samples: %w", report.Value, len(round.BootTime), syscall.EPROTO)
	}
	return result, nil
}

// resultLocked reads the lists of the round's report in place and returns
// them, with the input on neither when asked to.
func (m *Dataplane) resultLocked(report helperproto.Report, whole bool, input []*helperproto.Packet, reclaim bool) (*RoundResult, []*helperproto.Packet) {
	var listed map[*helperproto.Packet]bool
	if reclaim {
		listed = map[*helperproto.Packet]bool{}
	}
	result := &RoundResult{HeldMbufs: report.Outstanding}
	result.Output, result.OutputDescriptors, result.OutputFlags = m.readList(shm.Local(report.Output), whole, listed)
	result.Drop, result.DropDescriptors, _ = m.readList(shm.Local(report.Drop), whole, listed)
	var lost []*helperproto.Packet
	for _, packet := range input {
		if reclaim && !listed[packet] {
			lost = append(lost, packet)
		}
	}
	return result, lost
}

// readList copies the bytes of each packet of the list, of its head
// segment alone unless whole, its descriptor and flags, and notes the
// packet when asked to.
func (m *Dataplane) readList(first shm.Local, whole bool, listed map[*helperproto.Packet]bool) ([][]byte, []helperproto.PacketDescriptor, []uint16) {
	var frames [][]byte
	var descriptors []helperproto.PacketDescriptor
	var flags []uint16
	for address := first; address != 0; {
		packet := (*helperproto.Packet)(m.local(address))
		if listed != nil {
			listed[packet] = true
		}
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
			FlowLabel:       packet.FlowLabel,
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

// Round runs one round of the frames on a worker, all received on one
// device, and returns the frames it put out and dropped.
//
// Each frame is a packet the helper builds in an mbuf of the harness's
// pool, as a worker receives it. A round without frames lets the workers
// acknowledge the published generation and publish the time.
func (m *Dataplane) Round(worker int, device uint16, frames ...[]byte) (*RoundResult, error) {
	return m.run(round{
		Name:    "round",
		Request: helperproto.Request{Op: uint64(helperproto.OpRound), Worker: uint64(worker)},
		Devices: slices.Repeat([]uint16{device}, len(frames)),
		Whole:   true,
	}, func(scratch *arena, request *helperproto.Request) ([]*helperproto.Packet, error) {
		table := scratchArray[helperproto.DataplaneHelperFrame](scratch, len(frames))
		if scratch.Err != nil {
			return nil, scratch.Err
		}
		for idx, frame := range frames {
			data := scratchArray[byte](scratch, len(frame))
			copy(data, frame)
			table[idx] = helperproto.DataplaneHelperFrame{Data: uint64(sliceAddress(m, data)), Length: uint64(len(frame))}
		}
		request.Frames, request.Count = uint64(sliceAddress(m, table)), uint64(len(frames))
		return nil, scratch.Err
	})
}

// SegmentedRound runs a round with exactly one segment per frame and
// returns the head segment's bytes for outputs and drops.
//
// A chain refuses the entire batch before mbuf allocation, including with custom
// headroom or tailroom. Empty frames and parse failures also refuse the
// round. A later valid round can still run.
func (m *Dataplane) SegmentedRound(worker int, device uint16, frames ...[][]byte) (*RoundResult, error) {
	return m.segmentedRound(worker, device, nil, nil, frames, false, nil)
}

// WholeSegmentedRound returns every segment of forwarded and dropped packets.
func (m *Dataplane) WholeSegmentedRound(worker int, device uint16, frames ...[][]byte) (*RoundResult, error) {
	return m.segmentedRound(worker, device, nil, nil, frames, true, nil)
}

// SegmentedRoundWithTailroom leaves each mbuf exactly the specified
// room to grow. Omitted entries leave zero bytes.
func (m *Dataplane) SegmentedRoundWithTailroom(worker int, device uint16, tailroom []uint16, frames ...[][]byte) (*RoundResult, error) {
	return m.segmentedRound(worker, device, tailroom, nil, frames, false, nil)
}

// SegmentedRoundWithHeadroom limits the prepend space of the leading frames.
//
// Omitted entries keep their default headroom. A limit larger than the
// available space or more limits than frames refuses the entire round.
func (m *Dataplane) SegmentedRoundWithHeadroom(worker int, device uint16, headroom []uint16, frames ...[][]byte) (*RoundResult, error) {
	return m.segmentedRound(worker, device, nil, headroom, frames, false, nil)
}

// TimedSegmentedRound supplies one millisecond value per boot clock read.
//
// An empty script asserts zero reads. MaxUint64 simulates a failure.
// A read count mismatch returns EPROTO after execution, so the round may
// already have changed state.
func (m *Dataplane) TimedSegmentedRound(worker int, device uint16, samples []uint64, headroom []uint16, frames ...[][]byte) (*RoundResult, error) {
	if samples == nil {
		return nil, refused(syscall.EINVAL, "missing boot time script")
	}
	return m.segmentedRound(worker, device, nil, headroom, frames, true, samples)
}

func (m *Dataplane) segmentedRound(worker int, device uint16, tailroom, limits []uint16, frames [][][]byte, whole bool, samples []uint64) (*RoundResult, error) {
	if len(tailroom) > len(frames) || len(limits) > len(frames) || slices.ContainsFunc(limits, func(limit uint16) bool { return int(limit) > headroom-packetSize }) {
		return nil, refused(syscall.EINVAL, "%d tailroom entries and headroom limits %v for %d packets of %d bytes of headroom", len(tailroom), limits, len(frames), headroom-packetSize)
	}
	data := make([][]byte, len(frames))
	for idx, segments := range frames {
		if len(segments) != 1 {
			return nil, refused(syscall.EINVAL, "packet %d: expected one segment, got %d", idx, len(segments))
		}
		data[idx] = segments[0]
	}
	round := round{
		Name:     "segmented round",
		BootTime: samples,
		Whole:    whole,
		Request:  helperproto.Request{Op: uint64(helperproto.OpRound), Worker: uint64(worker)},
		Devices:  slices.Repeat([]uint16{device}, len(frames)),
	}
	// A limit moves the parsed frame towards the start of its buffer.
	if len(limits) != 0 {
		round.Edit = func(packets []*helperproto.Packet) {
			for idx, limit := range limits {
				mbuf := (*helperproto.RteMbuf)(m.local(packets[idx].Mbuf))
				buffer := unsafe.Slice((*byte)(m.local(mbuf.BufAddr)), mbuf.BufLen)
				offset := uint16(packetSize) + limit
				copy(buffer[offset:], buffer[mbuf.DataOff:mbuf.DataOff+mbuf.DataLen])
				mbuf.DataOff = offset
			}
		}
	}
	return m.run(round, m.built(data, exact(tailroom)))
}

// RoundCheckpoint pauses at the first instrumented point without a clock read.
const RoundCheckpoint = math.MaxUint32

// TimedRoundPair runs workers 0 and 1 on independent frames. Both must
// reach their checkpoint or one-based boot-clock gate before resuming. A zero
// second gate instead runs worker 1 entirely during worker 0's pause.
// Failure after dispatch does not roll back packet effects.
func (m *Dataplane) TimedRoundPair(device uint16, frames [2][]byte, samples [2][]uint64, gate [2]uint32) ([2]*RoundResult, error) {
	return m.timedRoundPair(device, frames, samples, gate, nil)
}

// PausedRoundPair calls paused after worker 1 finishes and before worker 0
// resumes at its gate. The callback must not issue helper requests and
// must return within the pair's two-second deadline.
func (m *Dataplane) PausedRoundPair(device uint16, frames [2][]byte, samples [2][]uint64, gate uint32, paused func()) ([2]*RoundResult, error) {
	if paused == nil {
		return [2]*RoundResult{}, refused(syscall.EINVAL, "missing pause callback")
	}
	return m.timedRoundPair(device, frames, samples, [2]uint32{gate, 0}, paused)
}

func (m *Dataplane) timedRoundPair(device uint16, frames [2][]byte, samples [2][]uint64, gate [2]uint32, paused func()) (results [2]*RoundResult, err error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.requestError(); err != nil {
		return results, err
	}
	if m.workers < 2 || int(device) >= m.devices || gate[0] == 0 {
		return results, refused(syscall.EINVAL, "invalid paired workers, device or first gate")
	}
	scratch := m.newArena()
	requests := scratchArray[helperproto.Request](&scratch, 2)
	reports := scratchArray[helperproto.Report](&scratch, 2)
	for idx, script := range samples {
		if len(script) > math.MaxUint32 || (gate[idx] != RoundCheckpoint && int(gate[idx]) > len(script)) {
			return results, refused(syscall.EINVAL, "worker %d gate %d with %d samples", idx, gate[idx], len(script))
		}
		// Even a zero-read lane must install a non-null clock script.
		words := scratchArray[uint64](&scratch, len(script)+1)
		if scratch.Err != nil {
			return results, scratch.Err
		}
		words[0] = uint64(len(script))
		copy(words[1:], script)
		requests[idx] = helperproto.Request{Flags: uint64(gate[idx]), Value: uint64(sliceAddress(m, words))}
	}
	packets, err := m.buildLocked(frames[:], exact(nil))
	if err != nil {
		return results, err
	}
	for idx := range packets {
		requests[idx].Count = 1
		m.link(&requests[idx], packets[idx:idx+1])
	}
	request := helperproto.Request{
		Op:      uint64(helperproto.OpRoundPair),
		Device:  uint64(device),
		Address: uint64(sliceAddress(m, requests)),
		Value:   uint64(sliceAddress(m, reports)),
	}
	if paused != nil {
		request.Flags = 1
	}
	report, err := m.exchangeLocked("paired round", request)
	completed := false
	defer func() {
		if m.failure.Load() != nil {
			return
		}
		if errors.Is(err, syscall.EPROTO) {
			err = fmt.Errorf(
				"%w: boot clock reads: worker 0 used %d of %d, worker 1 used %d of %d",
				err, reports[0].Value, len(samples[0]), reports[1].Value, len(samples[1]),
			)
		}
		var lost []*helperproto.Packet
		for idx, lane := range reports {
			if lane.Status != 0 || (err != nil && !m.reclaimLostPackets) {
				continue
			}
			lane.Outstanding = report.Outstanding
			result, missing := m.resultLocked(lane, true, packets[idx:idx+1], m.reclaimLostPackets)
			results[idx] = result
			lost = append(lost, missing...)
		}
		if len(lost) != 0 {
			err = errors.Join(err, m.freeLocked(lost))
		}
		released, releaseErr := m.exchangeLocked("release pair", helperproto.Request{Op: uint64(helperproto.OpRelease)})
		if err = errors.Join(err, releaseErr); err != nil {
			results = [2]*RoundResult{}
			if !completed {
				m.record(err)
			}
			return
		}
		for _, result := range results {
			result.OutstandingMbufs = released.Outstanding
		}
	}()
	if err == nil && paused != nil {
		if report.Value != 1 {
			err = fmt.Errorf("missing pair pause: %w", syscall.EPROTO)
		} else {
			// Resume before cleanup even if the callback panics or exits.
			defer func() {
				report, err = m.exchangeLocked("resume pair", helperproto.Request{Op: uint64(helperproto.OpResumePair)})
			}()
			paused()
		}
	}
	completed = true
	return results, err
}

// ParseFrames reports whether the dataplane parser accepts each contiguous
// frame, in input order, without dispatching it.
//
// Each frame's buffer holds the headroom and the frame alone, unaligned, so
// a frame takes the largest buffer an mbuf has.
func (m *Dataplane) ParseFrames(frames ...[]byte) ([]bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	packets, err := m.buildLocked(frames, exact(nil))
	if err != nil {
		return nil, err
	}
	// The helper only reads them.
	defer m.freePackets(packets)
	scratch := m.newArena()
	return m.parseLocked(&scratch, packets)
}

// Stage is a device entry a stage runs: the worker it runs on, the
// device's slot in the published generation, which may lie past the
// topology's ports, and its direction.
type Stage struct {
	Worker      int
	Device      uint16
	Output      bool
	PacketFlags uint16
	// PacketLengths override the whole-packet lengths the mbufs of the
	// leading frames report.
	//
	// The first segment still holds just the frame, so a module that takes
	// one length for the other is caught.
	PacketLengths []uint32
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
	if len(stage.PacketLengths) > len(frames) {
		return nil, refused(syscall.EINVAL, "%d packet lengths for %d packets", len(stage.PacketLengths), len(frames))
	}
	request := helperproto.Request{
		Op: uint64(helperproto.OpStage), Worker: uint64(stage.Worker),
		Device: uint64(stage.Device), Flags: uint64(stage.PacketFlags),
	}
	if stage.Output {
		request.Value = 1
	}
	build := m.built(frames, exact(nil))
	return m.run(round{Name: "stage", Request: request, Begin: begin}, func(scratch *arena, request *helperproto.Request) ([]*helperproto.Packet, error) {
		packets, err := build(scratch, request)
		if err != nil {
			return packets, err
		}
		for idx, length := range stage.PacketLengths {
			(*helperproto.RteMbuf)(m.local(packets[idx].Mbuf)).PktLen = length
		}
		return packets, nil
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

// IndirectRound marks the head as indirect to exercise the pre-write guard.
func (m *Dataplane) IndirectRound(frame []byte) (*RoundResult, error) {
	r := round{Name: "indirect head", Request: helperproto.Request{Op: uint64(helperproto.OpRound)}, Whole: true}
	r.Edit = func(packets []*helperproto.Packet) {
		mbuf := (*helperproto.RteMbuf)(m.local(packets[0].Mbuf))
		mbuf.OlFlags |= 1 << 62 // RTE_MBUF_F_INDIRECT
	}
	return m.run(r, m.built([][]byte{frame}, alignedBufferSize))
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
	round := round{
		Name:    "packet round",
		Request: helperproto.Request{Op: uint64(helperproto.OpRound), Worker: uint64(worker)},
		Whole:   true,
	}
	if len(hashes) != 0 {
		round.Edit = func(packets []*helperproto.Packet) {
			for idx, hash := range hashes {
				packets[idx].Hash = hash
			}
		}
	}
	result, err := m.run(round, m.built(frames, alignedBufferSize))
	if err != nil {
		return nil, err
	}
	return DecodePackets(result.Output, result.Drop)
}

// BenchConfig controls dispatch and recycling of a fixed set of frames.
//
// The helper prepares the set once and submits it in input order to worker
// zero each round. Bursts share the worker state and simulated clock. Each
// frame keeps its ingress device and seed hash. For example, passing 8192
// packets with a burst size of 32 gives 256 worker calls per iteration
// over the same 8192 resident buffers.
type BenchConfig struct {
	DeviceIDs     []uint16
	ResetPayload  bool
	ResetGeometry bool
	// BurstSize limits each worker call to one RX burst (1–32 frames).
	//
	// Zero sends the entire set in one call, even if larger than 32.
	// A short final burst avoids padding or repeating frames.
	BurstSize int
	// BurstTimeStep advances simulated time before the first worker call
	// and every subsequent one, including a short final burst.
	//
	// Each step starts from the current time, including any time set by
	// the rewrite callback. The final time persists after batch release.
	// Zero leaves the clock unchanged. Negative steps are invalid.
	// Overflow stops the run before dispatching the affected burst.
	BurstTimeStep time.Duration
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

// prepareBench fills the helper's RX slots before it parses the seeds.
// Only the frame slices survive the request; callbacks may reuse scratch.
func (m *Dataplane) prepareBench(frames [][]byte, config BenchConfig) ([][]byte, error) {
	return m.prepareStreams([]WorkerBench{{Frames: frames, DeviceIDs: config.DeviceIDs}}, len(frames), config)
}

// One reservation keeps the RX layout and the lifetime of every input
// independent of the order in which the workers finish.
func (m *Dataplane) prepareStreams(streams []WorkerBench, count int, config BenchConfig) ([][]byte, error) {
	if config.BurstSize < 0 || config.BurstSize > int(helperproto.MaxBurstSize) {
		return nil, refused(
			syscall.EINVAL, "benchmark burst size %d outside [0, %d]",
			config.BurstSize, helperproto.MaxBurstSize,
		)
	}
	if config.BurstTimeStep < 0 {
		return nil, refused(syscall.EINVAL, "negative benchmark burst time step %s", config.BurstTimeStep)
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	scratch := m.newArena()
	table := scratchArray[helperproto.DataplaneHelperFrame](&scratch, count)
	devices := scratchArray[uint16](&scratch, count)
	if scratch.Err != nil {
		return nil, scratch.Err
	}
	first := 0
	for _, stream := range streams {
		if err := m.checkDevices(stream.DeviceIDs); err != nil {
			return nil, fmt.Errorf("worker %d: %w", stream.Worker, err)
		}
		copy(devices[first:first+len(stream.Frames)], stream.DeviceIDs)
		for idx, frame := range stream.Frames {
			if err := fit(len(frame), alignedBufferSize(idx, len(frame))); err != nil {
				return nil, fmt.Errorf("packet %d: %w", first+idx, err)
			}
			table[first+idx].Length = uint64(len(frame))
		}
		first += len(stream.Frames)
	}
	_, err := m.exchangeLocked("reserve benchmark", helperproto.Request{
		Op: uint64(helperproto.OpBenchReserve), Count: uint64(count),
		Frames: uint64(sliceAddress(m, table)), Address: uint64(sliceAddress(m, devices)),
	})
	if err != nil {
		return nil, err
	}
	batch := make([][]byte, count)
	base := uint64(sliceAddress(m, m.batchMemory))
	const prefix = uint64(mbufSize + headroom)
	const header = uint64(helperproto.RxHeader)
	limit := uint64(len(m.batchMemory))
	first = 0
	for _, stream := range streams {
		for idx, frame := range stream.Frames {
			entry := table[first+idx]
			offset := entry.Data - base
			length := uint64(len(frame))
			if offset < header+prefix || offset >= limit || length > limit-offset ||
				entry.Length != length || (entry.Data-prefix)%uint64(helperproto.MbufAlign) != 0 {
				err := fmt.Errorf("benchmark frame %d: invalid helper range %#x+%d", first+idx, entry.Data, entry.Length)
				return nil, errors.Join(err, m.releaseBenchLocked())
			}
			end := offset + length
			batch[first+idx] = m.batchMemory[offset:end:end]
		}
		first += len(stream.Frames)
	}
	// Check neighbors in address order before writing any seed. Only the
	// scratch table is disposable; callbacks borrow the original order.
	slices.SortFunc(table, func(left, right helperproto.DataplaneHelperFrame) int {
		return cmp.Compare(left.Data, right.Data)
	})
	for idx := 1; idx < len(table); idx++ {
		previous := table[idx-1]
		size := header + max(prefix+previous.Length, uint64(helperproto.MbufSize))
		if table[idx].Data-previous.Data < size {
			return nil, errors.Join(errors.New("overlapping benchmark frames"), m.releaseBenchLocked())
		}
	}
	first = 0
	for _, stream := range streams {
		for idx, frame := range stream.Frames {
			copy(batch[first+idx], frame)
		}
		first += len(stream.Frames)
	}
	request := helperproto.Request{
		Op:              uint64(helperproto.OpBenchPrepare),
		Count:           uint64(config.BurstSize),
		BurstTimeStepNs: uint64(config.BurstTimeStep),
	}
	if config.ResetPayload {
		request.Flags |= uint64(helperproto.ResetPayload)
	}
	if config.ResetGeometry {
		request.Flags |= uint64(helperproto.ResetGeometry)
	}
	if report, err := m.exchangeLocked("prepare benchmark", request); err != nil {
		if errors.Is(err, ErrRefused) && report.Value != 0 {
			err = parseFailure(int(report.Value - 1))
		}
		return nil, errors.Join(err, m.releaseBenchLocked())
	}
	return batch, nil
}

// runBench runs the rounds of the prepared batch and returns the time the
// helper took on them.
func (m *Dataplane) runBench(rounds uint64) (time.Duration, error) {
	report, err := m.exchange("benchmark", helperproto.Request{Op: uint64(helperproto.OpBenchRun), Value: rounds})
	return time.Duration(report.Value), err
}

func (m *Dataplane) releaseBench() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.releaseBenchLocked()
}

func (m *Dataplane) releaseBenchLocked() error {
	_, err := m.exchangeLocked("release benchmark", helperproto.Request{Op: uint64(helperproto.OpBenchRelease)})
	return err
}

// MeasureRounds returns the time spent recycling the frames in the C worker.
//
// Timing includes input scheduling, pipeline execution, result collection
// and packet restoration. Frame parsing and helper IPC are outside the timer.
//
// Setup models the worker's RX cache: each refill hands out slots in
// reverse order while frames keep their input order. The helper requests
// 2 MiB backing for populated pages before timing. If the kernel declines,
// the same layout runs on smaller pages.
func (m *Dataplane) MeasureRounds(rounds uint64, frames [][]byte, config BenchConfig) (time.Duration, error) {
	profile, err := m.measureRounds(rounds, frames, config, false)
	return profile.Elapsed, err
}

// ModuleProfile sums calls to one module type across all its instances.
// Packets counts the inputs to each call, including repeated visits.
type ModuleProfile struct {
	Elapsed time.Duration
	Calls   uint64
	Packets uint64
}

// RoundProfile reports wall time across all passes over the input.
//
// Pipeline includes the module handlers and their timing overhead. Modules
// contains only the types called. Elapsed also includes work outside the
// four stages, such as preparing each worker round and taking snapshots.
type RoundProfile struct {
	Elapsed  time.Duration
	Input    time.Duration // Schedule parsed packets on their ingress devices.
	Pipeline time.Duration // Run the worker pipeline, including due entries.
	Collect  time.Duration // Gather output, drops and transmit buckets.
	Restore  time.Duration // Reclaim extra packets and restore the originals.
	Modules  map[string]ModuleProfile
}

// ProfileRounds breaks down a replay by stage and module type.
//
// The worker keeps one generation for the entire replay. Configuration
// changes wait until the original handlers have been restored.
//
// The extra clock reads affect the measured work. Use MeasureRounds for
// throughput comparisons without per-burst or per-handler timing.
func (m *Dataplane) ProfileRounds(rounds uint64, frames [][]byte, config BenchConfig) (RoundProfile, error) {
	return m.measureRounds(rounds, frames, config, true)
}

func (m *Dataplane) measureRounds(rounds uint64, frames [][]byte, config BenchConfig, profile bool) (RoundProfile, error) {
	if !m.benchMu.TryLock() {
		return RoundProfile{}, errors.New("a benchmark batch is already prepared")
	}
	defer m.benchMu.Unlock()
	_, err := m.prepareBench(frames, config)
	if err != nil {
		return RoundProfile{}, err
	}
	var result RoundProfile
	if len(frames) != 0 {
		if profile {
			result, err = m.profileBench(rounds)
		} else {
			result.Elapsed, err = m.runBench(rounds)
		}
	}
	return result, errors.Join(err, m.releaseBench())
}

func (m *Dataplane) profileBench(rounds uint64) (RoundProfile, error) {
	modules := m.Instance().DataplaneModules()
	m.mu.Lock()
	defer m.mu.Unlock()

	// Copy the profile before another request can reuse the scratch arena.
	scratch := m.newArena()
	stages := scratchValue[helperproto.DataplaneUtProfile](&scratch)
	entries := scratchArray[helperproto.DataplaneUtModuleProfile](&scratch, len(modules))
	if scratch.Err != nil {
		return RoundProfile{}, scratch.Err
	}
	report, err := m.exchangeLocked("profile benchmark", helperproto.Request{
		Op: uint64(helperproto.OpBenchProfile), Value: rounds, Count: uint64(len(modules)),
	})
	if err != nil {
		return RoundProfile{}, err
	}
	result := RoundProfile{
		Elapsed:  time.Duration(report.Value),
		Input:    time.Duration(stages.InputNs),
		Pipeline: time.Duration(stages.PipelineNs),
		Collect:  time.Duration(stages.CollectNs),
		Restore:  time.Duration(stages.RestoreNs),
		Modules:  map[string]ModuleProfile{},
	}
	for idx, entry := range entries {
		if entry.Calls != 0 {
			result.Modules[modules[idx].Name] = ModuleProfile{
				Elapsed: time.Duration(entry.ElapsedNs), Calls: entry.Calls, Packets: entry.Packets,
			}
		}
	}
	return result, nil
}

// Bench times one complete pass per iteration, excluding request and reply I/O.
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
// Once per iteration, before the first burst, the callback receives the
// zero-based round index and all recycled frames in input order.
// Edit only bytes: lengths, header positions and seed hashes stay fixed.
// A payload reset restores that round's edits; a geometry reset allows
// the worker to move headers. Modules must return every original descriptor
// without freeing or retaining it or changing its segment chain.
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
		if err := m.releaseBench(); err != nil {
			b.Errorf("release benchmark batch: %v", err)
		}
	}()
	frames := slices.Clone(batch)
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
			if len(frame) != len(batch[idx]) || unsafe.SliceData(frame) != unsafe.SliceData(batch[idx]) {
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
