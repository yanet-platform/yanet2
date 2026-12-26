//go:build linux && (amd64 || arm64)

package zone_test

import (
	"fmt"
	"net"
	"runtime"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xerror"
	"github.com/yanet-platform/yanet2/common/go/xpacket"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// validateCounterRequest applies the public request rules to a local message.
func validateCounterRequest(request *ynfb.CountersByTagsRequestT) error {
	builder := flatbuffers.NewBuilder(128)
	builder.Finish(request.Pack(builder))
	return ynfb.GetRootAsCountersByTagsRequest(builder.FinishedBytes(), 0).Validate()
}

// Test_Generation_CountersRefusesPredicates verifies that predicates the
// fixed-size C tags cannot carry, or that name a key twice, are refused
// before anything is read.
func Test_Generation_CountersRefusesPredicates(t *testing.T) {
	tooMany := make([]zone.CounterTag, len(layout.CpCounterStorage{}.Tags)+1)
	for idx := range tooMany {
		tooMany[idx] = zone.CounterTag{Key: fmt.Sprintf("key%d", idx), Value: "*"}
	}
	keyLen := len(layout.CounterTag{}.Key)
	valueLen := len(layout.CounterTag{}.Value)
	cases := []struct {
		name       string
		predicates []zone.CounterTag
		message    string
	}{
		{"one key twice", []zone.CounterTag{{Key: "kind", Value: "module"}, {Key: "kind", Value: "device"}}, "more than once"},
		{"more predicates than a storage has tags", tooMany, "more than"},
		{"NUL byte in the key", []zone.CounterTag{{Key: "ki\x00nd", Value: "module"}}, "NUL byte"},
		{"NUL byte in the value", []zone.CounterTag{{Key: "kind", Value: "mod\x00ule"}}, "NUL byte"},
		{"key one byte too long", []zone.CounterTag{{Key: strings.Repeat("k", keyLen), Value: "*"}}, "key"},
		{"value one byte too long", []zone.CounterTag{{Key: "kind", Value: strings.Repeat("v", valueLen)}}, "value"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var generation zone.Generation
			_, err := generation.Counters(tc.predicates)
			require.ErrorContains(t, err, tc.message)
			request := &ynfb.CountersByTagsRequestT{}
			for _, tag := range tc.predicates {
				request.Tags = append(request.Tags, &ynfb.CounterTagT{Key: tag.Key, Value: tag.Value})
			}
			require.Error(t, validateCounterRequest(request))
		})
	}
}

// Test_Generation_CountersAcceptsLongestTags verifies that a key and a
// value one byte shorter than their C fields are accepted.
func Test_Generation_CountersAcceptsLongestTags(t *testing.T) {
	var generation zone.Generation
	_, err := generation.Counters([]zone.CounterTag{{
		Key:   strings.Repeat("k", len(layout.CounterTag{}.Key)-1),
		Value: strings.Repeat("v", len(layout.CounterTag{}.Value)-1),
	}})
	require.NoError(t, err)
}

// Test_Generation_CounterTagLimitsMatchRequest verifies that the RPC accepts
// every tag slot and the usable bytes in each native tag field.
func Test_Generation_CounterTagLimitsMatchRequest(t *testing.T) {
	request := &ynfb.CountersByTagsRequestT{}
	for idx := range len(layout.CpCounterStorage{}.Tags) {
		request.Tags = append(request.Tags, &ynfb.CounterTagT{
			Key:   strings.Repeat(string(rune('a'+idx)), len(layout.CounterTag{}.Key)-1),
			Value: strings.Repeat("v", len(layout.CounterTag{}.Value)-1),
		})
	}
	require.NoError(t, validateCounterRequest(request))
}

// arena is Go memory laid out as a crafted shared-memory image: relative
// pointers between its blocks stay valid as long as it lives.
type arena struct {
	memory []uint64
	used   int
}

// alloc returns a zeroed, 8-byte aligned block for count values of T.
func alloc[T any](memory *arena, count int) []T {
	var zero T
	words := (int(unsafe.Sizeof(zero))*count + 7) / 8
	block := unsafe.Pointer(&memory.memory[memory.used])
	memory.used += words
	return unsafe.Slice((*T)(block), count)
}

// craftedCounterStorage returns a storage of one counter of one value,
// registered under the tags in the item.
func craftedCounterStorage(memory *arena, item *layout.CpCounterStorage, name string, value uint64) {
	storage := &alloc[layout.CounterStorage](memory, 1)[0]
	registry := &alloc[layout.CounterRegistry](memory, 1)[0]
	names := alloc[layout.Counter](memory, 1)
	handles := alloc[shm.Ptr[byte]](memory, 1)
	values := alloc[uint64](memory, 1)
	copy(names[0].Name[:], name)
	names[0].Size = 1
	values[0] = value
	handles[0].Set((*byte)(unsafe.Pointer(&values[0])))
	registry.Count = 1
	chunks := alloc[shm.Ptr[layout.Counter]](memory, 1)
	chunks[0].Set(&names[0])
	registry.NameChunkCount = 1
	registry.NameChunkCapacity = 1
	registry.NameChunks.Set(&chunks[0])
	storage.Registry.Set(registry)
	storage.CounterValueHandles.Set(&handles[0])
	item.Storage.Set(storage)
}

