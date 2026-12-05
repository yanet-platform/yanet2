//go:build linux && (amd64 || arm64)

package zone_test

import (
	"math"
	"runtime"
	"slices"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// craftedWorkers returns two independently valued workers with a reordered schema.
func craftedWorkers(memory *arena) *zone.Instance {
	dataplane := &alloc[layout.DpConfig](memory, 1)[0]
	dataplane.WorkerCount = 2
	dataplane.WorkerCounterStorageCount = 2
	workers := alloc[shm.Ptr[layout.DpWorker]](memory, 2)
	storages := alloc[shm.Ptr[layout.CounterStorage]](memory, 2)
	dataplane.Workers.Set(&workers[0])
	dataplane.WorkerCounterStorages.Set(&storages[0])
	for idx := range workers {
		worker := &alloc[layout.DpWorker](memory, 1)[0]
		workers[idx].Set(worker)
		worker.Idx = uint64(90 + idx)
		worker.CoreId = uint32(10 + idx)
		worker.RxBurstSize = 2
		assignments := alloc[layout.DpWorkerAssignment](memory, 2-idx)
		worker.AssignmentCount = uint32(len(assignments))
		worker.Assignments.Set(&assignments[0])
		for assignmentIdx := range assignments {
			assignments[assignmentIdx].DeviceId = uint32(idx + assignmentIdx + 3)
			assignments[assignmentIdx].QueueId = uint32(idx + assignmentIdx + 5)
			assignments[assignmentIdx].Weight = uint32(assignmentIdx + 2)
		}
		storage := &alloc[layout.CounterStorage](memory, 1)[0]
		storages[idx].Set(storage)
		seed := uint64(idx * 100)
		craftedCounterValues(memory, &dataplane.WorkerCounters, storage, []zone.Counter{
			{Name: "tx", Values: [][]uint64{{seed + 6, seed + 7}}},
			{Name: "rx_bursts", Values: [][]uint64{{seed + 1, seed + 2, seed + 3}}},
			{Name: "remote_tx", Values: [][]uint64{{seed + 9, 999}}},
			{Name: "iterations", Values: [][]uint64{{seed + 4}}},
			{Name: "rx", Values: [][]uint64{{seed + 5, seed + 50}}},
			{Name: "remote_rx", Values: [][]uint64{{seed + 8, 999}}},
			{Name: "local_tx_drops", Values: [][]uint64{{seed + 10}}},
			{Name: "remote_tx_drops", Values: [][]uint64{{seed + 11}}},
			{Name: "rx_chained_drops", Values: [][]uint64{{seed + 12}}},
			{Name: "disposed", Values: [][]uint64{{seed + 13}}},
			{Name: "rx_mempool_capacity", Values: [][]uint64{{math.MaxUint32}}},
			{Name: "rx_mempool_available", Values: [][]uint64{{seed + 14}}},
		})
	}
	return &zone.Instance{Dp: dataplane}
}

// Test_Instance_WorkerCountersOwnAllFields verifies that owned snapshots retain
// every field, assignment and slot identity while later reads see fresh values.
func Test_Instance_WorkerCountersOwnAllFields(t *testing.T) {
	memory := &arena{memory: make([]uint64, 1<<16)}
	instance := craftedWorkers(memory)
	workers, err := instance.WorkerCounters()
	require.NoError(t, err)
	require.Len(t, workers, 2)
	for idx := range workers {
		seed := uint64(idx * 100)
		assignments := []zone.WorkerAssignment{{DeviceID: uint32(idx + 3), QueueID: uint32(idx + 5), Weight: 2}}
		if idx == 0 {
			assignments = append(assignments, zone.WorkerAssignment{DeviceID: 4, QueueID: 6, Weight: 3})
		}
		require.Equal(t, zone.WorkerCounter{
			WorkerIdx: uint32(idx), CoreID: uint32(10 + idx), DeviceID: uint32(idx + 3), QueueID: uint32(idx + 5),
			MaxBurstSize: 2, RxBursts: []uint64{seed + 1, seed + 2, seed + 3},
			Iterations: seed + 4, RxPackets: seed + 5, RxBytes: seed + 50,
			TxPackets: seed + 6, TxBytes: seed + 7, RemoteRxPackets: seed + 8, RemoteTxPackets: seed + 9,
			LocalTxDrops: seed + 10, RemoteTxDrops: seed + 11, RxChainedDrops: seed + 12, Disposed: seed + 13,
			RxMempool:   &zone.WorkerRxMempool{Capacity: math.MaxUint32, Available: uint32(seed + 14)},
			Assignments: assignments,
		}, workers[idx])
	}
	storage := instance.Dp.WorkerCounterStorages.Get().Get()
	handles := unsafe.Slice(storage.CounterValueHandles.Get(), instance.Dp.WorkerCounters.Count)
	*(*uint64)(unsafe.Pointer(handles[1].Get())) = 777
	fresh, err := instance.WorkerCounters()
	require.NoError(t, err)
	require.Equal(t, uint64(777), fresh[0].RxBursts[0])
	require.Equal(t, uint64(1), workers[0].RxBursts[0])
	clear(memory.memory)
	require.Equal(t, []uint64{1, 2, 3}, workers[0].RxBursts)
	require.Equal(t, uint32(3), workers[0].Assignments[0].DeviceID)
	runtime.KeepAlive(memory)
}

// Test_Instance_WorkerCountersRejectInvalidSnapshots verifies that missing
// metadata, schema mismatches and invalid gauges fail the entire worker family.
func Test_Instance_WorkerCountersRejectInvalidSnapshots(t *testing.T) {
	cases := []struct {
		name   string
		change func(*zone.Instance)
	}{
		{"missing worker array", func(instance *zone.Instance) { instance.Dp.Workers.Set(nil) }},
		{"missing worker", func(instance *zone.Instance) { instance.Dp.Workers.Get().Set(nil) }},
		{"missing storage array", func(instance *zone.Instance) { instance.Dp.WorkerCounterStorages.Set(nil) }},
		{"missing storage", func(instance *zone.Instance) { instance.Dp.WorkerCounterStorages.Get().Set(nil) }},
		{"short storage array", func(instance *zone.Instance) { instance.Dp.WorkerCounterStorageCount = 1 }},
		{"no assignments", func(instance *zone.Instance) { instance.Dp.Workers.Get().Get().AssignmentCount = 0 }},
		{"missing required name", func(instance *zone.Instance) { instance.Dp.WorkerCounters.Count-- }},
		{"wrong required size", func(instance *zone.Instance) { instance.Dp.WorkerCounters.Names.Get().Size = 1 }},
		{"missing schema", func(instance *zone.Instance) { instance.Dp.WorkerCounters.Names.Set(nil) }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := &arena{memory: make([]uint64, 1<<16)}
			instance := craftedWorkers(memory)
			tc.change(instance)
			workers, err := instance.WorkerCounters()
			require.Error(t, err)
			require.Nil(t, workers)
			runtime.KeepAlive(memory)
		})
	}
	for _, tc := range []struct {
		name      string
		capacity  uint64
		available uint64
	}{
		{"zero capacity", 0, 0},
		{"capacity overflow", math.MaxUint32 + 1, 0},
		{"availability exceeds capacity", 17, 18},
	} {
		t.Run(tc.name, func(t *testing.T) {
			memory := &arena{memory: make([]uint64, 1<<16)}
			instance := craftedWorkers(memory)
			handles := unsafe.Slice(instance.Dp.WorkerCounterStorages.Get().Get().CounterValueHandles.Get(), instance.Dp.WorkerCounters.Count)
			*(*uint64)(unsafe.Pointer(handles[10].Get())) = tc.capacity
			*(*uint64)(unsafe.Pointer(handles[11].Get())) = tc.available
			_, err := instance.WorkerCounters()
			require.ErrorContains(t, err, "worker 0")
			runtime.KeepAlive(memory)
		})
	}
}

