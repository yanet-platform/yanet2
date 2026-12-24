//go:build linux && (amd64 || arm64)

package statemap_test

import (
	"os"
	"os/exec"
	"strconv"
	"strings"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
)

// Key and value sizes of the fwstate maps' layers.
const (
	key4Size  = uint16(unsafe.Sizeof(layout.Fw4StateKey{}))
	key6Size  = uint16(unsafe.Sizeof(layout.Fw6StateKey{}))
	valueSize = uint16(unsafe.Sizeof(layout.FwStateValue{}))
)

// layerMemory is an allocator, a root memory context allocating from it
// and a table, at the start of the Go memory whose rest is the
// allocator's arena.
type layerMemory struct {
	Allocator layout.BlockAllocator
	Context   layout.MemoryContext
	Table     layout.Fwtable
}

// newLayerMemory returns layer memory with an arena of about size bytes,
// every byte of it set, so a block the build fails to zero shows.
func newLayerMemory(t testing.TB, size datasize.ByteSize) *layerMemory {
	t.Helper()
	backing := make([]byte, size.Bytes())
	for idx := range backing {
		backing[idx] = 0xa5
	}
	memory := (*layerMemory)(unsafe.Pointer(&backing[0]))
	*memory = layerMemory{}
	arena := unsafe.Sizeof(*memory)
	shmalloc.Init(&memory.Allocator)
	shmalloc.PutArena(&memory.Allocator, unsafe.Pointer(&backing[arena]), uintptr(len(backing))-arena)
	shmalloc.ContextInit(&memory.Context, "layers", &memory.Allocator)
	return memory
}

// used returns the bytes the memory's context holds.
func (m *layerMemory) used() uint64 {
	return m.Context.BallocSize - m.Context.BfreeSize
}

// fw4Config returns the configuration of an IPv4 fwstate layer of the
// index, overflow buckets and workers, with a given seed.
func fw4Config(index, extra uint32, workers uint16) statemap.Config {
	return statemap.Config{
		KeySize:              key4Size,
		ValueSize:            valueSize,
		HashSeed:             7,
		WorkerCount:          workers,
		IndexSize:            index,
		ExtraBucketCount:     extra,
		KeyEqualFunction:     layout.FwmapKeyEqualFw4,
		CopyKeyFunction:      layout.FwmapCopyKeyFw4,
		UpdateValueFunction:  layout.FwmapUpdateValueFwstate,
		PromoteValueFunction: layout.FwmapPromoteValueFwstate,
	}
}

// fw6Config returns fw4Config's configuration for an IPv6 layer.
func fw6Config(index, extra uint32, workers uint16) statemap.Config {
	config := fw4Config(index, extra, workers)
	config.KeySize = key6Size
	config.KeyEqualFunction = layout.FwmapKeyEqualFw6
	config.CopyKeyFunction = layout.FwmapCopyKeyFw6
	return config
}

// zeroed reports whether size bytes from the address are all zero.
func zeroed(address unsafe.Pointer, size uintptr) bool {
	for _, value := range unsafe.Slice((*byte)(address), size) {
		if value != 0 {
			return false
		}
	}
	return true
}

