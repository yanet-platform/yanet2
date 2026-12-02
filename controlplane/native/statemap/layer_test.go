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

// blocks returns how many blocks the memory's context holds.
func (m *layerMemory) blocks() uint64 {
	return m.Context.BallocCount - m.Context.BfreeCount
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

// Test_NewLayer_BuildsCGeometry verifies that a layer rounds its index and
// overflow buckets, cuts its stores into chunks and takes header, chunk
// arrays and chunks of the sizes and counts fwmap_new does, every block
// but the chunk arrays zeroed.
func Test_NewLayer_BuildsCGeometry(t *testing.T) {
	type geometry struct {
		Index, Mask, Extra          uint32
		KeysInChunk, KeyChunks      uint32
		ValuesInChunk, ValueChunks  uint32
		Header, BucketChunk         uint64
		BucketChunks                uint64
		KeyChunkSizes, ValueChunkSz []uint64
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
			want: geometry{
				Index: 16, Mask: 3, KeysInChunk: 16, KeyChunks: 1, ValuesInChunk: 16, ValueChunks: 1,
				Header: 192, BucketChunk: 256, BucketChunks: 1, KeyChunkSizes: []uint64{256}, ValueChunkSz: []uint64{640},
			},
		},
		{
			name: "index one and one overflow bucket, ipv6, two workers", arena: datasize.MB,
			config: fw6Config(1, 1, 2),
			want: geometry{
				Index: 16, Mask: 3, Extra: 1, KeysInChunk: 16, KeyChunks: 1, ValuesInChunk: 16, ValueChunks: 1,
				Header: 256, BucketChunk: 256, BucketChunks: 1, KeyChunkSizes: []uint64{640}, ValueChunkSz: []uint64{640},
			},
		},
		{
			name: "index 16 and 1,000 overflow buckets, ipv4, 64 workers", arena: datasize.MB,
			config: fw4Config(16, 1000, 64),
			want: geometry{
				Index: 16, Mask: 3, Extra: 1024, KeysInChunk: 16, KeyChunks: 1, ValuesInChunk: 16, ValueChunks: 1,
				Header: 4224, BucketChunk: 256, BucketChunks: 1, KeyChunkSizes: []uint64{256}, ValueChunkSz: []uint64{640},
			},
		},
		{
			name: "index 1,000, ipv6, two workers", arena: datasize.MB,
			config: fw6Config(1000, 0, 2),
			want: geometry{
				Index: 1024, Mask: 255, KeysInChunk: 1024, KeyChunks: 1, ValuesInChunk: 1024, ValueChunks: 1,
				Header: 256, BucketChunk: 16384, BucketChunks: 1, KeyChunkSizes: []uint64{40960}, ValueChunkSz: []uint64{40960},
			},
		},
		{
			name: "fwstate's default index and overflow, ipv4, two workers", arena: 192 * datasize.MB,
			config: fw4Config(1<<20, 1024, 2),
			want: geometry{
				Index: 1 << 20, Mask: 1<<18 - 1, Extra: 1024, KeysInChunk: 1 << 20, KeyChunks: 1,
				ValuesInChunk: 1 << 20, ValueChunks: 1, Header: 256, BucketChunk: 16 << 20, BucketChunks: 1,
				KeyChunkSizes: []uint64{16 << 20}, ValueChunkSz: []uint64{40 << 20},
			},
		},
		{
			name: "the most overflow buckets", arena: 136 * datasize.MB,
			config: fw4Config(16, 1<<20, 1),
			want: geometry{
				Index: 16, Mask: 3, Extra: 1 << 20, KeysInChunk: 16, KeyChunks: 1, ValuesInChunk: 16, ValueChunks: 1,
				Header: 192, BucketChunk: 256, BucketChunks: 1, KeyChunkSizes: []uint64{256}, ValueChunkSz: []uint64{640},
			},
		},
		{
			name: "keys over two chunks", arena: 200 * datasize.MB,
			config: statemap.Config{KeySize: 32768, ValueSize: 1, HashSeed: 7, WorkerCount: 1, IndexSize: 4096},
			want: geometry{
				Index: 4096, Mask: 1023, KeysInChunk: 2048, KeyChunks: 2, ValuesInChunk: 4096, ValueChunks: 1,
				Header: 192, BucketChunk: 65536, BucketChunks: 1,
				KeyChunkSizes: []uint64{64 << 20, 64 << 20}, ValueChunkSz: []uint64{4096},
			},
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
			require.Equal(t, uint16(20), layer.BucketsChunkShift)
			require.Equal(t, want.Extra, layer.ExtraSize)
			require.Equal(t, uint32(1), layer.ExtraFreeIdx)
			require.Equal(t, want.KeysInChunk, layer.KeysInChunk)
			require.Equal(t, want.KeyChunks, layer.KeysChunkCnt)
			require.Equal(t, want.ValuesInChunk, layer.ValuesInChunk)
			require.Equal(t, want.ValueChunks, layer.ValuesChunkCnt)
			require.Equal(t, tc.config.KeySize, layer.KeySize)
			require.Equal(t, tc.config.ValueSize, layer.ValueSize)
			require.Equal(t, tc.config.WorkerCount, layer.WorkerCount)
			require.Zero(t, layer.KeyCursor)
			require.True(t, layer.Next.IsNil())

			bytes := want.Header + 8*want.BucketChunks + want.BucketChunk*want.BucketChunks +
				64*uint64(want.Extra) + 8*uint64(want.KeyChunks) + 8*uint64(want.ValueChunks)
			blocks := 4 + want.BucketChunks + uint64(len(want.KeyChunkSizes)+len(want.ValueChunkSz))
			if want.Extra > 0 {
				blocks++
			}
			for _, size := range append(want.KeyChunkSizes, want.ValueChunkSz...) {
				bytes += size
			}
			require.Equal(t, bytes, memory.used())
			require.Equal(t, blocks, memory.blocks())

			require.True(t, zeroed(unsafe.Pointer(&layer.Counters(int(layer.WorkerCount))[0]), uintptr(want.Header)-unsafe.Sizeof(*layer)))
			bucketChunks := unsafe.Slice(layer.Buckets.Get(), want.BucketChunks)
			for idx := range bucketChunks {
				require.True(t, zeroed(unsafe.Pointer(bucketChunks[idx].Get()), uintptr(want.BucketChunk)))
			}
			if want.Extra > 0 {
				require.True(t, zeroed(unsafe.Pointer(layer.ExtraBuckets.Get()), 64*uintptr(want.Extra)))
			}
			keyChunks := unsafe.Slice(layer.KeyStore.Get(), want.KeyChunks)
			for idx := range keyChunks {
				require.True(t, zeroed(unsafe.Pointer(keyChunks[idx].Get()), uintptr(want.KeyChunkSizes[idx])))
			}
			valueChunks := unsafe.Slice(layer.ValueStore.Get(), want.ValueChunks)
			for idx := range valueChunks {
				require.True(t, zeroed(unsafe.Pointer(valueChunks[idx].Get()), uintptr(want.ValueChunkSz[idx])))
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
// above the largest, more overflow buckets than one chunk holds and no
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

// Test_Key_AddressesSlotsAcrossChunks verifies that key and value slots
// are found in the chunk holding their index, and none past the index.
func Test_Key_AddressesSlotsAcrossChunks(t *testing.T) {
	memory := newLayerMemory(t, 200*datasize.MB)
	layer, err := statemap.NewLayer(&memory.Context, statemap.Config{KeySize: 32768, ValueSize: 1, HashSeed: 7, WorkerCount: 1, IndexSize: 4096})
	require.NoError(t, err)
	defer statemap.FreeLayer(&memory.Context, layer)
	keyChunks := unsafe.Slice(layer.KeyStore.Get(), 2)
	values := layer.ValueStore.Get().Get()

	require.Equal(t, unsafe.Pointer(keyChunks[0].Get()), statemap.Key(layer, 0))
	require.Equal(t, unsafe.Add(unsafe.Pointer(keyChunks[0].Get()), 2047*32768), statemap.Key(layer, 2047))
	require.Equal(t, unsafe.Pointer(keyChunks[1].Get()), statemap.Key(layer, 2048))
	require.Equal(t, unsafe.Add(unsafe.Pointer(values), 4095), statemap.Value(layer, 4095))
	require.Nil(t, statemap.Key(layer, 4096))
	require.Nil(t, statemap.Value(layer, 4096))
}

// Benchmark_NewLayer measures building an IPv4 layer of fwstate's default
// size; each build is freed outside the measurement.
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
