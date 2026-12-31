//go:build linux && (amd64 || arm64)

package zone

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
)

// CounterTag is a key and a value a counter storage is registered under,
// or, as a predicate, a key and the value it must have: an empty value
// matches a storage without the key, "*" one with the key at any value.
type CounterTag struct {
	Key   string `json:"key"`
	Value string `json:"value"`
}

// CounterGroup is the counters of the storages registered under one tag
// set, across the workers.
type CounterGroup struct {
	Tags     []CounterTag `json:"tags"`
	Counters []Counter    `json:"counters"`
}

// Counter is a counter's values, indexed by worker, then by value; a
// worker without the counter, or with a counter of another size than the
// first worker that has it, reads zeroes.
type Counter struct {
	Name   string     `json:"name"`
	Values [][]uint64 `json:"values"`
}

// CurrentTime returns the latest time, in nanoseconds, a worker of the
// instance published, or false before any did, as
// dataplane_instance_current_time reads it (attach: trust).
func (m *Instance) CurrentTime() (uint64, bool) {
	first := m.Dp.Workers.Get()
	if first == nil {
		return 0, false
	}
	latest := uint64(0)
	pointers := unsafe.Slice(first, m.Dp.WorkerCount)
	for idx := range pointers {
		if worker := pointers[idx].Get(); worker != nil {
			latest = max(latest, atomic.LoadUint64(&worker.CurrentTime))
		}
	}
	return latest, latest != 0
}

// ErrInvalidTag reports predicates that cannot describe a counter tag set.
var ErrInvalidTag = errors.New("invalid counter tag")

// Counters returns every counter whose storage satisfies the tag predicates.
//
// Each worker's independent registries are read under the generation pin.
// Results own their tags, names and values and preserve first-seen order.
// Invalid, duplicate or excessive tags are refused before reading storage.
func (m *Generation) Counters(predicates []CounterTag) ([]CounterGroup, error) {
	return m.counters(predicates, nil, nil)
}

// CountersByTags selects whole names with glob patterns, ORed together.
//
// No patterns select every name. Every pattern is validated before reading
// storage, including patterns following a catch-all. Values are copied only
// for selected names; storages with no selected names produce no group.
func (m *Generation) CountersByTags(predicates []CounterTag, query []string) ([]CounterGroup, error) {
	patterns, err := validateCounterQuery(query)
	if err != nil {
		return nil, err
	}
	if len(patterns) == 0 {
		return m.counters(predicates, nil, nil)
	}
	return m.counters(predicates, patterns.Match, query)
}

