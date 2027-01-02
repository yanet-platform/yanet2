//go:build linux && (amd64 || arm64)

package cpconfig_test

import (
	"fmt"
	"math"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// Test_RegisterCounter_RefusesNameItsFieldCannotHold verifies that a
// counter name C would cut short is refused before the registry is
// touched.
//
// The registry has no memory context, so any allocation from it would
// fault.
func Test_RegisterCounter_RefusesNameItsFieldCannotHold(t *testing.T) {
	for _, tc := range invalidNames(len(layout.Counter{}.Name)) {
		t.Run(tc.name, func(t *testing.T) {
			_, err := cpconfig.RegisterCounter(&layout.CounterRegistry{}, tc.value, 1)
			require.ErrorIs(t, err, cpconfig.ErrInvalidName)
			_, err = cpconfig.RegisterCounterRange(&layout.CounterRegistry{}, tc.value, 1, 1)
			require.ErrorIs(t, err, cpconfig.ErrInvalidName)
		})
	}
}

// Test_RegisterCounter_GrowsWithinOneBlock verifies that a counter
// added within the last name chunk grows the index from one free block.
func Test_RegisterCounter_GrowsWithinOneBlock(t *testing.T) {
	cases := []struct {
		name  string
		count int
		bulk  bool
		block uintptr
	}{
		{"ninth scalar counter with only one 4 KiB block", 8, false, 4 * kilobyte},
		{"second counter after a range of one", 1, true, kilobyte / 2},
		{"fourth counter after a range of three", 3, true, kilobyte},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newModuleMemory()
			counters, _, err := cpconfig.ModuleCounterRegistry(&memory.Module, "rules")
			require.NoError(t, err)
			if tc.bulk {
				_, err = cpconfig.RegisterCounterRange(counters, "real/", tc.count, 2)
				require.NoError(t, err)
			} else {
				for idx := range tc.count {
					_, err := cpconfig.RegisterCounter(counters, "real/"+strconv.Itoa(idx), 2)
					require.NoError(t, err)
				}
			}
			nativetest.LeaveOnly(t, &memory.Allocator, tc.block)

			id, err := cpconfig.RegisterCounter(counters, "next", 2)

			require.NoError(t, err)
			require.Equal(t, uint64(tc.count), id)
			requireIndexed(t, counters)
		})
	}
}

// Test_RegisterCounter_LongNamesSurviveGrowth verifies that a resize
// retains the last byte distinguishing two maximum-length names.
func Test_RegisterCounter_LongNamesSurviveGrowth(t *testing.T) {
	memory := newModuleMemory()
	counters, _, err := cpconfig.ModuleCounterRegistry(&memory.Module, "rules")
	require.NoError(t, err)
	prefix := strings.Repeat("x", len(layout.Counter{}.Name)-2)
	for range 2 {
		for idx := range 10 {
			id, err := cpconfig.RegisterCounter(counters, prefix+strconv.Itoa(idx), 1)
			require.NoError(t, err)
			require.Equal(t, uint64(idx), id)
		}
	}
}

