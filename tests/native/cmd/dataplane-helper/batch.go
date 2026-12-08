//go:build cgo && linux && (amd64 || arm64)

package main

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
	"time"
	"unsafe"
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
	packets *PacketList
}

func (m *Harness) newBenchBatch(frames [][]byte, options benchConfig) (*benchBatch, error) {
	devices, err := m.packetDevices(options.DeviceIDs, len(frames))
	if err != nil {
		return nil, err
	}
	prepared, err := m.newRecycler(devices, options.reset())
	if err != nil {
		return nil, err
	}
	batch := &benchBatch{PreparedBatch: prepared}
	batch.packets, err = newFrameList(&batch.pinner, frames)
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
func (m *Harness) NewBenchSlots(lengths []uint16, options benchConfig) (*BenchSlots, error) {
	devices, err := m.packetDevices(options.DeviceIDs, len(lengths))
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
		harness: m, devices: devices, reset: options.reset(),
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