// Test_NewLayer_BuildsCGeometry verifies the rounded capacities of a layer
// and that all slots and worker counters start empty.
func Test_NewLayer_BuildsCGeometry(t *testing.T) {
	type geometry struct {
		Index, Mask, Extra uint32
	}
	cases := []struct {
		name   string
		arena  datasize.ByteSize
		config statemap.Config
		want   geometry
	}{
		{
			name: "zero index and no overflow, ipv4, one worker", arena: datasize.MB,
			config: fw4Config(0, 0, 1),
			want:   geometry{Index: 16, Mask: 3},
		},
		{
			name: "index one and one overflow bucket, ipv6, two workers", arena: datasize.MB,
			config: fw6Config(1, 1, 2),
			want:   geometry{Index: 16, Mask: 3, Extra: 1},
		},
		{
			name: "index 16 and 1,000 overflow buckets, ipv4, 64 workers", arena: datasize.MB,
			config: fw4Config(16, 1000, 64),
			want:   geometry{Index: 16, Mask: 3, Extra: 1024},
		},
		{
			name: "index 1,000, ipv6, two workers", arena: datasize.MB,
			config: fw6Config(1000, 0, 2),
			want:   geometry{Index: 1024, Mask: 255},
		},
		{
			name: "fwstate's default index and overflow, ipv4, two workers", arena: 192 * datasize.MB,
			config: fw4Config(1<<20, 1024, 2),
			want:   geometry{Index: 1 << 20, Mask: 1<<18 - 1, Extra: 1024},
		},
		{
			name: "the most overflow buckets", arena: 136 * datasize.MB,
			config: fw4Config(16, 1<<20, 1),
			want:   geometry{Index: 16, Mask: 3, Extra: 1 << 20},
		},
		{
			name: "large key array", arena: 200 * datasize.MB,
			config: statemap.Config{KeySize: 32768, ValueSize: 1, HashSeed: 7, WorkerCount: 1, IndexSize: 4096},
			want:   geometry{Index: 4096, Mask: 1023},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newLayerMemory(t, tc.arena)

			layer, err := statemap.NewLayer(&memory.Context, tc.config)

			require.NoError(t, err)
			want := tc.want
			require.Equal(t, want.Index, layer.IndexSize)
			require.Equal(t, want.Mask, layer.IndexMask)
			require.Equal(t, want.Extra, layer.ExtraSize)
			require.Equal(t, uint32(1), layer.ExtraFreeIdx)
			require.Equal(t, (uint64(want.Mask)+1+uint64(want.Extra))*uint64(unsafe.Sizeof(layout.FwmapBucket{})), layer.Buckets.ElemLen)
			require.Equal(t, uint64(want.Index)*uint64(tc.config.KeySize), layer.KeyStore.ElemLen)
			require.Equal(t, uint64(want.Index)*uint64(tc.config.ValueSize), layer.ValueStore.ElemLen)
			require.Equal(t, tc.config.KeySize, layer.KeySize)
			require.Equal(t, tc.config.ValueSize, layer.ValueSize)
			require.Equal(t, tc.config.WorkerCount, layer.WorkerCount)
			require.Zero(t, layer.KeyCursor)
			require.True(t, layer.Next.IsNil())

			require.Equal(t, memory.used(), statemap.LayerStats(layer).MemoryUsed)
			counters := layer.Counters(int(layer.WorkerCount))
			require.True(t, zeroed(unsafe.Pointer(&counters[0]), uintptr(len(counters))*unsafe.Sizeof(counters[0])))
			require.Zero(t, uintptr(unsafe.Pointer(layer.Buckets.Extents.Get().Block.Get()))%uintptr(layout.FwmapBucketAlign))
			for _, store := range []*layout.ShmVmapDesc{&layer.Buckets, &layer.KeyStore, &layer.ValueStore} {
				extents := (*shm.VSlice[byte])(unsafe.Pointer(store)).ExtentTable()
				require.NotEmpty(t, extents)
				for idx := range extents {
					require.True(t, zeroed(unsafe.Pointer(extents[idx].Block.Get()), uintptr(extents[idx].Bytes)))
				}
			}

			statemap.FreeLayer(&memory.Context, layer)
			require.Zero(t, memory.used())
		})
	}
}

// Test_NewLayer_WritesFunctionIDs verifies that a layer names the
// functions its configuration selects, and the default ones for ids it
// leaves zero.
func Test_NewLayer_WritesFunctionIDs(t *testing.T) {
	cases := []struct {
		name   string
		config statemap.Config
		want   [5]uint64
	}{
		{
			name:   "fwstate ipv4 functions",
			config: fw4Config(0, 0, 1),
			want: [5]uint64{
				layout.FwmapHashFnv1a, layout.FwmapKeyEqualFw4, layout.FwmapCopyKeyFw4,
				layout.FwmapUpdateValueFwstate, layout.FwmapPromoteValueFwstate,
			},
		},
		{
			name:   "defaults for ids left zero",
			config: statemap.Config{KeySize: 8, ValueSize: 8, HashSeed: 1, WorkerCount: 1},
			want: [5]uint64{
				layout.FwmapHashFnv1a, layout.FwmapKeyEqualDefault, layout.FwmapCopyKeyDefault,
				layout.FwmapUpdateValueDefault, layout.FwmapPromoteValueDefault,
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newLayerMemory(t, datasize.MB)

			layer, err := statemap.NewLayer(&memory.Context, tc.config)

			require.NoError(t, err)
			defer statemap.FreeLayer(&memory.Context, layer)
			got := [5]uint64{
				uint64(layer.HashFnId), uint64(layer.KeyEqualFnId), uint64(layer.CopyKeyFnId),
				uint64(layer.UpdateValueFnId), uint64(layer.PromoteValueFnId),
			}
			require.Equal(t, tc.want, got)
		})
	}
}