func (m *Generation) counters(
	predicates []CounterTag, match func(*layout.Counter) bool, query []string,
) ([]CounterGroup, error) {
	if len(predicates) > len(layout.CpCounterStorage{}.Tags) {
		return nil, fmt.Errorf("%w: %d counter tags, more than %d", ErrInvalidTag, len(predicates), len(layout.CpCounterStorage{}.Tags))
	}
	predicates = slices.Clone(predicates)
	slices.SortFunc(predicates, func(left, right CounterTag) int { return cmp.Compare(left.Key, right.Key) })
	for idx := range predicates {
		tag := predicates[idx]
		switch {
		case strings.IndexByte(tag.Key, 0) >= 0 || strings.IndexByte(tag.Value, 0) >= 0:
			return nil, fmt.Errorf("%w: counter tag %q=%q contains a NUL byte", ErrInvalidTag, tag.Key, tag.Value)
		case len(tag.Key) >= len(layout.CounterTag{}.Key):
			return nil, fmt.Errorf("%w: counter tag key %q exceeds %d bytes", ErrInvalidTag, tag.Key, len(layout.CounterTag{}.Key)-1)
		case len(tag.Value) >= len(layout.CounterTag{}.Value):
			return nil, fmt.Errorf("%w: counter tag value %q exceeds %d bytes", ErrInvalidTag, tag.Value, len(layout.CounterTag{}.Value)-1)
		case idx > 0 && predicates[idx-1].Key == tag.Key:
			return nil, fmt.Errorf("%w: counter tag key %q appears more than once", ErrInvalidTag, tag.Key)
		}
	}

	gen := m.Gen
	if gen == nil {
		return nil, nil
	}
	dp := gen.DpConfig.Get()
	if dp == nil {
		return nil, nil
	}
	var prepared [len(layout.CpCounterStorage{}.Tags)]counterPredicate
	for idx, predicate := range predicates {
		prepared[idx] = counterPredicate{Key: predicate.Key + "\x00", Value: predicate.Value}
		if predicate.Value != "" && predicate.Value != "*" {
			prepared[idx].Value += "\x00"
		}
	}
	workerCount := int(dp.WorkerCount)
	var roots []shm.Ptr[layout.ConfigGenEctx]
	if first := gen.ConfigGenEctxs.Get(); first != nil {
		roots = unsafe.Slice(first, gen.ConfigGenEctxCount)
	}

	var groups []CounterGroup
	groupIndex := map[string]int{}
	var counterIndex []map[string]int
	var selectedByRegistry map[*layout.CounterRegistry][]int
	if match != nil {
		selectedByRegistry = map[*layout.CounterRegistry][]int{}
	}
	var selectionCache *counterSelectionCache
	if len(query) != 0 {
		selectionCache = m.counterSelections
	}
	selectionKey := counterSelectionKey{Generation: gen.Gen, Query: strings.Join(query, "\x00")}
	for worker := range min(workerCount, len(roots)) {
		root := roots[worker].Get()
		if root == nil {
			continue
		}
		registry := root.CounterStorageRegistry.Get()
		if registry == nil || registry.Count == 0 || registry.Items.Get() == nil {
			continue
		}
		items := unsafe.Slice(registry.Items.Get(), registry.Count)
		for itemIdx := range items {
			item := &items[itemIdx]
			storage := item.Storage.Get()
			// A storage that holds no counters makes no group, nor does
			// one claiming more tags than it has room for.
			if item.TagCount > uint64(len(item.Tags)) || storage == nil {
				continue
			}
			counterRegistry := storage.Registry.Get()
			if counterRegistry == nil || counterRegistry.Count == 0 {
				continue
			}
			present := item.Tags[:item.TagCount]
			if len(predicates) != 0 && !tagsMatch(prepared[:len(predicates)], present) {
				continue
			}
			if counterRegistry.NameChunks.Get() == nil {
				continue
			}
			count := int(counterRegistry.Count)
			var selected []int
			if match != nil {
				var found bool
				selected, found = selectedByRegistry[counterRegistry]
				if !found {
					selectionKey.Registry = uintptr(unsafe.Pointer(counterRegistry))
					selected = selectionCache.Select(selectionKey, counterRegistry, match)
					// Each schema is immutable while pinned. Only identical
					// registries share selection within this read; workers'
					// values are always copied from their own storage.
					selectedByRegistry[counterRegistry] = selected
				}
				count = len(selected)
			}
			var handles []shm.Ptr[byte]
			if first := storage.CounterValueHandles.Get(); first != nil {
				handles = unsafe.Slice(first, counterRegistry.Count)
			}
			group := -1
			for ordinal := range count {
				nameIdx := ordinal
				if match != nil {
					nameIdx = selected[ordinal]
				}
				record := counterRegistry.Counter(uint64(nameIdx))
				name := counterName(record)
				if group < 0 {
					key := tagSetKey(present)
					var found bool
					group, found = groupIndex[key]
					if !found {
						group = len(groups)
						groupIndex[key] = group
						groups = append(groups, CounterGroup{Tags: tagsOf(present)})
						counterIndex = append(counterIndex, map[string]int{})
					}
				}
				values := readCounter(
					&groups[group], counterIndex[group], handles, name,
					nameIdx, record.Size, worker, workerCount,
				)
				if len(values) == 2 && item.Descendants <= uint64(len(items)-itemIdx-1) {
					addStageCounters(items[itemIdx:itemIdx+1+int(item.Descendants)], uint64(nameIdx), values)
				}
			}
		}
	}
	if err := m.CheckPublished(); err != nil {
		return nil, err
	}
	for _, group := range groups {
		for _, counter := range group.Counters {
			size := 0
			if first := slices.IndexFunc(counter.Values, func(values []uint64) bool { return values != nil }); first >= 0 {
				size = len(counter.Values[first])
			}
			for worker := range counter.Values {
				if counter.Values[worker] == nil {
					counter.Values[worker] = make([]uint64, size)
				}
			}
		}
	}
	return groups, nil
}

