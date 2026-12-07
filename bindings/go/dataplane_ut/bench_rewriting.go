package dataplaneut

/*
#include "common/asan.h"
#include "lib/dataplane_ut/dataplane_ut.h"
#include "lib/utils/packet.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"math"
	"runtime"
	"slices"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/gopacket/gopacket"

	"github.com/yanet-platform/yanet2/common/go/dataplane"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
)

// PreparedBatch owns the recycler and borrows its packets until Free.
// The harness must outlive the runnable batch. The batch must not be copied
// or used concurrently.
type PreparedBatch struct {
	harness *C.struct_dataplane_ut
	batch   *C.struct_dataplane_ut_batch
	devices *C.uint16_t
	pinner  runtime.Pinner
	region  []byte
}

func (m *Harness) newRecycler(devices []uint16, reset C.int) (*PreparedBatch, error) {
	batch := C.dataplane_ut_batch_new(C.size_t(len(devices)), reset)
	if batch == nil {
		return nil, syscall.ENOMEM
	}
	prepared := &PreparedBatch{harness: m.ptr, batch: batch}
	if len(devices) != 0 {
		prepared.pinner.Pin(&devices[0])
		prepared.devices = (*C.uint16_t)(&devices[0])
	}
	return prepared, nil
}

func (m *PreparedBatch) run(rounds uint64) error {
	if m.batch == nil {
		return syscall.EINVAL
	}
	rc := C.dataplane_ut_batch_run(m.harness, m.batch, 0, m.devices, C.uint64_t(rounds))
	if rc != 0 {
		return fmt.Errorf("recycle benchmark packets: %w", syscall.Errno(-rc))
	}
	return nil
}

// Free releases the snapshots and device IDs, leaving the packet slots owned
// by their caller and addressable again. Repeated calls have no effect.
func (m *PreparedBatch) Free() {
	if m.batch == nil {
		return
	}
	C.dataplane_ut_batch_free(m.batch)
	if len(m.region) != 0 {
		C.asan_unpoison_memory_region(unsafe.Pointer(&m.region[0]), C.size_t(len(m.region)))
	}
	m.pinner.Unpin()
	*m = PreparedBatch{}
}

type benchBatch struct {
	*PreparedBatch
	pinner  runtime.Pinner
	packets *dataplane.PacketList
}

func (m *Harness) newBenchBatch(frames [][]byte, options []BenchOption) (*benchBatch, error) {
	opts := newBenchOptions(options...)
	data, err := packetData(frames)
	if err != nil {
		return nil, err
	}
	devices, err := m.packetDevices(opts.DeviceIDs, len(frames))
	if err != nil {
		return nil, err
	}
	prepared, err := m.newRecycler(devices, opts.reset())
	if err != nil {
		return nil, err
	}
	batch := &benchBatch{PreparedBatch: prepared}
	batch.packets, err = dataplane.NewPacketListFromData(&batch.pinner, data...)
	if err != nil {
		batch.Free()
		return nil, err
	}
	list := (*C.struct_packet_list)(unsafe.Pointer(batch.packets))
	if rc := C.dataplane_ut_batch_add_list(batch.batch, list); rc != 0 {
		batch.Free()
		return nil, fmt.Errorf("prepare benchmark packets: %w", syscall.Errno(-rc))
	}
	return batch, nil
}

func (m *benchBatch) frameViews(count int) [][]byte {
	frames := make([][]byte, 0, count)
	for packet := m.packets.First(); packet != nil; packet = packet.Next() {
		frames = append(frames, packet.Data().Payload)
	}
	return frames
}

func (m *benchBatch) Free() {
	m.PreparedBatch.Free()
	if m.packets != nil {
		m.packets.Free()
	}
	m.pinner.Unpin()
}

// BenchSlots describes page-aligned native packet storage in seed order.
type BenchSlots struct {
	harness *Harness
	devices []uint16
	reset   C.int
	lengths []uint16
	offsets []uint64
	size    uint64
}

// NewBenchSlots lays out descriptors and their headroom around each seed.
func (m *Harness) NewBenchSlots(lengths []uint16, options ...BenchOption) (*BenchSlots, error) {
	opts := newBenchOptions(options...)
	devices, err := m.packetDevices(opts.DeviceIDs, len(lengths))
	if err != nil {
		return nil, err
	}
	offsets := make([]uint64, len(lengths))
	var end uint64
	for idx, length := range lengths {
		slot := C.mapped_packet_slot(C.uint16_t(length))
		if slot.size == 0 || uint64(slot.size) > math.MaxInt64-end {
			return nil, fmt.Errorf("invalid benchmark room at packet %d", idx)
		}
		offsets[idx] = end + uint64(slot.frame_offset)
		end += uint64(slot.size)
	}
	return &BenchSlots{
		harness: m, devices: devices, reset: opts.reset(),
		lengths: slices.Clone(lengths), offsets: offsets, size: end,
	}, nil
}

// Locations returns owned offsets and the total size of the slots in bytes.
func (m *BenchSlots) Locations() ([]uint64, uint64) {
	return slices.Clone(m.offsets), m.size
}

// Prepare parses the filled slots in page-aligned non-Go memory.
//
// The caller lends the entire region until the batch is freed.
func (m *BenchSlots) Prepare(region []byte) (*PreparedBatch, error) {
	if uint64(len(region)) != m.size || (m.size != 0 && uintptr(unsafe.Pointer(&region[0]))%uintptr(syscall.Getpagesize()) != 0) {
		return nil, errors.New("invalid native packet storage extent or alignment")
	}
	prepared, err := m.harness.newRecycler(m.devices, m.reset)
	if err != nil {
		return nil, err
	}
	prepared.region = region
	for idx, length := range m.lengths {
		packet := C.init_mapped_packet((*C.uint8_t)(&region[m.offsets[idx]]), C.uint16_t(length))
		if rc := C.dataplane_ut_batch_add(prepared.batch, packet); rc != 0 {
			prepared.Free()
			return nil, fmt.Errorf("prepare benchmark packet %d: %w", idx, syscall.Errno(-rc))
		}
	}
	return prepared, nil
}

// RunRewritten measures the worker and recycler on the prepared descriptors.
func (m *PreparedBatch) RunRewritten() (time.Duration, error) {
	start := time.Now()
	err := m.run(1)
	elapsed := time.Since(start)
	return elapsed, err
}

// BenchRewriting runs b.N pipeline rounds over the packets on worker 0, as
// Bench does, but first lets the callback rewrite the frames of each round.
//
// Bench's rounds repeat the same flows, so the per-flow state a module looks
// up stays in cache; rewriting, say, source addresses and ports cycles the
// rounds through as many flows as a cold benchmark needs. The callback gets
// the round's index, counting from zero, and the frames in packet order:
// the very buffers the pipeline reads, as the previous round left them,
// valid until this call returns. It may change bytes but not move headers,
// as each round restores the metadata parsed from the packets given, the
// address hash among it. Each round is a call into C timed together with the
// callback, a cost equal for every pipeline, which an empty one cancels.
//
// The options mean what they mean to Bench. A reset undoes what the module
// did to the packets after each round, so the callback gets the frames as
// it left them, and with WithPayloadReset and WithGeometryReset together
// that holds for a module that moves headers.
func (m *Harness) BenchRewriting(
	b *testing.B,
	packets []gopacket.Packet,
	rewrite func(round int, frames [][]byte),
	options ...BenchOption,
) {
	b.Helper()

	warnUnoptimized(b)
	batch, err := m.newBenchBatch(xpacket.PacketsGoPayload(packets...), options)
	if err != nil {
		b.Fatal(err)
	}
	defer batch.Free()

	frames := batch.frameViews(len(packets))
	var totalBytes int64
	for _, frame := range frames {
		totalBytes += int64(len(frame))
	}

	b.ResetTimer()
	for round := range b.N {
		rewrite(round, frames)
		if err := batch.run(1); err != nil {
			b.Fatalf("round %d: %v", round, err)
		}
	}
	b.StopTimer()

	reportThroughput(b, totalBytes, len(frames))
}