// craftedGeneration returns a generation of one worker whose counter
// storage registry holds the items, each tagged module_name=first.
func craftedGeneration(memory *arena, itemCount int) (*layout.CpConfigGen, []layout.CpCounterStorage) {
	gen := &alloc[layout.CpConfigGen](memory, 1)[0]
	dp := &alloc[layout.DpConfig](memory, 1)[0]
	roots := alloc[shm.Ptr[layout.ConfigGenEctx]](memory, 1)
	root := &alloc[layout.ConfigGenEctx](memory, 1)[0]
	registry := &alloc[layout.CpConfigCounterStorageRegistry](memory, 1)[0]
	items := alloc[layout.CpCounterStorage](memory, itemCount)
	for idx := range items {
		copy(items[idx].Tags[0].Key[:], "module_name")
		copy(items[idx].Tags[0].Value[:], "first")
		items[idx].TagCount = 1
	}
	dp.WorkerCount = 1
	gen.DpConfig.Set(dp)
	gen.ConfigGenEctxCount = 1
	gen.ConfigGenEctxs.Set(&roots[0])
	roots[0].Set(root)
	root.CounterStorageRegistry.Set(registry)
	registry.Count = uint64(itemCount)
	registry.Items.Set(&items[0])
	return gen, items
}

// Test_Generation_CountersDuringSlotClear verifies that a pinned reader can
// sample a retired counter while its next owner clears the slot.
func Test_Generation_CountersDuringSlotClear(t *testing.T) {
	memory := &arena{memory: make([]uint64, 1<<16)}
	generation, items := craftedGeneration(memory, 1)
	craftedCounterStorage(memory, &items[0], "rx", 0)
	storage := items[0].Storage.Get()
	words := alloc[uint64](memory, 2)
	words[0], words[1] = 1, 60
	storage.Registry.Get().Counter(0).Size = 2
	storage.CounterValueHandles.Get().Set((*byte)(unsafe.Pointer(&words[0])))
	pinned := zone.Generation{Gen: generation}
	read := func() []uint64 {
		t.Helper()
		groups, err := pinned.CountersByTags(nil, []string{"rx"})
		require.NoError(t, err)
		require.Len(t, groups, 1)
		return groups[0].Counters[0].Values[0]
	}
	require.Equal(t, []uint64{1, 60}, read())
	done := make(chan struct{})
	go func() {
		defer close(done)
		for idx := range words {
			atomic.StoreUint64(&words[idx], 0)
		}
	}()
	values := read()
	<-done
	require.Contains(t, []uint64{0, 1}, values[0])
	require.Contains(t, []uint64{0, 60}, values[1])
	require.Equal(t, []uint64{0, 0}, read())
	runtime.KeepAlive(memory)
}

// Test_Generation_CountersOfCraftedGeneration verifies how storages of
// one worker are read: two of one tag set give one group whose values
// are the later storage's, and storages or values that cannot be reached
// are skipped or read as zero.
func Test_Generation_CountersOfCraftedGeneration(t *testing.T) {
	tags := []zone.CounterTag{{Key: "module_name", Value: "first"}}
	cases := []struct {
		name  string
		build func(memory *arena) *layout.CpConfigGen
		want  []zone.CounterGroup
	}{
		{
			"two storages of one tag set",
			func(memory *arena) *layout.CpConfigGen {
				gen, items := craftedGeneration(memory, 2)
				craftedCounterStorage(memory, &items[0], "packets", 1)
				craftedCounterStorage(memory, &items[1], "packets", 2)
				return gen
			},
			[]zone.CounterGroup{{Tags: tags, Counters: []zone.Counter{{Name: "packets", Values: [][]uint64{{2}}}}}},
		},
		{
			"storage missing",
			func(memory *arena) *layout.CpConfigGen {
				gen, _ := craftedGeneration(memory, 1)
				return gen
			},
			nil,
		},
		{
			"value handles missing",
			func(memory *arena) *layout.CpConfigGen {
				gen, items := craftedGeneration(memory, 1)
				craftedCounterStorage(memory, &items[0], "packets", 1)
				items[0].Storage.Get().CounterValueHandles.Set(nil)
				return gen
			},
			[]zone.CounterGroup{{Tags: tags, Counters: []zone.Counter{{Name: "packets", Values: [][]uint64{{0}}}}}},
		},
		{
			"tag count beyond the tag array",
			func(memory *arena) *layout.CpConfigGen {
				gen, items := craftedGeneration(memory, 1)
				craftedCounterStorage(memory, &items[0], "packets", 1)
				items[0].TagCount = 1 << 40
				return gen
			},
			nil,
		},
		{
			"registry items missing",
			func(memory *arena) *layout.CpConfigGen {
				gen, _ := craftedGeneration(memory, 1)
				gen.ConfigGenEctxs.Get().Get().CounterStorageRegistry.Get().Items.Set(nil)
				return gen
			},
			nil,
		},
		{
			"dataplane zone missing",
			func(memory *arena) *layout.CpConfigGen {
				gen, items := craftedGeneration(memory, 1)
				craftedCounterStorage(memory, &items[0], "packets", 1)
				gen.DpConfig.Set(nil)
				return gen
			},
			nil,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := &arena{memory: make([]uint64, 1<<16)}
			generation := zone.Generation{Gen: tc.build(memory)}
			got, err := generation.Counters(tags)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
			runtime.KeepAlive(memory)
		})
	}
}

