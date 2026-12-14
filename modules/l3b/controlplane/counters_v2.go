package l3b

import (
	"crypto/sha256"
	"encoding/binary"
	"fmt"
	"math"
	"slices"
	"sync/atomic"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Keep native addresses inside the generation pin. A missing worker is not a zero sample.
type counterSource struct {
	registry                    *layout.CounterRegistry
	storages                    []*layout.CounterStorage
	workers                     []*layout.DpWorker
	generation                  *layout.CpConfigGen
	base                        uintptr
	positionEpoch, bindingEpoch uint64
	incarnation, publication    []byte
}

func nativeCounters(generation *zone.Generation, registry *layout.CounterRegistry, incarnation, publication []byte, object string, positions []zone.ModulePosition) counterSource {
	root := generation.Gen
	config := root.DpConfig.Get()
	missing := counterSource{publication: publication}
	if (object == "" && len(positions) == 0) || config == nil || root.ConfigGenEctxCount == 0 || root.ConfigGenEctxCount != config.WorkerCount || root.ConfigGenEctxs.Get() == nil {
		return missing
	}
	if config.Workers.IsNil() {
		return missing
	}
	source := counterSource{registry: registry, incarnation: incarnation, publication: publication, base: uintptr(unsafe.Pointer(config)), generation: root}
	if !source.LoadWorkers(object, positions) {
		return missing
	}
	return source
}

func (m *counterSource) LoadWorkers(object string, positions []zone.ModulePosition) bool {
	root, registry := m.generation, m.registry
	config := root.DpConfig.Get()
	workers := unsafe.Slice(config.Workers.Get(), config.WorkerCount)
	roots := unsafe.Slice(root.ConfigGenEctxs.Get(), root.ConfigGenEctxCount)
	seen := map[*layout.CounterStorage]bool{}
	for idx := range roots {
		worker := roots[idx].Get()
		writer := workers[idx].Get()
		if worker == nil || worker.CpConfigGen.Get() != root || writer == nil || atomic.LoadUint64(&writer.Idx) != uint64(idx) {
			return false
		}
		m.workers = append(m.workers, writer)
		if object != "" {
			storage := cpconfig.LookupObjectStorage(worker, acceptedType, object)
			if storage == nil || storage.Registry.Get() != registry || seen[storage] {
				return false
			}
			seen[storage] = true
			m.storages = append(m.storages, storage)
		}
		for _, position := range positions {
			item := cpconfig.LookupModuleStorage(worker, position)
			if item == nil || !validCounterEpoch(root, item.PositionEpoch) || item.PositionCount != uint64(len(positions)) ||
				(m.positionEpoch != 0 && m.positionEpoch != item.PositionEpoch) {
				return false
			}
			m.positionEpoch = item.PositionEpoch
			storage := item.Storage.Get()
			if storage == nil || storage.Registry.Get() != registry || seen[storage] {
				return false
			}
			seen[storage] = true
			m.storages = append(m.storages, storage)
		}
	}
	return true
}

func missingCounters(semantic string, publication []byte) *pb.CounterGroup {
	return &pb.CounterGroup{SemanticId: []byte(semantic), Availability: pb.Availability_AVAILABILITY_UNAVAILABLE, Provenance: publication}
}

func validCounterEpoch(generation *layout.CpConfigGen, epoch uint64) bool {
	return epoch != 0 && generation != nil && (generation.CounterEpochsExhausted != 0 || epoch <= generation.Gen)
}

type counterCell struct {
	Pair   *[layout.CounterManagedWords]uint64
	Metric int
}

// Every reset advances all contributing heads. A zero pair can be skipped
// only if it stays zero and no reset spans the entire read.
func (m counterSource) sample(cells []counterCell, totals [][2]uint64) ([]uint64, bool) {
	for _, worker := range m.workers {
		if atomic.LoadUint64(&worker.CounterSequence)&1 != 0 {
			return nil, false
		}
	}
	heads := slices.Clone(cells[:len(m.storages)])
	sequences := make([]uint64, len(heads))
	periods := make([]uint64, len(heads))
	for idx, head := range heads {
		periods[idx] = atomic.LoadUint64(&head.Pair[3])
	}
	active := 0
	for idx, cell := range cells {
		if atomic.LoadUint64(&cell.Pair[0]) != 0 || atomic.LoadUint64(&cell.Pair[1]) != 0 {
			cells[active], cells[idx] = cell, cells[active]
			active++
		}
	}
	values := make([][2]uint64, active)
retry:
	for range 64 {
		for idx, head := range heads {
			sequences[idx] = atomic.LoadUint64(&head.Pair[2])
			if sequences[idx]&1 != 0 {
				continue retry
			}
		}
		for idx, cell := range cells[:active] {
			values[idx][0] = atomic.LoadUint64(&cell.Pair[0])
			values[idx][1] = atomic.LoadUint64(&cell.Pair[1])
		}
		for idx, head := range heads {
			period := periods[idx]
			inverse := ^period
			if sequences[idx] == 0 {
				if period != 0 {
					return nil, false
				}
				inverse = 0
			}
			if atomic.LoadUint64(&head.Pair[4]) != inverse || atomic.LoadUint64(&head.Pair[5]) != period || atomic.LoadUint64(&head.Pair[3]) != period {
				return nil, false
			}
			if sequences[idx] != atomic.LoadUint64(&head.Pair[2]) {
				continue retry
			}
		}
		for _, cell := range cells[active:] {
			if atomic.LoadUint64(&cell.Pair[0]) != 0 || atomic.LoadUint64(&cell.Pair[1]) != 0 {
				return nil, false
			}
		}
		for idx, cell := range cells[:active] {
			total := &totals[cell.Metric]
			for word, value := range values[idx] {
				if value > math.MaxUint64-total[word] {
					return nil, false
				}
				total[word] += value
			}
		}
		return periods, true
	}
	return nil, false
}

// The generic counter reader fills missing handles with zeros. Status must preserve absence.
func (m counterSource) Group(semantic string, metrics ...string) *pb.CounterGroup {
	group := missingCounters(semantic, m.publication)
	if len(m.storages) == 0 || len(metrics) == 0 || m.registry.NameChunks.Get() == nil {
		return group
	}
	identity := sha256.New()
	identity.Write(m.incarnation)
	identity.Write(binary.BigEndian.AppendUint64(nil, m.positionEpoch))
	identity.Write(binary.BigEndian.AppendUint64(nil, m.bindingEpoch))
	identity.Write(group.SemanticId)
	cells := make([]counterCell, 0, len(metrics)*len(m.storages))
	var headOffsets []uintptr
	seen := make(map[uintptr]bool, len(m.storages))
	offsets := make([]uintptr, 0, len(m.storages))
	var encoded [8]byte
	writeWord := func(word uint64) {
		binary.BigEndian.PutUint64(encoded[:], word)
		identity.Write(encoded[:])
	}
	for position, metric := range metrics {
		index := cpconfig.LookupCounter(m.registry, metric)
		if index >= m.registry.Count {
			return group
		}
		entry := m.registry.Counter(index)
		if entry.Size != 2 || entry.Flags&uint32(layout.CounterManagedPair) == 0 {
			return group
		}
		clear(seen)
		offsets = offsets[:0]
		for _, storage := range m.storages {
			cell := cpconfig.CounterValue(storage, index)
			if cell == nil {
				return group
			}
			offset := uintptr(unsafe.Pointer(cell)) - m.base
			if seen[offset] {
				continue
			}
			seen[offset] = true
			offsets = append(offsets, offset)
			cells = append(cells, counterCell{Pair: (*[layout.CounterManagedWords]uint64)(unsafe.Pointer(cell)), Metric: position})
		}
		if position == 0 {
			headOffsets = slices.Clone(offsets)
		}
		// The position and binding epochs distinguish reuse of the same offsets.
		slices.Sort(offsets)
		writeWord(uint64(len(offsets)))
		for _, offset := range offsets {
			writeWord(uint64(offset))
		}
	}
	totals := make([][2]uint64, len(metrics))
	m.storages = m.storages[:len(headOffsets)]
	periods, ok := m.sample(cells, totals)
	if !ok || m.generation.CpConfig.Get().CpConfigGen.Load() != m.generation {
		return group
	}
	// Pair the period with its physical offset before sorting. A topology
	// reorder alone must preserve the identity.
	byOffset := make(map[uintptr]uint64, len(periods))
	for idx, period := range periods {
		byOffset[headOffsets[idx]] = period
	}
	slices.Sort(headOffsets)
	for _, offset := range headOffsets {
		writeWord(byOffset[offset])
	}
	for idx, metric := range metrics {
		group.Values = append(group.Values, &pb.CounterValue{Metric: metric, Packets: &totals[idx][0], Bytes: &totals[idx][1]})
	}
	group.AccumulationId = identity.Sum(nil)
	group.Availability = pb.Availability_AVAILABILITY_AVAILABLE
	return group
}

var realMetrics = objectshm.RealMetrics()

func (m counterSource) Real(real *pb.RealRef) *pb.CounterGroup {
	name := fmt.Sprintf("real/%x", real.Incarnation)
	names := make([]string, len(realMetrics))
	names[0] = name
	for idx, metric := range realMetrics[1:] {
		names[idx+1] = name + "/" + metric
	}
	group := m.Group("real:"+selectorIdentity(real), names...)
	for idx, value := range group.Values {
		value.Metric = realMetrics[idx]
	}
	return group
}

// Echo belongs to a distinct family/VIP within the module, not to an arbitrary matching VS.
func (m counterSource) Echo(echo *layout.L3bEchoGroup) *pb.CounterGroup {
	address := echo.Address[:]
	if echo.Family == 4 {
		address = address[:4]
	}
	key := "echo:" + string([]byte{echo.Family}) + string(address)
	if !validCounterEpoch(m.generation, echo.BindingEpoch) {
		return missingCounters(key, m.publication)
	}
	m.bindingEpoch = echo.BindingEpoch
	group := m.Group(key, l3bshm.EchoCounter(address))
	if len(group.Values) == 1 {
		group.Values[0].Metric = "replied"
	}
	return group
}