// Test_Instance_WorkerCountersRejectNullAssignments verifies that a positive
// count without an array discards the entire snapshot, including earlier workers.
func Test_Instance_WorkerCountersRejectNullAssignments(t *testing.T) {
	memory := &arena{memory: make([]uint64, 1<<16)}
	instance := craftedWorkers(memory)
	pointers := unsafe.Slice(instance.Dp.Workers.Get(), instance.Dp.WorkerCount)
	pointers[1].Get().Assignments.Set(nil)
	workers, err := instance.WorkerCounters()
	require.ErrorContains(t, err, "worker 1: device assignments not published")
	require.Nil(t, workers)
	runtime.KeepAlive(memory)
}

// Test_Instance_WorkerCountersEmptyHistogram verifies that a present zero-sized
// histogram remains valid while scalar required counters keep their sizes.
func Test_Instance_WorkerCountersEmptyHistogram(t *testing.T) {
	memory := &arena{memory: make([]uint64, 1<<16)}
	instance := craftedWorkers(memory)
	names := unsafe.Slice(instance.Dp.WorkerCounters.Names.Get(), instance.Dp.WorkerCounters.Count)
	idx := slices.IndexFunc(names, func(counter layout.Counter) bool { return shm.Equal(counter.Name[:], "rx_bursts") })
	names[idx].Size = 0
	workers, err := instance.WorkerCounters()
	require.NoError(t, err)
	require.Empty(t, workers[0].RxBursts)
	runtime.KeepAlive(memory)
}