// counterGroup returns a group of two-worker counters under the tags,
// given as key and value pairs, whose counters named as hit count one
// frame of the size given on the second worker.
//
// Histograms hold eight values, every other counter two: packets and
// bytes.
func counterGroup(tags []string, hit []string, frameSize uint64, counters ...string) zone.CounterGroup {
	group := zone.CounterGroup{}
	for pair := range slices.Chunk(tags, 2) {
		group.Tags = append(group.Tags, zone.CounterTag{Key: pair[0], Value: pair[1]})
	}
	for _, name := range counters {
		size := 2
		if strings.HasSuffix(name, "histogram") {
			size = 8
		}
		values := [][]uint64{make([]uint64, size), make([]uint64, size)}
		if slices.Contains(hit, name) {
			values[1] = []uint64{1, frameSize}
		}
		group.Counters = append(group.Counters, zone.Counter{Name: name, Values: values})
	}
	return group
}

// publishedCounters returns, by a name of each, the counter groups of the
// published topology after one frame of the size given ran on the second
// worker and the first module dropped it.
func publishedCounters(frameSize uint64) map[string]zone.CounterGroup {
	var device []string
	for _, direction := range []string{"input", "output"} {
		for _, name := range []string{"rx", "entry", "tx", "drop", "recirc_drop", "reschedule"} {
			device = append(device, direction+"_"+name)
		}
	}
	flow := []string{"input", "output", "drop", "input histogram", "reschedule"}
	return map[string]zone.CounterGroup{
		"device": counterGroup(
			[]string{"device", "port0", "kind", "device"},
			[]string{"input_rx", "input_entry", "input_drop"}, frameSize, device...,
		),
		"input pipeline": counterGroup(
			[]string{"device", "port0", "kind", "pipeline", "pipeline", "drop"},
			[]string{"input", "drop"}, frameSize, flow...,
		),
		"output pipeline": counterGroup(
			[]string{"device", "port0", "kind", "pipeline", "pipeline", "dummy"},
			nil, frameSize, flow...,
		),
		"function": counterGroup(
			[]string{"device", "port0", "function", "drop", "kind", "function", "pipeline", "drop"},
			[]string{"input", "drop"}, frameSize, flow...,
		),
		"chain": counterGroup(
			[]string{"chain", "drop_chain", "device", "port0", "function", "drop", "kind", "chain", "pipeline", "drop"},
			nil, frameSize, "reschedule",
		),
		"module": counterGroup(
			[]string{
				"chain", "drop_chain", "device", "port0", "function", "drop", "kind", "module",
				"module_name", "first", "module_type", "blackhole", "pipeline", "drop",
			},
			[]string{"rx", "drop"}, frameSize, "rx", "tx", "drop", "reschedule",
		),
	}
}

