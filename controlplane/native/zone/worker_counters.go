//go:build linux && (amd64 || arm64)

package zone

import (
	"fmt"
	"math"
	"slices"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/shm"
)

// WorkerRxMempool is the worker-wide occupancy of RX pools, in objects.
type WorkerRxMempool struct {
	Capacity  uint32
	Available uint32
}

// WorkerAssignment is a polled device queue and its bursts per round.
type WorkerAssignment struct {
	DeviceID uint32
	QueueID  uint32
	Weight   uint32
}

// WorkerStageTicks holds cumulative elapsed TSC ticks for one round stage.
type WorkerStageTicks struct {
	Stage string
	Ticks uint64
}

// WorkerCounter owns one worker's metadata, traffic and pool snapshot.
//
// The worker index is its instance slot. Legacy device and queue fields
// identify the first assignment; the full assignment list keeps its order.
type WorkerCounter struct {
	WorkerIdx       uint32
	CoreID          uint32
	DeviceID        uint32
	QueueID         uint32
	MaxBurstSize    uint32
	RxBursts        []uint64
	Iterations      uint64
	RxPackets       uint64
	RxBytes         uint64
	TxPackets       uint64
	TxBytes         uint64
	RemoteRxPackets uint64
	RemoteTxPackets uint64
	LocalTxDrops    uint64
	RemoteTxDrops   uint64
	RxChainedDrops  uint64
	Disposed        uint64
	RxMempool       *WorkerRxMempool
	Assignments     []WorkerAssignment
	StageTicks      []WorkerStageTicks
}

const (
	workerRxBursts = iota
	workerIterations
	workerRx
	workerTx
	workerRemoteRx
	workerRemoteTx
	workerLocalTxDrops
	workerRemoteTxDrops
	workerRxChainedDrops
	workerDisposed
	workerRxMempoolCapacity
	workerRxMempoolAvailable
	workerStageTicks
)

