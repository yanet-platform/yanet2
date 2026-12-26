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
	registry                 *layout.CounterRegistry
	storages                 []*layout.CounterStorage
	generation               *layout.CpConfigGen
	base                     uintptr
	incarnation, publication []byte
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
			if item == nil {
				return false
			}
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

// The generic counter reader fills missing handles with zeros. Status must preserve absence.
func (m counterSource) Group(semantic string, metrics ...string) *pb.CounterGroup {
	group := missingCounters(semantic, m.publication)
	if len(m.storages) == 0 || len(metrics) == 0 || m.registry.NameChunks.Get() == nil {
		return group
	}
	identity := sha256.New()
	identity.Write(m.incarnation)
	identity.Write(group.SemanticId)
	totals := make([][2]uint64, len(metrics))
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
		if entry.Size != 2 {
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
			pair := (*[2]uint64)(unsafe.Pointer(cell))
			for word := range pair {
				value := atomic.LoadUint64(&pair[word])
				if value > math.MaxUint64-totals[position][word] {
					return group
				}
				totals[position][word] += value
			}
		}
		slices.Sort(offsets)
		writeWord(uint64(len(offsets)))
		for _, offset := range offsets {
			writeWord(uint64(offset))
		}
	}
	if m.generation.CpConfig.Get().CpConfigGen.Load() != m.generation {
		return group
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
	group := m.Group(key, l3bshm.EchoCounter(address))
	if len(group.Values) == 1 {
		group.Values[0].Metric = "replied"
	}
	return group
}
