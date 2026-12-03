//go:build linux && (amd64 || arm64)

package pdumpshm_test

import (
	"fmt"
	"math"
	"strings"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm"
)

// acceptAll is a program that accepts every packet: it returns one.
//
// Each word is a DPDK instruction: opcode, registers, offset and
// immediate, low byte first.
var acceptAll = []uint64{
	0x0000_0001_0000_00b7, // mov r0, 1
	0x0000_0000_0000_0095, // exit
}

// ownerMemory is a test agent's memory before its arena: a dataplane zone
// header whose module table names pdump, its one worker, and the agent.
type ownerMemory struct {
	Dp      layout.DpConfig
	Modules [1]layout.DpModule
	Workers [1]shm.Ptr[layout.DpWorker]
	Worker  layout.DpWorker
	Agent   layout.Agent
}

// ownerArena is the size of a test agent's memory.
const ownerArena = 4 * datasize.MB

// newOwner returns an agent over an arena serving a dataplane that knows
// pdump and whose one worker published the time, zero for none, all in one
// block of Go memory the relative pointers stay within.
func newOwner(now uint64) *agent.Agent {
	backing := make([]byte, ownerArena.Bytes())
	memory := (*ownerMemory)(unsafe.Pointer(&backing[0]))
	shm.CopyString(memory.Modules[0].Name[:], pdumpshm.ModuleType)
	memory.Dp.ModuleCount = uint64(len(memory.Modules))
	memory.Dp.DpModules.Set(&memory.Modules[0])
	memory.Worker.CurrentTime = now
	memory.Workers[0].Set(&memory.Worker)
	memory.Dp.WorkerCount = uint64(len(memory.Workers))
	memory.Dp.Workers.Set(&memory.Workers[0])

	memory.Agent.DpConfig.Set(&memory.Dp)
	arena := unsafe.Sizeof(*memory)
	shmalloc.Init(&memory.Agent.BlockAllocator)
	shmalloc.PutArena(&memory.Agent.BlockAllocator, unsafe.Pointer(&backing[arena]), uintptr(len(backing))-arena)
	shmalloc.ContextInit(&memory.Agent.MemoryContext, "owner", &memory.Agent.BlockAllocator)
	return &agent.Agent{Instance: &zone.Instance{Dp: &memory.Dp}, Agent: &memory.Agent}
}

// configOf returns the pdump configuration a module header opens.
func configOf(module *layout.CpModule) *layout.PdumpModuleConfig {
	return (*layout.PdumpModuleConfig)(unsafe.Pointer(module))
}

// captureConfig returns a configuration of the accepting program and the
// text "ip" capturing input into the ring "capture-ring".
func captureConfig() pdumpshm.Config {
	return pdumpshm.Config{
		Filter:  "ip",
		Program: acceptAll,
		Mode:    pdumpshm.DefaultMode,
		Ring:    "capture-ring",
	}
}

// newConfig returns the configuration capture the owner built, freed when
// the test ends.
func newConfig(t *testing.T, owner *agent.Agent, config pdumpshm.Config) *layout.PdumpModuleConfig {
	t.Helper()
	module, err := pdumpshm.NewConfig(owner, "capture", config)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, pdumpshm.FreeConfig(module)) })
	return configOf(module)
}

// held returns the bytes a memory context holds.
func held(context *layout.MemoryContext) uint64 {
	return context.BallocSize - context.BfreeSize
}

// requireAgentAsFound fails unless the agent holds the free bytes it held
// before, no memory context and no hold.
func requireAgentAsFound(t *testing.T, owner *agent.Agent, free uintptr) {
	t.Helper()
	require.Equal(t, free, shmalloc.FreeSize(&owner.Agent.BlockAllocator), "the agent's free bytes")
	require.True(t, owner.Agent.MemoryContext.FirstChild.IsNil(), "the agent's memory contexts")
	require.Zero(t, owner.Agent.LoadedEntityCount, "the agent's holds")
}

// filterText returns the NUL-terminated text a configuration stores, its
// terminator included.
func filterText(config *layout.PdumpModuleConfig) []byte {
	text := config.Filter.Get()
	length := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(text), length)) != 0 {
		length++
	}
	return unsafe.Slice(text, length+1)
}

// program returns the instructions a configuration stores.
func program(config *layout.PdumpModuleConfig) []uint64 {
	return unsafe.Slice((*uint64)(unsafe.Pointer(config.FilterIns.Get())), config.FilterInsCount)
}