// Test_RegisterCounterRange_ContiguousIDs verifies that scalar growth
// preserves the IDs on both sides of a decimal digit boundary.
func Test_RegisterCounterRange_ContiguousIDs(t *testing.T) {
	cases := []struct {
		name     string
		prefix   string
		existing []string
	}{
		{name: "bare numbers in an empty registry"},
		{
			name:     "similar names outside the range",
			prefix:   "real/",
			existing: []string{"real/", "real/01", "real/+1", "real/-0", "real/11", "real/1a", "real/12345678901234567890"},
		},
		{name: "last name fills its field", prefix: strings.Repeat("x", len(layout.Counter{}.Name)-3)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newModuleMemory()
			counters, _, err := cpconfig.ModuleCounterRegistry(&memory.Module, "rules")
			require.NoError(t, err)
			for _, name := range tc.existing {
				_, err := cpconfig.RegisterCounter(counters, name, 1)
				require.NoError(t, err)
			}

			base, err := cpconfig.RegisterCounterRange(counters, tc.prefix, 11, 2)
			require.NoError(t, err)
			require.Equal(t, uint64(len(tc.existing)), base)
			next, err := cpconfig.RegisterCounterRange(counters, "other/", 0, 1)
			require.NoError(t, err)
			require.Equal(t, base+11, next)
			second, err := cpconfig.RegisterCounterRange(counters, "other/", 2, 1)
			require.NoError(t, err)
			require.Equal(t, next, second)
			for idx := range 2 {
				id := next + uint64(idx)
				require.Equal(t, id, cpconfig.LookupCounter(counters, "other/"+strconv.Itoa(idx)))
				require.Equal(t, uint64(1), counters.Counter(id).Size)
			}
			for idx := range 12 {
				id, err := cpconfig.RegisterCounter(counters, "extra/"+strconv.Itoa(idx), 1)
				require.NoError(t, err)
				require.Equal(t, next+2+uint64(idx), id)
			}
			for idx, name := range tc.existing {
				require.Equal(t, uint64(idx), cpconfig.LookupCounter(counters, name))
			}
			for idx := range 11 {
				name := tc.prefix + strconv.Itoa(idx)
				require.Equal(t, base+uint64(idx), cpconfig.LookupCounter(counters, name))
				id, err := cpconfig.RegisterCounter(counters, name, 2)
				require.NoError(t, err)
				require.Equal(t, base+uint64(idx), id)
			}
			requireIndexed(t, counters)
		})
	}
}

// Test_RegisterCounterRange_Empty verifies that an empty range consumes
// neither an ID nor shared memory.
func Test_RegisterCounterRange_Empty(t *testing.T) {
	memory := newModuleMemory()
	counters, _, err := cpconfig.ModuleCounterRegistry(&memory.Module, "rules")
	require.NoError(t, err)
	before := counters.MemoryContext.Get().BallocCount
	_, err = cpconfig.RegisterCounterRange(counters, "real/", 0, 2)
	require.NoError(t, err)
	require.Equal(t, before, counters.MemoryContext.Get().BallocCount)
	require.Zero(t, counters.Count)
	requireIndexed(t, counters)
}

// Test_RegisterCounterRange_Refused verifies that validation and late
// name conflicts leave prior registrations intact and no partial range.
func Test_RegisterCounterRange_Refused(t *testing.T) {
	cases := []struct {
		name   string
		prefix string
		count  int
		size   uint64
	}{
		{"negative count", "", -1, 1},
		{"index would narrow", "", 1 << 32, 1},
		{"name array byte size would overflow", "", math.MaxInt, 1},
		{"zero words", "", 1, 0},
		{"too many words", "", 1, 1<<(len(layout.CounterRegistry{}.Counts)-1) + 1},
		{"embedded NUL", "a\x00b", 1, 1},
		{"prefix exceeds field", strings.Repeat("x", len(layout.Counter{}.Name)), 1, 1},
		{"only final name exceeds field", strings.Repeat("x", len(layout.Counter{}.Name)-2), 11, 1},
		{"zero suffix already registered", "real/", 11, 2},
		{"last of many names already registered", "late/", 11, 2},
		{"last of few names already registered", "other/", 2, 1},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newModuleMemory()
			counters, _, err := cpconfig.ModuleCounterRegistry(&memory.Module, "rules")
			require.NoError(t, err)
			existing := []string{"real/0", "late/10", "other/1"}
			for _, name := range existing {
				_, err := cpconfig.RegisterCounter(counters, name, 2)
				require.NoError(t, err)
			}
			before := counters.MemoryContext.Get().BallocCount

			base, err := cpconfig.RegisterCounterRange(counters, tc.prefix, tc.count, tc.size)

			require.Error(t, err)
			require.Equal(t, uint64(layout.CounterInvalid), base)
			require.Equal(t, before, counters.MemoryContext.Get().BallocCount)
			require.Equal(t, uint64(len(existing)), counters.Count)
			for idx, name := range existing {
				require.Equal(t, uint64(idx), cpconfig.LookupCounter(counters, name))
			}
			requireIndexed(t, counters)
		})
	}
}