// ModuleCounters returns a module position's counters of the names asked,
// every counter for no names.
//
// The read selects the module's own storage by the position's tags and
// picks the names exactly. Counters keep the storage's order.
func (m *Generation) ModuleCounters(position ModulePosition, names []string) ([]Counter, error) {
	return m.pickCounters([]CounterTag{
		{Key: "device", Value: position.Device},
		{Key: "pipeline", Value: position.Pipeline},
		{Key: "function", Value: position.Function},
		{Key: "chain", Value: position.Chain},
		{Key: "module_type", Value: position.ModuleType},
		{Key: "module_name", Value: position.ModuleName},
		{Key: "kind", Value: "module"},
	}, names)
}

// ModuleObjectLinkCounters returns the counters of the names asked, every
// counter for no names, that a module position's link to an object of a
// type and name counts.
//
// The read selects the storage the link spawned from the object's link
// counter registry by the position's and the object's tags and picks the
// names exactly. Counters keep the storage's order.
func (m *Generation) ModuleObjectLinkCounters(position ModulePosition, objectType, objectName string, names []string) ([]Counter, error) {
	return m.pickCounters([]CounterTag{
		{Key: "device", Value: position.Device},
		{Key: "pipeline", Value: position.Pipeline},
		{Key: "function", Value: position.Function},
		{Key: "chain", Value: position.Chain},
		{Key: "module_type", Value: position.ModuleType},
		{Key: "module_name", Value: position.ModuleName},
		{Key: "object_type", Value: objectType},
		{Key: "object_name", Value: objectName},
		{Key: "kind", Value: "module_object_link"},
	}, names)
}

// pickCounters returns the counters of the names asked, every counter for
// no names, of the storages the tags select, in their order.
func (m *Generation) pickCounters(tags []CounterTag, names []string) ([]Counter, error) {
	var match func(*layout.Counter) bool
	if len(names) != 0 {
		match = func(counter *layout.Counter) bool { return slices.Contains(names, counterName(counter)) }
	}
	groups, err := m.counters(tags, match, nil)
	if err != nil {
		return nil, err
	}

	var counters []Counter
	for _, group := range groups {
		counters = append(counters, group.Counters...)
	}
	return counters, nil
}

// counterName borrows an immutable name only while its generation is pinned.
//
// Matching does not retain its input. A name entering the owned result or
// its index is cloned before insertion.
func counterName(counter *layout.Counter) string {
	name := shm.Bytes(counter.Name[:])
	return unsafe.String(unsafe.SliceData(name), len(name))
}

// readCounter adds a selected name and copies this worker's values.
//
// A missing value block reads as zeroes; a size differing from the first
// occurrence leaves the worker's values absent for the final zero fill.
func readCounter(group *CounterGroup, index map[string]int, handles []shm.Ptr[byte], name string, nameIdx int, size uint64, worker, workerCount int) []uint64 {
	counter, found := index[name]
	if !found {
		name = strings.Clone(name)
		counter = len(group.Counters)
		index[name] = counter
		group.Counters = append(group.Counters, Counter{Name: name, Values: make([][]uint64, workerCount)})
	}
	known := slices.IndexFunc(group.Counters[counter].Values, func(values []uint64) bool { return values != nil })
	if known >= 0 && uint64(len(group.Counters[counter].Values[known])) != size {
		return nil
	}
	values := make([]uint64, size)
	if size != 0 && handles != nil {
		if first := handles[nameIdx].Get(); first != nil {
			// A pin keeps the storage alive, but a new owner can clear a retired slot.
			words := unsafe.Slice((*uint64)(unsafe.Pointer(first)), size)
			for idx := range words {
				values[idx] = atomic.LoadUint64(&words[idx])
			}
		}
	}
	group.Counters[counter].Values[worker] = values
	return values
}

// FreezeStageCounters snapshots changed boundaries under the publication
// lock. Each worker replaces its snapshot after its last old round.
func FreezeStageCounters(gen *layout.CpConfigGen) {
	roots := registry.Slice(gen.ConfigGenEctxs.Get(), gen.ConfigGenEctxCount)
	for root := range registry.Pointees(roots) {
		current := root.CounterStorageRegistry.Get()
		if current == nil || current.FirstChanged == 0 {
			continue
		}
		previous := current.Previous.Get()
		old := registry.Slice(previous.Items.Get(), previous.Count)
		items := registry.Slice(current.Items.Get(), current.Count)
		for at := current.FirstChanged; at != 0; {
			item := &items[at-1]
			parent := &old[item.PreviousStage]
			item.RetiredValues = parent.RetiredValues
			for offset := uint64(1); offset <= parent.Descendants; offset++ {
				child := &old[uint64(item.PreviousStage)+offset]
				for raw, target := range child.StageTargets[parent.StageDepth-1] {
					if target != 0 {
						addStagePair(child, raw, item.RetiredValues[2*(target-1):][:2])
					}
				}
			}
			item.PendingSample = 1
			at = item.NextChanged
		}
	}
}