// Test_NewConfig_StoresCapture verifies that a configuration holds the
// capture's mode, its snapshot length, zero selecting the largest packet,
// the program word for word, the filter's text NUL-terminated and the link
// to its ring, charging the configuration, the program and the text to the
// agent.
func Test_NewConfig_StoresCapture(t *testing.T) {
	long := make([]uint64, 4096)
	for idx := range long {
		long[idx] = uint64(idx)<<32 | 0xb7
	}
	cases := []struct {
		name        string
		filter      string
		program     []uint64
		mode        uint32
		snaplen     uint32
		wantSnaplen uint32
	}{
		{name: "input with the default snapshot", filter: "", program: acceptAll, mode: 1, snaplen: 0, wantSnaplen: pdumpshm.DefaultSnaplen},
		{name: "drops with a short snapshot", filter: "ip", program: acceptAll, mode: 2, snaplen: 64, wantSnaplen: 64},
		{name: "both queues with the largest snapshot", filter: "tcp port 80", program: acceptAll, mode: 3, snaplen: pdumpshm.DefaultSnaplen, wantSnaplen: pdumpshm.DefaultSnaplen},
		{name: "no queue", filter: "ip6", program: acceptAll, mode: 0, snaplen: 1, wantSnaplen: 1},
		{name: "a long program", filter: strings.Repeat("ip or ", 100) + "ip", program: long, mode: 1, snaplen: 128, wantSnaplen: 128},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner := newOwner(0)
			config := newConfig(t, owner, pdumpshm.Config{
				Filter: tc.filter, Program: tc.program, Mode: tc.mode, Snaplen: tc.snaplen, Ring: "capture-ring",
			})

			module := &config.CpModule
			require.Equal(t, pdumpshm.ModuleType, shm.String(module.Type[:]))
			require.Equal(t, "capture", shm.String(module.Name[:]))
			require.Equal(t, layout.PdumpMode(tc.mode), config.Mode)
			require.Equal(t, tc.wantSnaplen, config.Snaplen)
			require.Equal(t, tc.program, program(config))
			require.Equal(t, append([]byte(tc.filter), 0), filterText(config))
			require.True(t, config.RateBucket.IsNil(), "no rate, no bucket")
			links := unsafe.Slice(module.Objects.Get(), module.ObjectCount)
			require.Less(t, config.RingLinkIdx, module.ObjectCount)
			link := links[config.RingLinkIdx]
			require.Equal(t, []string{pdumpshm.RingType, "capture-ring"}, []string{shm.String(link.Type[:]), shm.String(link.Name[:])})
			require.Equal(t,
				uint64(unsafe.Sizeof(*config))+8*uint64(len(tc.program))+uint64(len(tc.filter))+1,
				held(&owner.Agent.MemoryContext),
				"the agent holds the configuration, the program and the text",
			)
		})
	}
}

// Test_NewConfig_RegistersRateCounter verifies that a configuration counts
// the packets its capture rate refuses in a counter of one value.
func Test_NewConfig_RegistersRateCounter(t *testing.T) {
	config := newConfig(t, newOwner(0), captureConfig())

	counters := &config.CpModule.CounterRegistry
	names := unsafe.Slice(counters.Names.Get(), counters.Count)
	require.Less(t, config.RateSkippedCounterId, counters.Count)
	counter := names[config.RateSkippedCounterId]
	require.Equal(t, "pdump_rate_skipped", shm.String(counter.Name[:]))
	require.Equal(t, uint64(1), counter.Size)
}

// Test_NewConfig_RateBucketStartsFullAtWorkerTime verifies that a capture
// rate gets a cache-line aligned token bucket anchored at the time the
// worker published, with the cost and capacity the dataplane's rate setup
// gives it.
func Test_NewConfig_RateBucketStartsFullAtWorkerTime(t *testing.T) {
	const now = 123_456_789
	cases := []struct {
		rate uint64
		want layout.TokenBucket
	}{
		{rate: 1, want: layout.TokenBucket{Edt: now, Cost: 1_000_000_000, Cap: 32_000_000_000}},
		{rate: 32001, want: layout.TokenBucket{Edt: now, Cost: 31250, Cap: 1_031_250}},
		{rate: pdumpshm.MaxRatePPS, want: layout.TokenBucket{Edt: now, Cost: 1000, Cap: 1_000_000}},
	}
	for _, tc := range cases {
		t.Run(fmt.Sprintf("%d packets per second", tc.rate), func(t *testing.T) {
			config := captureConfig()
			config.RatePPS = tc.rate

			built := newConfig(t, newOwner(now), config)

			bucket := built.RateBucket.Get()
			require.NotNil(t, bucket)
			require.Zero(t, uintptr(unsafe.Pointer(bucket))%unsafe.Sizeof(*bucket), "the bucket's cache line")
			require.Equal(t, tc.want, *bucket)
		})
	}
}