// Test_NewLayer_RefusesBeforeAllocating verifies that an index rounding
// above the largest, too many overflow buckets and no
// workers are refused as an invalid layer before anything is allocated,
// while the largest index and overflow count pass the check.
func Test_NewLayer_RefusesBeforeAllocating(t *testing.T) {
	cases := []struct {
		name   string
		config statemap.Config
	}{
		{name: "index rounding above 2^30", config: fw4Config(1<<30+1, 0, 1)},
		{name: "largest 32-bit index", config: fw4Config(1<<32-1, 0, 1)},
		{name: "overflow buckets above 2^20", config: fw4Config(16, 1<<20+1, 1)},
		{name: "no workers", config: fw4Config(16, 0, 0)},
		{name: "empty key", config: statemap.Config{ValueSize: 8, WorkerCount: 1}},
		{name: "empty value", config: statemap.Config{KeySize: 8, WorkerCount: 1}},
		{name: "unknown random function", config: statemap.Config{KeySize: 8, ValueSize: 8, WorkerCount: 1, RandFunction: 99}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newLayerMemory(t, datasize.MB)

			layer, err := statemap.NewLayer(&memory.Context, tc.config)

			require.ErrorIs(t, err, statemap.ErrInvalidConfig)
			require.Nil(t, layer)
			require.Zero(t, memory.Context.BallocCount)
		})
	}

	require.NoError(t, statemap.CheckConfig(fw4Config(1<<30, 1<<20, 1)))
}

// Test_NewLayer_FailsEachAllocation verifies that a layer build refused
// each of its allocations in turn fails as exhausted and gives every byte
// back, the largest index included.
func Test_NewLayer_FailsEachAllocation(t *testing.T) {
	cases := []struct {
		name   string
		config statemap.Config
	}{
		{name: "overflow buckets and two workers", config: fw6Config(64, 16, 2)},
		{name: "no overflow buckets", config: fw4Config(16, 0, 1)},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := newLayerMemory(t, datasize.MB)

			failed := nativetest.FailEachAllocation(t, &memory.Allocator, func() error {
				layer, err := statemap.NewLayer(&memory.Context, tc.config)
				if err != nil {
					return err
				}
				statemap.FreeLayer(&memory.Context, layer)
				return nil
			})

			require.Positive(t, failed)
		})
	}

	t.Run("largest index in too little memory", func(t *testing.T) {
		memory := newLayerMemory(t, 8*datasize.MB)
		free := shmalloc.FreeSize(&memory.Allocator)

		_, err := statemap.NewLayer(&memory.Context, fw4Config(1<<30, 0, 1))

		require.ErrorIs(t, err, shmalloc.ErrNoMemory)
		require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator))
	})
}

// Test_NewLayer_KeepsGivenSeed verifies that a layer keeps the seed its
// configuration gives, whatever random function it names.
func Test_NewLayer_KeepsGivenSeed(t *testing.T) {
	memory := newLayerMemory(t, datasize.MB)
	config := fw4Config(0, 0, 1)
	config.HashSeed = 0xdeadbeef
	config.RandFunction = layout.FwmapRandLcg

	layer, err := statemap.NewLayer(&memory.Context, config)

	require.NoError(t, err)
	defer statemap.FreeLayer(&memory.Context, layer)
	require.Equal(t, uint32(0xdeadbeef), layer.HashSeed)
}

// seedsEnv names the count of layers a seed test's fresh process builds
// and prints the seeds of.
const seedsEnv = "STATEMAP_TEST_SEEDS"

// lcgFirstSeed is the first seed fwmap_rand_lcg draws in a fresh process.
const lcgFirstSeed = "1103527590"

// Test_NewLayer_DrawsSecureSeeds verifies that layers a fresh process
// builds without a seed draw theirs from the system's entropy by default,
// not from the deterministic sequence, so two of them differ.
func Test_NewLayer_DrawsSecureSeeds(t *testing.T) {
	if count := os.Getenv(seedsEnv); count != "" {
		printSeeds(t, count, layout.FwmapUninitialized)
		return
	}

	seeds := freshSeeds(t, "Test_NewLayer_DrawsSecureSeeds", 2)

	require.NotEqual(t, lcgFirstSeed, seeds[0])
	require.NotEqual(t, seeds[0], seeds[1])
}

// Test_NewLayer_SeedsFromLCGFromStateOne verifies that successive layers
// a fresh process builds with the deterministic random function take the
// sequence that starts from state one, as the dataplane library's does.
func Test_NewLayer_SeedsFromLCGFromStateOne(t *testing.T) {
	if count := os.Getenv(seedsEnv); count != "" {
		printSeeds(t, count, layout.FwmapRandLcg)
		return
	}

	seeds := freshSeeds(t, "Test_NewLayer_SeedsFromLCGFromStateOne", 3)

	// The LCG of fwmap_rand_lcg: state = state * 1103515245 + 12345.
	require.Equal(t, []string{lcgFirstSeed, "2524885223", "662824084"}, seeds)
}

// freshSeeds runs the named test in this test binary started anew and
// returns the seeds of the count layers it builds.
//
// The random state is process-wide, so the layers are built by a process
// that runs that test alone.
func freshSeeds(t *testing.T, test string, count int) []string {
	command := exec.Command(os.Args[0], "-test.run=^"+test+"$", "-test.count=1")
	command.Env = append(os.Environ(), seedsEnv+"="+strconv.Itoa(count))
	output, err := command.Output()
	require.NoError(t, err)
	return strings.Fields(string(output))[:count]
}