// Test_RegisterCounterRange_Exhausted verifies that failure at either
// allocation returns all borrowed memory and permits retry in place.
func Test_RegisterCounterRange_Exhausted(t *testing.T) {
	// The range spills into a second name chunk, so it needs a chunk, a
	// directory of two chunks and a larger index.
	const count = int(layout.CounterNameChunkLen) + 2
	const chunk = uintptr(layout.CounterNameChunkLen) * unsafe.Sizeof(layout.Counter{})
	const directory = 2 * unsafe.Sizeof(shm.Ptr[layout.Counter]{})
	cases := []struct {
		name string
		kept []uintptr
	}{
		{"no free block", nil},
		{"room for a name chunk only", []uintptr{chunk}},
		{"room for names only", []uintptr{chunk, directory}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newModuleMemory()
			counters, _, err := cpconfig.ModuleCounterRegistry(&memory.Module, "rules")
			require.NoError(t, err)
			_, err = cpconfig.RegisterCounter(counters, "fixed", 1)
			require.NoError(t, err)
			restore := nativetest.LeaveOnly(t, &memory.Allocator, tc.kept...)
			free := shmalloc.FreeSize(&memory.Allocator)

			_, err = cpconfig.RegisterCounterRange(counters, "real/", count, 2)

			require.ErrorIs(t, err, shmalloc.ErrNoMemory)
			require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator))
			require.Equal(t, uint64(1), counters.Count)
			require.Zero(t, cpconfig.LookupCounter(counters, "fixed"))
			requireIndexed(t, counters)
			restore()
			base, err := cpconfig.RegisterCounterRange(counters, "real/", count, 2)
			require.NoError(t, err)
			require.Equal(t, uint64(1), base)
			requireIndexed(t, counters)
		})
	}
}

// Test_RegisterCounterRange_Replacement verifies that each worker keeps
// values by name across reordered IDs and clears only an expired slot, and
// that a generation from before the slot's reuse refuses to read it.
func Test_RegisterCounterRange_Replacement(t *testing.T) {
	memory := newPublishedFixture(t)
	first := newBlackhole(t, memory, "a")
	base, err := cpconfig.RegisterCounterRange(&first.CounterRegistry, "real/", 3, 2)
	require.NoError(t, err)
	require.NoError(t, updateModules(t, memory, first))
	names := &first.CounterRegistry
	offsets := []uint64{names.Counter(base).Offset, names.Counter(base + 1).Offset, names.Counter(base + 2).Offset}
	require.NotEqual(t, offsets[0], offsets[1])
	require.NotEqual(t, offsets[0], offsets[2])
	require.NotEqual(t, offsets[1], offsets[2])
	workers := map[string]uint64{}
	for counter, values := range publishedValues(memory.Instance().Cp.CpConfigGen.Get()) {
		name := shm.String(counter.Name[:])
		if strings.HasPrefix(name, "real/") {
			workers[name]++
			values[0], values[1] = counter.Offset+1, workers[name]
		}
	}

	pinned, err := memory.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()

	// Each worker has a distinct second word, and each name a distinct first.
	check := func(name string, offset uint64, age uint32, cleared bool) {
		t.Helper()
		seen := uint64(0)
		for counter, values := range publishedValues(memory.Instance().Cp.CpConfigGen.Get()) {
			if !shm.Equal(counter.Name[:], name) {
				continue
			}
			seen++
			require.Equal(t, offset, counter.Offset, name)
			require.Equal(t, age, counter.Age, name)
			want := []uint64{offset + 1, seen}
			if cleared {
				clear(want)
			}
			require.Equal(t, want, values, name)
		}
		require.Equal(t, uint64(2), seen, name)
	}

	second := newBlackhole(t, memory, "a")
	for _, name := range []string{"real/1", "real/0"} {
		_, err := cpconfig.RegisterCounter(&second.CounterRegistry, name, 2)
		require.NoError(t, err)
	}
	require.NoError(t, updateModules(t, memory, second))
	requireIndexed(t, &second.CounterRegistry)
	check("real/0", offsets[0], 0, false)
	check("real/1", offsets[1], 0, false)
	check("real/2", offsets[2], 1, false)

	third := newBlackhole(t, memory, "a")
	_, err = cpconfig.RegisterCounterRange(&third.CounterRegistry, "real/", 2, 2)
	require.NoError(t, err)
	_, err = cpconfig.RegisterCounter(&third.CounterRegistry, "fresh", 2)
	require.NoError(t, err)
	require.NoError(t, updateModules(t, memory, third))
	requireIndexed(t, &third.CounterRegistry)
	require.Equal(t, uint64(layout.CounterInvalid), cpconfig.LookupCounter(&third.CounterRegistry, "real/2"))
	check("real/0", offsets[0], 0, false)
	check("real/1", offsets[1], 0, false)
	check("fresh", offsets[2], 0, true)

	// The first generation still calls the reused slot by its old name.
	_, err = pinned.CountersByTags(nil, []string{"real/2"})
	require.ErrorIs(t, err, zone.ErrGenerationSuperseded)
}