// Test_NewConfig_RateChargesBucketOnlyWhenSet verifies that only a nonzero
// rate charges the agent a token bucket, and that the free of either gives
// every byte back.
func Test_NewConfig_RateChargesBucketOnlyWhenSet(t *testing.T) {
	owner := newOwner(987_654_321)
	allocator := &owner.Agent.BlockAllocator
	free := shmalloc.FreeSize(allocator)
	charged := func(rate uint64) uintptr {
		config := captureConfig()
		config.RatePPS = rate
		module, err := pdumpshm.NewConfig(owner, "capture", config)
		require.NoError(t, err)
		used := free - shmalloc.FreeSize(allocator)
		require.NoError(t, pdumpshm.FreeConfig(module))
		requireAgentAsFound(t, owner, free)
		return used
	}

	unlimited := charged(0)
	limited := charged(32001)

	require.Equal(t, unsafe.Sizeof(layout.TokenBucket{}), limited-unlimited)
}

// Test_NewConfig_RefusesBeforeAllocating verifies that a name, a ring, a
// mode, a rate, a program or a filter text the configuration cannot take,
// and a rate before any worker published the time, are refused with their
// sentinel and leave the agent as it found it.
func Test_NewConfig_RefusesBeforeAllocating(t *testing.T) {
	cases := []struct {
		name   string
		module string
		change func(config *pdumpshm.Config)
		now    uint64
		err    error
	}{
		{name: "module name filling its field", module: strings.Repeat("p", 80), err: cpconfig.ErrInvalidName},
		{name: "ring name with a NUL", module: "capture", change: func(config *pdumpshm.Config) { config.Ring = "ring\x00tail" }, err: cpconfig.ErrInvalidName},
		{name: "no ring", module: "capture", change: func(config *pdumpshm.Config) { config.Ring = "" }, err: pdumpshm.ErrInvalidConfig},
		{name: "unknown mode", module: "capture", change: func(config *pdumpshm.Config) { config.Mode = 4 }, err: pdumpshm.ErrInvalidConfig},
		{name: "rate above the maximum", module: "capture", now: 1, change: func(config *pdumpshm.Config) { config.RatePPS = pdumpshm.MaxRatePPS + 1 }, err: pdumpshm.ErrInvalidConfig},
		{name: "largest rate", module: "capture", now: 1, change: func(config *pdumpshm.Config) { config.RatePPS = math.MaxUint64 }, err: pdumpshm.ErrInvalidConfig},
		{name: "empty program", module: "capture", change: func(config *pdumpshm.Config) { config.Program = nil }, err: pdumpshm.ErrInvalidConfig},
		{name: "filter text with a NUL", module: "capture", change: func(config *pdumpshm.Config) { config.Filter = "ip\x00tcp" }, err: pdumpshm.ErrInvalidConfig},
		{name: "rate without the time", module: "capture", change: func(config *pdumpshm.Config) { config.RatePPS = 1000 }, err: pdumpshm.ErrNoTime},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			owner := newOwner(tc.now)
			free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
			config := captureConfig()
			if tc.change != nil {
				tc.change(&config)
			}

			module, err := pdumpshm.NewConfig(owner, tc.module, config)

			require.ErrorIs(t, err, tc.err)
			require.Nil(t, module)
			requireAgentAsFound(t, owner, free)
		})
	}
}

// Test_NewConfig_ExhaustionFreesEverything verifies that a build that runs
// out of memory at any of its allocations gives the agent back every byte
// it took.
func Test_NewConfig_ExhaustionFreesEverything(t *testing.T) {
	owner := newOwner(1)
	free := shmalloc.FreeSize(&owner.Agent.BlockAllocator)
	config := captureConfig()
	config.RatePPS = 1000

	failed := nativetest.FailEachAllocation(t, &owner.Agent.BlockAllocator, func() error {
		module, err := pdumpshm.NewConfig(owner, "capture", config)
		if err != nil {
			return err
		}
		return pdumpshm.FreeConfig(module)
	})

	require.NotZero(t, failed)
	requireAgentAsFound(t, owner, free)
}