// Test_Generation_CountersSelectsByTags verifies that the counter reader
// reports, for every tag predicate shape, the groups, counters and
// per-worker values of the published topology, after one frame ran on
// one worker only, with an object without counters, which registers no
// counter storage.
func Test_Generation_CountersSelectsByTags(t *testing.T) {
	memory := newPublished(t)
	object := (*layout.CpObject)(shmalloc.ContextAlloc(&memory.Owner.Agent.MemoryContext, unsafe.Sizeof(layout.CpObject{})))
	require.NotNil(t, object)
	require.NoError(t, cpconfig.InitObject(object, memory.Owner, "ring", "state"))
	require.NoError(t, cpconfig.UpdateObjects(memory.Instance, []*layout.CpObject{object}, memory.Deliver()))
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip := layers.IPv4{
		Version: 4, TTL: 64, Protocol: layers.IPProtocolICMPv4,
		SrcIP: net.IPv4(10, 0, 0, 1), DstIP: net.IPv4(192, 168, 1, 1),
	}
	icmp := layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0)}
	frame := xpacket.LayersToPacket(t, &eth, &ip, &icmp).Data()
	result, err := memory.Dataplane.Round(1, 0, frame)
	require.NoError(t, err)
	require.Len(t, result.Drop, 1)
	pinned, err := memory.Instance.Pin()
	require.NoError(t, err)
	t.Cleanup(pinned.Release)
	groups := publishedCounters(uint64(len(frame)))
	every := []string{"device", "input pipeline", "output pipeline", "function", "chain", "module"}

	cases := []struct {
		name       string
		predicates []zone.CounterTag
		// groups names the groups the predicates select.
		groups []string
	}{
		{"every storage", nil, every},
		{
			"module storages of a type",
			[]zone.CounterTag{{Key: "kind", Value: "module"}, {Key: "module_type", Value: "blackhole"}},
			[]string{"module"},
		},
		{
			"one module by its position",
			[]zone.CounterTag{
				{Key: "module_name", Value: "first"}, {Key: "chain", Value: "drop_chain"}, {Key: "kind", Value: "module"},
			},
			[]string{"module"},
		},
		{"storages with a key at any value", []zone.CounterTag{{Key: "chain", Value: "*"}}, []string{"chain", "module"}},
		{"storages without a key", []zone.CounterTag{{Key: "pipeline", Value: ""}}, []string{"device"}},
		{"a value no storage has", []zone.CounterTag{{Key: "module_name", Value: "missing"}}, nil},
		{"key prefix is not an exact key", []zone.CounterTag{{Key: "module", Value: "*"}}, nil},
		{"longer key is not an exact key", []zone.CounterTag{{Key: "module_name_more", Value: "*"}}, nil},
		{"value prefix is not exact", []zone.CounterTag{{Key: "module_name", Value: "fir"}}, nil},
		{"longer value is not exact", []zone.CounterTag{{Key: "module_name", Value: "first_more"}}, nil},
		{"an empty key absent", []zone.CounterTag{{Key: "", Value: ""}}, every},
		{"an empty key with a value", []zone.CounterTag{{Key: "", Value: "module"}}, nil},
		{"an object without counters", []zone.CounterTag{{Key: "kind", Value: "object"}}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var want []zone.CounterGroup
			for _, name := range tc.groups {
				want = append(want, groups[name])
			}
			got, err := pinned.Counters(tc.predicates)
			require.NoError(t, err)
			require.ElementsMatch(t, want, got)
		})
	}
}

// Test_Generation_CountersSkipsStoragesWithoutCounters verifies that a
// registered counter storage whose registry holds no counters makes no
// group, as a module's empty runtime registry registers one.
func Test_Generation_CountersSkipsStoragesWithoutCounters(t *testing.T) {
	memory := newPublished(t)
	module, err := cpconfig.NewBlackhole(memory.Owner, "first")
	require.NoError(t, err)
	_, _, err = cpconfig.ModuleCounterRegistry(module, "rules")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(memory.Instance, []*layout.CpModule{module}, memory.Deliver()))
	gen := memory.Instance.Cp.CpConfigGen.Get()
	registered := 0
	roots := unsafe.Slice(gen.ConfigGenEctxs.Get(), gen.ConfigGenEctxCount)
	for worker := range roots {
		storages := roots[worker].Get().CounterStorageRegistry.Get()
		items := unsafe.Slice(storages.Items.Get(), storages.Count)
		for idx := range items {
			for _, tag := range items[idx].Tags[:items[idx].TagCount] {
				if shm.String(tag.Key[:]) == "config" && shm.String(tag.Value[:]) == "rules" {
					registered++
				}
			}
		}
	}
	require.NotZero(t, registered, "the empty runtime registry's storages are registered")
	pinned, err := memory.Instance.Pin()
	require.NoError(t, err)
	defer pinned.Release()

	groups, err := pinned.Counters([]zone.CounterTag{{Key: "kind", Value: "runtime"}, {Key: "config", Value: "rules"}})

	require.NoError(t, err)
	require.Empty(t, groups)
}

// Test_Instance_CurrentTimeReadsWorkersTime verifies that the reader
// reports the time the dataplane's workers published.
func Test_Instance_CurrentTimeReadsWorkersTime(t *testing.T) {
	memory := newPublished(t)
	now := time.Unix(1_700_000_000, 5)
	require.NoError(t, memory.Dataplane.SetTime(now))

	got, ok := memory.Instance.CurrentTime()

	require.True(t, ok)
	require.Equal(t, uint64(now.UnixNano()), got)
}