func addStagePair(child *layout.CpCounterStorage, raw int, values []uint64) {
	position := uint64(child.StageSlots[raw])
	if position == 0 {
		return
	}
	storage := child.Storage.Get()
	if storage == nil || storage.Registry.IsNil() || position > storage.Registry.Get().Count || storage.CounterValueHandles.IsNil() {
		return
	}
	handles := unsafe.Slice(storage.CounterValueHandles.Get(), storage.Registry.Get().Count)
	first := handles[position-1].Get()
	if first == nil {
		return
	}
	pair := unsafe.Slice((*uint64)(unsafe.Pointer(first)), 2)
	for component := range values {
		values[component] += atomic.LoadUint64(&pair[component])
	}
}

// A parent query includes raw descendant values even when its predicates
// exclude those groups. Each parent already owns its full retired history.
func addStageCounters(subtree []layout.CpCounterStorage, index uint64, values []uint64) {
	parent := &subtree[0]
	if parent.StageDepth == 0 || int(parent.StageDepth) > len(parent.StageTargets) {
		return
	}
	for slot, id := range parent.StageSlots {
		// Device rows are drop, reschedule, RX, TX. Entry and RX
		// observe the same traffic through a plain endpoint.
		const rowSize, rx = 4, 2
		alias := slot%rowSize == rx && uint64(parent.EntryAliases[slot/rowSize]) == index+1
		if uint64(id) != index+1 && !alias {
			continue
		}
		// During handoff the old worker can still increment a newly
		// selected source. Use the frozen subtotal until it switches.
		pair := parent.RetiredValues[2*slot:][:2]
		for atomic.LoadUint32(&parent.PendingSample) != 0 {
			packets := atomic.LoadUint64(&pair[0])
			bytes := atomic.LoadUint64(&pair[1])
			if atomic.LoadUint32(&parent.PendingSample) == 1 {
				values[0] += packets
				values[1] += bytes
				return
			}
		}
		values[0] += pair[0]
		values[1] += pair[1]
		for idx := 1; idx < len(subtree); idx++ {
			child := &subtree[idx]
			for raw, target := range child.StageTargets[parent.StageDepth-1] {
				if int(target) != slot+1 {
					continue
				}
				addStagePair(child, raw, values)
			}
		}
		return
	}
}

// counterPredicate includes the terminating NUL in keys and exact values.
//
// Empty and wildcard values retain their absent/present semantics. Prefix
// comparisons through the terminator preserve full-string equality and order.
type counterPredicate struct {
	Key   string
	Value string
}

// tagsMatch reports whether sorted storage tags satisfy sorted predicates.
func tagsMatch(predicates []counterPredicate, present []layout.CounterTag) bool {
	next := 0
	for _, predicate := range predicates {
		for next < len(present) && string(present[next].Key[:len(predicate.Key)]) < predicate.Key {
			next++
		}
		found := next < len(present) && string(present[next].Key[:len(predicate.Key)]) == predicate.Key
		switch predicate.Value {
		case "":
			if found {
				return false
			}
		case "*":
			if !found {
				return false
			}
		default:
			if !found || string(present[next].Value[:len(predicate.Value)]) != predicate.Value {
				return false
			}
		}
	}
	return true
}

func tagsOf(present []layout.CounterTag) []CounterTag {
	tags := make([]CounterTag, len(present))
	for idx := range present {
		tags[idx] = CounterTag{Key: shm.String(present[idx].Key[:]), Value: shm.String(present[idx].Value[:])}
	}
	return tags
}

func tagSetKey(present []layout.CounterTag) string {
	var key strings.Builder
	for idx := range present {
		key.Write(shm.Bytes(present[idx].Key[:]))
		key.WriteByte(0)
		key.Write(shm.Bytes(present[idx].Value[:]))
		key.WriteByte(0)
	}
	return key.String()
}