// Benchmark_RegisterCounterRange measures generating and registering
// two-word names after a module's five fixed counters.
func Benchmark_RegisterCounterRange(b *testing.B) {
	modes := []struct {
		name     string
		register func(*layout.CounterRegistry, int) error
	}{
		{"scalar", func(counters *layout.CounterRegistry, count int) error {
			for idx := range count {
				if _, err := cpconfig.RegisterCounter(counters, "real/"+strconv.Itoa(idx), 2); err != nil {
					return err
				}
			}
			return nil
		}},
		{"bulk", func(counters *layout.CounterRegistry, count int) error {
			_, err := cpconfig.RegisterCounterRange(counters, "real/", count, 2)
			return err
		}},
	}
	for _, mode := range modes {
		for _, count := range []int{1000, 100000} {
			b.Run(fmt.Sprintf("%s/count=%d", mode.name, count), func(b *testing.B) {
				dataplane := nativetest.NewDataplane(b, nativetest.Config{
					Modules:  []string{"blackhole"},
					CPMemory: 256 << 20,
				})
				owner := dataplane.AttachAgent(b, "owner", 128<<20)
				b.ReportAllocs()
				var agentBytes uint64
				for b.Loop() {
					b.StopTimer()
					module, err := cpconfig.NewBlackhole(owner, "a")
					require.NoError(b, err)
					before := owner.FreeSize()
					b.StartTimer()
					err = mode.register(&module.CounterRegistry, count)
					b.StopTimer()
					require.NoError(b, err)
					agentBytes = before - owner.FreeSize()
					require.NoError(b, cpconfig.FreeBlackhole(module))
					b.StartTimer()
				}
				b.ReportMetric(float64(agentBytes), "agent-B/op")
				b.ReportMetric(float64(b.Elapsed().Nanoseconds())/float64(b.N*count), "ns/counter")
			})
		}
	}
}

// Test_ReserveCounters_ExistingNames verifies that resizing and a rejected
// oversized request preserve registered names and their positions.
func Test_ReserveCounters_ExistingNames(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"blackhole"}})
	owner, err := agent.Attach(dataplane.Instance(), "reserve", 16<<20)
	require.NoError(t, err)
	module, err := cpconfig.NewBlackhole(owner, "reserve")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cpconfig.FreeBlackhole(module)) })
	counters := &module.CounterRegistry
	first, err := cpconfig.RegisterCounter(counters, "first", 2)
	require.NoError(t, err)
	require.NoError(t, cpconfig.ReserveCounters(counters, 1025))
	require.NoError(t, cpconfig.ReserveCounters(counters, 1))
	require.ErrorIs(t, cpconfig.ReserveCounters(counters, ^uint64(0)), shmalloc.ErrNoMemory)
	require.Equal(t, first, cpconfig.LookupCounter(counters, "first"))
	second, err := cpconfig.RegisterCounter(counters, "second", 2)
	require.NoError(t, err)
	require.Equal(t, first+1, second)
	require.Equal(t, second, cpconfig.LookupCounter(counters, "second"))
}