// Test_Generation_ModuleCountersReadsPositionByName verifies that the
// module counter reader returns a position's counters of the names asked.
//
// The counters keep the storage's order. No names read every counter of
// the position, and a position no module runs at reads nothing.
func Test_Generation_ModuleCountersReadsPositionByName(t *testing.T) {
	memory := newPublished(t)
	pinned, err := memory.Instance.Pin()
	require.NoError(t, err)
	t.Cleanup(pinned.Release)
	position := zone.ModulePosition{
		Device:     "port0",
		Pipeline:   "drop",
		Function:   "drop",
		Chain:      "drop_chain",
		ModuleType: "blackhole",
		ModuleName: "first",
	}
	every := counterGroup(nil, nil, 0, "rx", "tx", "drop", "reschedule").Counters
	unplaced := position
	unplaced.ModuleName = "second"

	cases := []struct {
		name     string
		position zone.ModulePosition
		names    []string
		want     []zone.Counter
	}{
		{"every counter for no names", position, nil, every},
		{
			"named counters in storage order",
			position,
			[]string{"drop", "missing", "rx"},
			[]zone.Counter{every[0], every[2]},
		},
		{"a module the position does not run", unplaced, nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pinned.ModuleCounters(tc.position, tc.names)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// publishLinkCounting publishes ring objects of the names, each counting
// its counters in the registry module links spawn theirs from, and the
// module "first" linking every one of them in that order.
func publishLinkCounting(t *testing.T, memory *published, objects map[string][]string, order ...string) {
	t.Helper()
	var published []*layout.CpObject
	for _, name := range order {
		object := (*layout.CpObject)(shmalloc.ContextAlloc(&memory.Owner.Agent.MemoryContext, unsafe.Sizeof(layout.CpObject{})))
		require.NotNil(t, object)
		require.NoError(t, cpconfig.InitObject(object, memory.Owner, "ring", name))
		for _, counter := range objects[name] {
			_, err := cpconfig.RegisterCounter(&object.LinkCounterRegistry, counter, 2)
			require.NoError(t, err)
		}
		published = append(published, object)
	}
	require.NoError(t, cpconfig.UpdateObjects(memory.Instance, published, memory.Deliver()))
	module, err := cpconfig.NewBlackhole(memory.Owner, "first")
	require.NoError(t, err)
	for _, name := range order {
		_, err := cpconfig.LinkObject(module, "ring", name)
		require.NoError(t, err)
	}
	require.NoError(t, cpconfig.UpdateModules(memory.Instance, []*layout.CpModule{module}, memory.Deliver()))
}

// Test_Generation_ModuleObjectLinkCountersReadsLinkByObject verifies that
// the object link counter reader returns the counters of the names asked
// that a position's link to the named object counts.
//
// The counters keep the storage's order. No names read every counter of
// the link; an object the module does not link, or a position no module
// runs at, reads nothing.
func Test_Generation_ModuleObjectLinkCountersReadsLinkByObject(t *testing.T) {
	memory := newPublished(t)
	publishLinkCounting(t, memory, map[string][]string{
		"events": {"hits", "misses"},
		"audit":  {"seen"},
	}, "events", "audit")
	pinned, err := memory.Instance.Pin()
	require.NoError(t, err)
	t.Cleanup(pinned.Release)
	position := zone.ModulePosition{
		Device:     "port0",
		Pipeline:   "drop",
		Function:   "drop",
		Chain:      "drop_chain",
		ModuleType: "blackhole",
		ModuleName: "first",
	}
	unplaced := position
	unplaced.ModuleName = "second"
	zero := [][]uint64{{0, 0}, {0, 0}}
	hits := zone.Counter{Name: "hits", Values: zero}
	misses := zone.Counter{Name: "misses", Values: zero}

	cases := []struct {
		name     string
		position zone.ModulePosition
		object   string
		names    []string
		want     []zone.Counter
	}{
		{"every counter for no names", position, "events", nil, []zone.Counter{hits, misses}},
		{"named counters in storage order", position, "events", []string{"misses", "missing", "hits"}, []zone.Counter{hits, misses}},
		{"the counters of another linked object", position, "audit", nil, []zone.Counter{{Name: "seen", Values: zero}}},
		{"an object the module does not link", position, "missing", nil, nil},
		{"a module the position does not run", unplaced, "events", nil, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := pinned.ModuleObjectLinkCounters(tc.position, "ring", tc.object, tc.names)
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// echoFrame returns the frame of an echo request blackhole first drops.
func echoFrame(t *testing.T) []byte {
	t.Helper()
	eth := layers.Ethernet{
		SrcMAC:       xerror.Unwrap(net.ParseMAC("aa:bb:cc:dd:ee:ff")),
		DstMAC:       xerror.Unwrap(net.ParseMAC("11:22:33:44:55:66")),
		EthernetType: layers.EthernetTypeIPv4,
	}
	ip := layers.IPv4{
		Version: 4, TTL: 64, Protocol: layers.IPProtocolICMPv4,
		SrcIP: net.IPv4(10, 0, 0, 1), DstIP: net.IPv4(192, 168, 1, 1),
	}
	icmp := layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0)}
	return xpacket.LayersToPacket(t, &eth, &ip, &icmp).Data()
}

// pinnedCounters returns the counter groups of the tags the published
// generation holds, read under a pin released before it returns.
func pinnedCounters(t *testing.T, instance *zone.Instance, tags ...zone.CounterTag) []zone.CounterGroup {
	t.Helper()
	pinned, err := instance.Pin()
	require.NoError(t, err)
	defer pinned.Release()
	groups, err := pinned.Counters(tags)
	require.NoError(t, err)
	return groups
}

// inputPipelineTags select the storage of port0's input pipeline drop.
var inputPipelineTags = []zone.CounterTag{
	{Key: "device", Value: "port0"},
	{Key: "pipeline", Value: "drop"},
	{Key: "kind", Value: "pipeline"},
}

// Test_Generation_Counters_ReadSurvivesRemovedStorage verifies that the
// values a read returned stay as read after a publication removes the
// storage they were read from (GH#885).
//
// The read counted frames on both workers; the device is published again
// without its input pipeline, which frees that pipeline's storage, and a
// later read finds none.
func Test_Generation_Counters_ReadSurvivesRemovedStorage(t *testing.T) {
	memory := newPublished(t)
	frame := echoFrame(t)
	for worker := range 2 {
		_, err := memory.Dataplane.Round(worker, 0, frame)
		require.NoError(t, err)
	}
	groups := pinnedCounters(t, memory.Instance, inputPipelineTags...)
	require.Len(t, groups, 1)
	read := groups[0].Counters[0].Name
	before := slices.Clone(groups[0].Counters[0].Values[1])
	require.NotZero(t, before[0], "worker 1 counted the frame")

	device, err := cpconfig.NewPlainDevice(memory.Owner, cpconfig.DeviceConfig{
		Name:   "port0",
		Output: []cpconfig.DevicePipelineConfig{{Name: "dummy", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(memory.Instance, []*layout.CpDevice{device}, memory.Deliver()))

	require.Empty(t, pinnedCounters(t, memory.Instance, inputPipelineTags...), "the pipeline's storage is gone")
	require.Equal(t, read, groups[0].Counters[0].Name)
	require.Equal(t, before, groups[0].Counters[0].Values[1], "the read keeps its values")
}

// Test_Generation_Counters_ReadSurvivesGenerationSwap verifies that the
// tags a read returned stay as read after a publication frees the
// generation they were read from (GH#885).
func Test_Generation_Counters_ReadSurvivesGenerationSwap(t *testing.T) {
	memory := newPublished(t)
	groups := pinnedCounters(t, memory.Instance, zone.CounterTag{Key: "device", Value: "port0"}, zone.CounterTag{Key: "kind", Value: "device"})
	require.Len(t, groups, 1)
	require.NotEmpty(t, groups[0].Counters)
	retired := memory.Instance.Cp.CpConfigGen.Get()

	require.NoError(t, cpconfig.UpdateModules(memory.Instance, nil, memory.Deliver()))

	require.NotSame(t, retired, memory.Instance.Cp.CpConfigGen.Get(), "the update published a generation")
	require.Equal(t, []zone.CounterTag{{Key: "device", Value: "port0"}, {Key: "kind", Value: "device"}}, groups[0].Tags)
}

// Test_Generation_Counters_KeepsEachWorkersValues verifies that a counter
// every worker's storage holds reports each worker's own values, with the
// storage's other counters in the same group.
func Test_Generation_Counters_KeepsEachWorkersValues(t *testing.T) {
	memory := newPublished(t)
	frame := echoFrame(t)
	for worker, frames := range [][][]byte{{frame}, {frame, frame}} {
		_, err := memory.Dataplane.Round(worker, 0, frames...)
		require.NoError(t, err)
	}

	groups := pinnedCounters(t, memory.Instance, inputPipelineTags...)

	require.Len(t, groups, 1, "the pipeline's storage makes one group")
	require.Greater(t, len(groups[0].Counters), 1, "the group holds the storage's counters")
	input := groups[0].Counters[slices.IndexFunc(groups[0].Counters, func(counter zone.Counter) bool {
		return counter.Name == "input"
	})]
	require.Equal(t, uint64(1), input.Values[0][0], "worker 0's input")
	require.Equal(t, uint64(2), input.Values[1][0], "worker 1's input")
}

// Test_Generation_Counters_StorageOfOneWorker verifies that a storage only
// the second worker's contexts register is reported with that worker's
// values, the first worker's read as zeroes, under every tag the storage
// registered.
func Test_Generation_Counters_StorageOfOneWorker(t *testing.T) {
	memory := &arena{memory: make([]uint64, 1<<16)}
	gen := &alloc[layout.CpConfigGen](memory, 1)[0]
	dp := &alloc[layout.DpConfig](memory, 1)[0]
	dp.WorkerCount = 2
	gen.DpConfig.Set(dp)
	roots := alloc[shm.Ptr[layout.ConfigGenEctx]](memory, 2)
	gen.ConfigGenEctxs.Set(&roots[0])
	gen.ConfigGenEctxCount = 2
	for worker := range roots {
		root := &alloc[layout.ConfigGenEctx](memory, 1)[0]
		roots[worker].Set(root)
		registry := &alloc[layout.CpConfigCounterStorageRegistry](memory, 1)[0]
		root.CounterStorageRegistry.Set(registry)
		if worker == 0 {
			continue
		}
		items := alloc[layout.CpCounterStorage](memory, 1)
		registry.Items.Set(&items[0])
		registry.Count = 1
		tags := []zone.CounterTag{{Key: "kind", Value: "object"}, {Key: "object_name", Value: "w1"}, {Key: "object_type", Value: "extra"}}
		for idx, tag := range tags {
			copy(items[0].Tags[idx].Key[:], tag.Key)
			copy(items[0].Tags[idx].Value[:], tag.Value)
		}
		items[0].TagCount = uint64(len(tags))
		storage := &alloc[layout.CounterStorage](memory, 1)[0]
		counters := &alloc[layout.CounterRegistry](memory, 1)[0]
		names := alloc[layout.Counter](memory, 1)
		handles := alloc[shm.Ptr[byte]](memory, 1)
		values := alloc[uint64](memory, 2)
		copy(names[0].Name[:], "w1_only")
		names[0].Size = 2
		values[0], values[1] = 0xaa, 0xbb
		handles[0].Set((*byte)(unsafe.Pointer(&values[0])))
		counters.Count = 1
		chunks := alloc[shm.Ptr[layout.Counter]](memory, 1)
		chunks[0].Set(&names[0])
		counters.NameChunkCount = 1
		counters.NameChunkCapacity = 1
		counters.NameChunks.Set(&chunks[0])
		storage.Registry.Set(counters)
		storage.CounterValueHandles.Set(&handles[0])
		items[0].Storage.Set(storage)
	}
	generation := zone.Generation{Gen: gen}

	groups, err := generation.Counters([]zone.CounterTag{{Key: "object_name", Value: "w1"}, {Key: "kind", Value: "object"}})

	require.NoError(t, err)
	require.Equal(t, []zone.CounterGroup{{
		Tags:     []zone.CounterTag{{Key: "kind", Value: "object"}, {Key: "object_name", Value: "w1"}, {Key: "object_type", Value: "extra"}},
		Counters: []zone.Counter{{Name: "w1_only", Values: [][]uint64{{0, 0}, {0xaa, 0xbb}}}},
	}}, groups)
	runtime.KeepAlive(memory)
}

// craftedNames gives the registry name chunks enough for the count, as the
// control plane lays them out, and returns the records in index order.
func craftedNames(memory *arena, registry *layout.CounterRegistry, count int) []*layout.Counter {
	chunkLen := int(layout.CounterNameChunkLen)
	chunkCount := (count + chunkLen - 1) / chunkLen
	chunks := alloc[shm.Ptr[layout.Counter]](memory, max(chunkCount, 1))
	records := make([]*layout.Counter, 0, count)
	for idx := range chunkCount {
		chunk := alloc[layout.Counter](memory, chunkLen)
		chunks[idx].Set(&chunk[0])
		for slot := range min(chunkLen, count-len(records)) {
			records = append(records, &chunk[slot])
		}
	}
	registry.NameChunkCount = uint64(chunkCount)
	registry.NameChunkCapacity = uint64(len(chunks))
	registry.NameChunks.Set(&chunks[0])
	return records
}

// craftedCounterValues lays out an independently ordered schema and its values.
func craftedCounterValues(memory *arena, registry *layout.CounterRegistry, storage *layout.CounterStorage, counters []zone.Counter) {
	names := craftedNames(memory, registry, len(counters))
	handles := alloc[shm.Ptr[byte]](memory, len(counters))
	for idx, counter := range counters {
		copy(names[idx].Name[:], counter.Name)
		values := counter.Values[0]
		names[idx].Size = uint64(len(values))
		if len(values) > 0 {
			block := alloc[uint64](memory, len(values))
			copy(block, values)
			handles[idx].Set((*byte)(unsafe.Pointer(&block[0])))
		}
	}
	registry.Count = uint64(len(counters))
	if len(counters) > 0 {
		storage.CounterValueHandles.Set(&handles[0])
	}
	storage.Registry.Set(registry)
}

// Test_Generation_FilteredCountersPreserveIndependentWorkers verifies that
// filtered snapshots own current values, preserve first-seen ordering and sizes,
// and fill missing workers with zeroes.
func Test_Generation_FilteredCountersPreserveIndependentWorkers(t *testing.T) {
	memory := &arena{memory: make([]uint64, 1<<16)}
	generation, items := craftedGeneration(memory, 1)
	generation.DpConfig.Get().WorkerCount = 3
	roots := alloc[shm.Ptr[layout.ConfigGenEctx]](memory, 3)
	roots[0].Set(generation.ConfigGenEctxs.Get().Get())
	generation.ConfigGenEctxs.Set(&roots[0])
	generation.ConfigGenEctxCount = 3
	storage := &alloc[layout.CounterStorage](memory, 1)[0]
	registry := &alloc[layout.CounterRegistry](memory, 1)[0]
	craftedCounterValues(memory, registry, storage, []zone.Counter{
		{Name: "keep_first", Values: [][]uint64{{11, 12}}},
		{Name: "skip", Values: [][]uint64{{99}}},
		{Name: "keep_last", Values: [][]uint64{{13}}},
	})
	items[0].Storage.Set(storage)
	root := &alloc[layout.ConfigGenEctx](memory, 1)[0]
	roots[2].Set(root)
	storages := &alloc[layout.CpConfigCounterStorageRegistry](memory, 1)[0]
	root.CounterStorageRegistry.Set(storages)
	otherItems := alloc[layout.CpCounterStorage](memory, 2)
	storages.Count = 2
	storages.Items.Set(&otherItems[0])
	otherItems[0].TagCount = 1
	copy(otherItems[0].Tags[0].Key[:], "module_name")
	copy(otherItems[0].Tags[0].Value[:], "first")
	otherStorage := &alloc[layout.CounterStorage](memory, 1)[0]
	otherRegistry := &alloc[layout.CounterRegistry](memory, 1)[0]
	craftedCounterValues(memory, otherRegistry, otherStorage, []zone.Counter{
		{Name: "keep_last", Values: [][]uint64{{23}}},
		{Name: "keep_first", Values: [][]uint64{{21}}},
		{Name: "keep_added", Values: [][]uint64{{24, 25}}},
	})
	otherItems[0].Storage.Set(otherStorage)
	otherItems[1].TagCount = 1
	copy(otherItems[1].Tags[0].Key[:], "module_name")
	copy(otherItems[1].Tags[0].Value[:], "second")
	craftedCounterStorage(memory, &otherItems[1], "keep_second", 31)
	pinned := zone.Generation{Gen: generation}
	tags := []zone.CounterTag{{Key: "module_name", Value: "*"}, {Key: "absent", Value: ""}}
	beforeTags := slices.Clone(tags)
	groups, err := pinned.CountersByTags(tags, []string{"keep_*"})
	require.NoError(t, err)
	require.Equal(t, beforeTags, tags)
	require.Equal(t, []zone.CounterGroup{
		{
			Tags: []zone.CounterTag{{Key: "module_name", Value: "first"}},
			Counters: []zone.Counter{
				{Name: "keep_first", Values: [][]uint64{{11, 12}, {0, 0}, {0, 0}}},
				{Name: "keep_last", Values: [][]uint64{{13}, {0}, {23}}},
				{Name: "keep_added", Values: [][]uint64{{0, 0}, {0, 0}, {24, 25}}},
			},
		},
		{
			Tags:     []zone.CounterTag{{Key: "module_name", Value: "second"}},
			Counters: []zone.Counter{{Name: "keep_second", Values: [][]uint64{{0}, {0}, {31}}}},
		},
	}, groups)
	*(*uint64)(unsafe.Pointer(storage.CounterValueHandles.Get().Get())) = 101
	fresh, err := pinned.CountersByTags(tags, []string{"keep_first"})
	require.NoError(t, err)
	require.Equal(t, uint64(101), fresh[0].Counters[0].Values[0][0])
	require.Equal(t, uint64(11), groups[0].Counters[0].Values[0][0])
	clear(memory.memory)
	require.Equal(t, "keep_first", groups[0].Counters[0].Name)
	require.Equal(t, "first", groups[0].Tags[0].Value)
	require.Equal(t, []uint64{11, 12}, groups[0].Counters[0].Values[0])
	runtime.KeepAlive(memory)
}

// Test_Generation_FilteredCountersSkipUnselectedValues verifies that rejected
// names cannot trigger a value allocation or read with an invalid value extent.
func Test_Generation_FilteredCountersSkipUnselectedValues(t *testing.T) {
	memory := &arena{memory: make([]uint64, 1<<16)}
	generation, items := craftedGeneration(memory, 1)
	craftedCounterStorage(memory, &items[0], "unselected", 17)
	items[0].Storage.Get().Registry.Get().Counter(0).Size = ^uint64(0)
	pinned := zone.Generation{Gen: generation}
	groups, err := pinned.CountersByTags(nil, []string{"selected"})
	require.NoError(t, err)
	require.Empty(t, groups)
	runtime.KeepAlive(memory)
}