// printSeeds builds that many layers without a seed, drawing with the
// given random function, and prints their seeds.
func printSeeds(t *testing.T, count string, randFunction uint64) {
	layers, err := strconv.Atoi(count)
	require.NoError(t, err)
	memory := newLayerMemory(t, datasize.MB)
	config := fw4Config(0, 0, 1)
	config.HashSeed = 0
	config.RandFunction = randFunction
	for range layers {
		layer, err := statemap.NewLayer(&memory.Context, config)
		require.NoError(t, err)
		os.Stdout.WriteString(strconv.FormatUint(uint64(layer.HashSeed), 10) + "\n")
		statemap.FreeLayer(&memory.Context, layer)
	}
}

// Test_NewLayer_UsesWholePages verifies that the allocator charges only
// the pages for a dense key array even when a key straddles two blocks.
func Test_NewLayer_UsesWholePages(t *testing.T) {
	memory := newLayerMemory(t, 192*datasize.MB)
	config := statemap.Config{
		IndexSize: 1 << 21, KeySize: 40, ValueSize: 1,
		PageSize: 2 << 20, WorkerCount: 1, HashSeed: 7,
	}
	free := shmalloc.FreeSize(&memory.Allocator)
	layer, err := statemap.NewLayer(&memory.Context, config)
	require.NoError(t, err)
	// 80 MiB of keys, 2 MiB of values, 32 MiB of buckets, and metadata.
	require.Less(t, free-shmalloc.FreeSize(&memory.Allocator), uintptr(115<<20))
	require.Equal(t, memory.used(), statemap.LayerStats(layer).MemoryUsed)
	statemap.FreeLayer(&memory.Context, layer)
	require.Equal(t, free, shmalloc.FreeSize(&memory.Allocator))
}

// Test_Views_UnmappedLayers verifies that layers on a backing page
// larger than the allocator supports can still address every record.
func Test_Views_UnmappedLayers(t *testing.T) {
	for _, page := range []uint64{0, 1 << 30} {
		memory := newLayerMemory(t, 192*datasize.MB)
		config := statemap.Config{PageSize: page, KeySize: 40, ValueSize: 1, HashSeed: 7, WorkerCount: 1, IndexSize: 1 << 21}
		layer, err := statemap.NewLayer(&memory.Context, config)
		require.NoError(t, err)
		var views statemap.Views
		view, err := views.Open(nil, layer)
		require.NoError(t, err)
		const boundary = uint32(shmalloc.MaxSize / 40)
		for _, idx := range []uint32{0, boundary - 1, boundary, layer.IndexSize - 1} {
			*(*uint32)(view.Key(idx)) = idx + 1
			*(*byte)(view.Value(idx)) = byte(idx + 1)
		}
		for _, idx := range []uint32{0, boundary - 1, boundary, layer.IndexSize - 1} {
			require.Equal(t, idx+1, *(*uint32)(view.Key(idx)))
			require.Equal(t, byte(idx+1), *(*byte)(view.Value(idx)))
		}
		require.Nil(t, view.Key(layer.IndexSize))
		require.Nil(t, view.Value(layer.IndexSize))
		views.Release(layer)
		statemap.FreeLayer(&memory.Context, layer)
		require.Zero(t, memory.used())
	}
}

// Test_Views_LayerLifetime verifies that readers share a single view
// until the owner releases the layer.
func Test_Views_LayerLifetime(t *testing.T) {
	memory := newLayerMemory(t, datasize.MB)
	layer, err := statemap.NewLayer(&memory.Context, fw4Config(16, 1, 1))
	require.NoError(t, err)
	defer statemap.FreeLayer(&memory.Context, layer)

	var views statemap.Views
	first, err := views.Open(nil, layer)
	require.NoError(t, err)
	again, err := views.Open(nil, layer)
	require.NoError(t, err)
	require.Same(t, first, again)
	views.Release(layer)

	reopened, err := views.Open(nil, layer)
	require.NoError(t, err)
	require.NotSame(t, first, reopened)
	views.Release(layer)
}

// Benchmark_NewLayer measures building a fresh IPv4 layer.
func Benchmark_NewLayer(b *testing.B) {
	memory := newLayerMemory(b, 192*datasize.MB)
	config := fw4Config(1<<20, 1024, 1)
	for b.Loop() {
		layer, err := statemap.NewLayer(&memory.Context, config)
		require.NoError(b, err)
		b.StopTimer()
		statemap.FreeLayer(&memory.Context, layer)
		b.StartTimer()
	}
}