// WorkerCounters reads the dataplane-owned worker storages without a pin.
//
// Required schema names and sizes are resolved once per call. Missing
// storage or metadata and invalid pool gauges fail the entire snapshot.
func (m *Instance) WorkerCounters() ([]WorkerCounter, error) {
	// Slot order follows the dataplane worker stage enumeration.
	stages := [...]string{"prepare", "ingress", "pipeline", "rx", "tx", "remote", "cleanup", "dispose"}
	schema := [...]struct {
		Name  string
		Size  uint64
		Index int
	}{
		workerStageTicks:         {Name: "stage_ticks", Size: uint64(len(stages))},
		workerRxBursts:           {Name: "rx_bursts"},
		workerIterations:         {Name: "iterations", Size: 1},
		workerRx:                 {Name: "rx", Size: 2},
		workerTx:                 {Name: "tx", Size: 2},
		workerRemoteRx:           {Name: "remote_rx", Size: 2},
		workerRemoteTx:           {Name: "remote_tx", Size: 2},
		workerLocalTxDrops:       {Name: "local_tx_drops", Size: 1},
		workerRemoteTxDrops:      {Name: "remote_tx_drops", Size: 1},
		workerRxChainedDrops:     {Name: "rx_chained_drops", Size: 1},
		workerDisposed:           {Name: "disposed", Size: 1},
		workerRxMempoolCapacity:  {Name: "rx_mempool_capacity", Size: 1},
		workerRxMempoolAvailable: {Name: "rx_mempool_available", Size: 1},
	}
	registry := &m.Dp.WorkerCounters
	if m.Dp.WorkerCount == 0 || registry.NameChunks.Get() == nil {
		return nil, fmt.Errorf("failed to resolve worker counters: empty schema")
	}
	for idx := range schema {
		field := &schema[idx]
		field.Index = -1
		for counterIdx := range registry.Count {
			if shm.Equal(registry.Counter(counterIdx).Name[:], field.Name) {
				field.Index = int(counterIdx)
				break
			}
		}
		if field.Index < 0 && idx == workerStageTicks {
			// Older dataplanes publish traffic counters without timing.
			field.Size = 0
			continue
		}
		if field.Index < 0 {
			return nil, fmt.Errorf("worker counter %q not found", field.Name)
		}
		size := registry.Counter(uint64(field.Index)).Size
		if field.Size != 0 && size != field.Size {
			return nil, fmt.Errorf("worker counter %q has size %d, expected %d", field.Name, size, field.Size)
		}
		field.Size = size
	}
	if m.Dp.WorkerCounterStorageCount < m.Dp.WorkerCount ||
		m.Dp.WorkerCounterStorages.Get() == nil || m.Dp.Workers.Get() == nil {
		return nil, fmt.Errorf("failed to get worker counters or metadata")
	}
	storages := unsafe.Slice(m.Dp.WorkerCounterStorages.Get(), m.Dp.WorkerCount)
	workers := unsafe.Slice(m.Dp.Workers.Get(), m.Dp.WorkerCount)
	result := make([]WorkerCounter, len(workers))
	for idx := range workers {
		worker := workers[idx].Get()
		storage := storages[idx].Get()
		if worker == nil || storage == nil || storage.CounterValueHandles.Get() == nil {
			return nil, fmt.Errorf("failed to get counters or metadata for worker %d", idx)
		}
		handles := unsafe.Slice(storage.CounterValueHandles.Get(), registry.Count)
		var values [len(schema)][]uint64
		for fieldIdx, field := range schema {
			if field.Size == 0 {
				continue
			}
			first := handles[field.Index].Get()
			if first == nil {
				return nil, fmt.Errorf("worker %d: missing values for %q", idx, field.Name)
			}
			values[fieldIdx] = unsafe.Slice((*uint64)(unsafe.Pointer(first)), field.Size)
		}
		capacity := values[workerRxMempoolCapacity][0]
		available := values[workerRxMempoolAvailable][0]
		if capacity == 0 || capacity > math.MaxUint32 {
			return nil, fmt.Errorf("worker %d: invalid rx mempool capacity %d", idx, capacity)
		}
		if available > capacity {
			return nil, fmt.Errorf("worker %d: rx mempool availability %d exceeds capacity %d", idx, available, capacity)
		}
		assignmentCount := worker.AssignmentCount
		if assignmentCount == 0 {
			return nil, fmt.Errorf("worker %d: no device assignments reported", idx)
		}
		first := worker.Assignments.Get()
		if first == nil {
			return nil, fmt.Errorf("worker %d: device assignments not published", idx)
		}
		raw := unsafe.Slice(first, assignmentCount)
		assignments := make([]WorkerAssignment, len(raw))
		for assignmentIdx := range raw {
			assignments[assignmentIdx] = WorkerAssignment{
				DeviceID: raw[assignmentIdx].DeviceId,
				QueueID:  raw[assignmentIdx].QueueId,
				Weight:   raw[assignmentIdx].Weight,
			}
		}
		var stageTicks []WorkerStageTicks
		if ticks := values[workerStageTicks]; ticks != nil {
			stageTicks = make([]WorkerStageTicks, len(ticks))
			for stageIdx, value := range ticks {
				stageTicks[stageIdx] = WorkerStageTicks{Stage: stages[stageIdx], Ticks: value}
			}
		}
		result[idx] = WorkerCounter{
			StageTicks:      stageTicks,
			WorkerIdx:       uint32(idx),
			CoreID:          worker.CoreId,
			DeviceID:        assignments[0].DeviceID,
			QueueID:         assignments[0].QueueID,
			MaxBurstSize:    worker.RxBurstSize,
			RxBursts:        slices.Clone(values[workerRxBursts]),
			Iterations:      values[workerIterations][0],
			RxPackets:       values[workerRx][0],
			RxBytes:         values[workerRx][1],
			TxPackets:       values[workerTx][0],
			TxBytes:         values[workerTx][1],
			RemoteRxPackets: values[workerRemoteRx][0],
			RemoteTxPackets: values[workerRemoteTx][0],
			LocalTxDrops:    values[workerLocalTxDrops][0],
			RemoteTxDrops:   values[workerRemoteTxDrops][0],
			RxChainedDrops:  values[workerRxChainedDrops][0],
			Disposed:        values[workerDisposed][0],
			RxMempool:       &WorkerRxMempool{Capacity: uint32(capacity), Available: uint32(available)},
			Assignments:     assignments,
		}
	}
	return result, nil
}