// Test_RegisterPairGroup_Index verifies that ordinary lookup finds each
// group member before and after the index grows, for all hash tail lengths.
func Test_RegisterPairGroup_Index(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"blackhole"}})
	owner, err := agent.Attach(dataplane.Instance(), "groups", 16<<20)
	require.NoError(t, err)
	module, err := cpconfig.NewBlackhole(owner, "groups")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cpconfig.FreeBlackhole(module)) })
	counters := &module.CounterRegistry
	require.NoError(t, cpconfig.ReserveCounters(counters, 1024))
	expected := map[string]uint64{}
	for length := 1; length <= 122; length++ {
		base := strings.Repeat("x", length)
		first := counters.Count
		suffixes := []string{"a", "ab", "abc", "abcd"}
		index, err := cpconfig.RegisterPairGroup(counters, []byte(base), suffixes)
		require.NoError(t, err)
		require.Equal(t, first, index)
		expected[base] = first
		for idx, suffix := range suffixes {
			expected[base+"/"+suffix] = first + 1 + uint64(idx)
		}
	}
	for _, suffix := range []string{"a\x00b", strings.Repeat("z", 124)} {
		before := counters.Count
		_, err := cpconfig.RegisterPairGroup(counters, []byte("new"), []string{suffix})
		require.ErrorIs(t, err, cpconfig.ErrInvalidName)
		require.Equal(t, before, counters.Count)
	}
	_, err = cpconfig.RegisterPairGroup(counters, []byte("x"), nil)
	require.Error(t, err)
	for _, capacity := range []uint64{1024, 2048} {
		require.NoError(t, cpconfig.ReserveCounters(counters, capacity))
		for name, index := range expected {
			require.Equal(t, index, cpconfig.LookupCounter(counters, name), name)
		}
	}
}

// Test_LookupCounter_RegisteredAndMissing verifies that lookup returns stable
// registry indexes and the public invalid sentinel.
func Test_LookupCounter_RegisteredAndMissing(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"blackhole"}})
	owner, err := agent.Attach(dataplane.Instance(), "lookup", 16<<20)
	require.NoError(t, err)
	module, err := cpconfig.NewBlackhole(owner, "lookup")
	require.NoError(t, err)
	for _, name := range []string{"packets", "bytes"} {
		index, err := cpconfig.RegisterCounter(&module.CounterRegistry, name, 1)
		require.NoError(t, err)
		require.Equal(t, index, cpconfig.LookupCounter(&module.CounterRegistry, name))
	}
	require.Equal(t, uint64(layout.CounterInvalid), cpconfig.LookupCounter(&module.CounterRegistry, "missing"))
	require.NoError(t, cpconfig.FreeBlackhole(module))
}

// Test_LookupCounter_RejectsAliasedNames verifies that invalid references cannot
// resolve a registered counter by truncating its name.
func Test_LookupCounter_RejectsAliasedNames(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"blackhole"}})
	owner, err := agent.Attach(dataplane.Instance(), "lookup", 16<<20)
	require.NoError(t, err)
	module, err := cpconfig.NewBlackhole(owner, "lookup")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cpconfig.FreeBlackhole(module)) })
	name := strings.Repeat("n", len(layout.Counter{}.Name)-1)
	index, err := cpconfig.RegisterCounter(&module.CounterRegistry, name, 1)
	require.NoError(t, err)
	require.Equal(t, index, cpconfig.LookupCounter(&module.CounterRegistry, name))
	_, err = cpconfig.RegisterCounter(&module.CounterRegistry, "short", 1)
	require.NoError(t, err)
	cases := []struct {
		name  string
		value string
	}{
		{name: "name exceeds its field", value: name + "x"},
		{name: "name contains NUL", value: "short\x00suffix"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, uint64(layout.CounterInvalid), cpconfig.LookupCounter(&module.CounterRegistry, tc.value))
		})
	}
}

// Test_RegisterCounter_DirectoryExhaustedReturnsChunk verifies that a
// name chunk is given back when the chunk directory cannot grow, leaving
// the registry as it was and able to grow once memory returns.
func Test_RegisterCounter_DirectoryExhaustedReturnsChunk(t *testing.T) {
	memory := newModuleMemory()
	counters, _, err := cpconfig.ModuleCounterRegistry(&memory.Module, "rules")
	require.NoError(t, err)
	// Fills the first chunk, so the next name needs a second chunk and a
	// directory grown past its single slot.
	for idx := range layout.CounterNameChunkLen {
		_, err = cpconfig.RegisterCounter(counters, fmt.Sprintf("c%d", idx), 1)
		require.NoError(t, err)
	}
	require.EqualValues(t, 1, counters.NameChunkCapacity, "the directory is full")
	restore := nativetest.LeaveOnly(t, &memory.Allocator, uintptr(layout.CounterNameChunkLen)*unsafe.Sizeof(layout.Counter{}))
	free := shmalloc.FreeSize(&memory.Allocator)
	next := fmt.Sprintf("c%d", layout.CounterNameChunkLen)

	_, err = cpconfig.RegisterCounter(counters, next, 1)

	require.ErrorIs(t, err, shmalloc.ErrNoMemory)
	require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator), "the chunk is given back")
	require.EqualValues(t, 1, counters.NameChunkCount)
	require.EqualValues(t, 1, counters.NameChunkCapacity)
	require.EqualValues(t, layout.CounterNameChunkLen, counters.Count)

	restore()
	index, err := cpconfig.RegisterCounter(counters, next, 1)
	require.NoError(t, err)
	require.EqualValues(t, layout.CounterNameChunkLen, index)
	require.Equal(t, "c0", shm.String(counters.Counter(0).Name[:]), "the first chunk moves with the directory")
}

// Test_LookupCounter_ChunkedNames verifies lookup beyond one contiguous allocation.
func Test_LookupCounter_ChunkedNames(t *testing.T) {
	dp := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"blackhole"}, CPMemory: 512 << 20})
	owner, err := agent.Attach(dp.Instance(), "chunks", 384<<20)
	require.NoError(t, err)
	module, err := cpconfig.NewBlackhole(owner, "chunks")
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, cpconfig.FreeBlackhole(module)) })
	counters, _, err := cpconfig.ModuleCounterRegistry(module, "chunked")
	require.NoError(t, err)
	limit := shmalloc.MaxArrayLen[layout.Counter]()
	_, err = cpconfig.RegisterCounterRange(counters, "name/", int(limit), 1)
	require.NoError(t, err)
	for idx := limit; idx <= limit+1; idx++ {
		_, err = cpconfig.RegisterCounter(counters, fmt.Sprintf("name/%d", idx), 1)
		require.NoError(t, err)
	}
	for _, idx := range []uint64{0, limit - 1, limit, limit + 1} {
		require.Equal(t, idx, cpconfig.LookupCounter(counters, fmt.Sprintf("name/%d", idx)))
	}
	chunks := counters.NameChunkCount
	counters.NameChunkCount = 0
	got := cpconfig.LookupCounter(counters, "name/0")
	counters.NameChunkCount = chunks
	require.EqualValues(t, layout.CounterInvalid, got)

	last := &unsafe.Slice(counters.NameChunks.Get(), chunks)[(limit+1)/layout.CounterNameChunkLen]
	saved := last.Get()
	last.Set(nil)
	defer last.Set(saved)
	require.EqualValues(t, layout.CounterInvalid, cpconfig.LookupCounter(counters, fmt.Sprintf("name/%d", limit+1)))
}
