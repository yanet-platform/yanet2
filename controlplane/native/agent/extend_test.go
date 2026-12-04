//go:build linux && (amd64 || arm64)

package agent_test

import (
	"fmt"
	"math"
	"runtime"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// Test_Extend_PreservesExistingMemory verifies that growth retains old
// allocations and arena addresses while adding the rounded capacity.
func Test_Extend_PreservesExistingMemory(t *testing.T) {
	cases := []struct {
		name  string
		size  uint64
		added uint64
	}{
		{name: "aligned extension", size: uint64(datasize.MB), added: uint64(datasize.MB)},
		{name: "unaligned extension", size: 9, added: 16},
		{name: "zero extension", size: 0, added: 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			instance := newDataplane(t, 0).Instance()
			attached := attach(t, instance, "probe", datasize.MB).Agent
			other := attach(t, instance, "other", datasize.MB).Agent
			block := shmalloc.ContextAlloc(&attached.MemoryContext, 256)
			require.NotNil(t, block)
			defer shmalloc.ContextFree(&attached.MemoryContext, block, 256)
			data := unsafe.Slice((*byte)(block), 256)
			for idx := range data {
				data[idx] = byte(idx)
			}
			table := attached.Arenas.Get()
			arena := table.Data.Get()
			arenaSize := table.Size
			count := attached.ArenaCount
			free := shmalloc.FreeSize(&attached.BlockAllocator)
			poolFree := zoneFree(instance)

			limit, err := agent.Extend(instance, "probe", tc.size)

			require.NoError(t, err)
			require.Equal(t, uint64(datasize.MB)+tc.added, limit)
			require.Equal(t, limit, atomic.LoadUint64(&attached.MemoryLimit))
			require.Equal(t, uint64(datasize.MB), other.MemoryLimit)
			require.Same(t, arena, attached.Arenas.Get().Data.Get())
			require.Equal(t, arenaSize, attached.Arenas.Get().Size)
			require.Equal(t, free+uintptr(tc.added), shmalloc.FreeSize(&attached.BlockAllocator))
			for idx, value := range data {
				require.Equal(t, byte(idx), value)
			}
			if tc.added == 0 {
				require.Same(t, table, attached.Arenas.Get())
				require.Equal(t, count, attached.ArenaCount)
				require.Equal(t, poolFree, zoneFree(instance))
			} else {
				require.Equal(t, count+1, attached.ArenaCount)
				arenas := unsafe.Slice(attached.Arenas.Get(), attached.ArenaCount)
				require.Equal(t, tc.added, arenas[count].Size)
			}
		})
	}
}

// Test_Extend_RepeatedGrowthReclaimed verifies that relocated arenas remain
// usable and superseding a grown agent returns every added block to the pool.
func Test_Extend_RepeatedGrowthReclaimed(t *testing.T) {
	instance := newDataplane(t, 0).Instance()
	attached := attach(t, instance, "probe", 8).Agent
	poolFree := zoneFree(instance)
	for _, size := range []uint64{32, 64} {
		previous := unsafe.Slice(attached.Arenas.Get(), attached.ArenaCount)
		addresses := make([]*byte, len(previous))
		sizes := make([]uint64, len(previous))
		for idx := range previous {
			addresses[idx] = previous[idx].Data.Get()
			sizes[idx] = previous[idx].Size
		}

		_, err := agent.Extend(instance, "probe", size)

		require.NoError(t, err)
		arenas := unsafe.Slice(attached.Arenas.Get(), attached.ArenaCount)
		require.Len(t, arenas, len(previous)+1)
		for idx := range addresses {
			require.Same(t, addresses[idx], arenas[idx].Data.Get())
			require.Equal(t, sizes[idx], arenas[idx].Size)
		}
	}
	// The two added arenas take 96 bytes; the table grows from 16 to a
	// 64-byte block, so the shared pool supplies another 48 bytes.
	require.Equal(t, poolFree-144, zoneFree(instance))
	var blocks []unsafe.Pointer
	for range 13 {
		block := shmalloc.ContextAlloc(&attached.MemoryContext, 8)
		require.NotNil(t, block)
		blocks = append(blocks, block)
	}
	require.Nil(t, shmalloc.ContextAlloc(&attached.MemoryContext, 8))
	for _, block := range blocks {
		shmalloc.ContextFree(&attached.MemoryContext, block, 8)
	}
	replacement := attach(t, instance, "probe", 8).Agent
	require.Nil(t, replacement.Prev.Get())
	require.Equal(t, poolFree, zoneFree(instance))
}

// Test_Extend_RefusalsPreserveArenas verifies that rejected growth leaves
// both the agent's capacity and the control-plane pool unchanged.
func Test_Extend_RefusalsPreserveArenas(t *testing.T) {
	cases := []struct {
		name     string
		agent    string
		size     uint64
		prepare  func(*zone.Instance, *layout.Agent)
		borrowed bool
		want     error
	}{
		{name: "missing agent", agent: "missing", size: 8, want: agent.ErrNotFound},
		{name: "padding overflow", agent: "probe", size: math.MaxUint64, want: agent.ErrInvalidArgument},
		{name: "unrepresentable table allocation", agent: "probe", size: math.MaxUint64 - uint64(datasize.MB) - 7, want: shmalloc.ErrNoMemory},
		{name: "controlplane backed agent", agent: "probe", borrowed: true, size: 8, want: agent.ErrFailedPrecondition},
		{name: "controlplane backed zero extension", agent: "probe", borrowed: true, size: 0, want: agent.ErrFailedPrecondition},
		{name: "limit overflow", agent: "probe", size: 8, want: agent.ErrInvalidArgument,
			prepare: func(instance *zone.Instance, attached *layout.Agent) {
				atomic.StoreUint64(&attached.MemoryLimit, math.MaxUint64-7)
			},
		},
		{name: "instance is not ready", agent: "probe", size: 8, want: zone.ErrNotReady,
			prepare: func(instance *zone.Instance, attached *layout.Agent) {
				atomic.StoreUint64(&instance.Dp.ReadyMagic, 0)
			},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			instance := newDataplane(t, 0).Instance()
			attached := attach(t, instance, "probe", datasize.MB).Agent
			defer atomic.StoreUint64(&attached.MemoryLimit, uint64(datasize.MB))
			defer atomic.StoreUint64(&instance.Dp.ReadyMagic, layout.DpConfigReadyMagic)
			if tc.prepare != nil {
				tc.prepare(instance, attached)
			}
			if tc.borrowed {
				attached.MemoryContext.BlockAllocator.Set(&instance.Cp.BlockAllocator)
				defer attached.MemoryContext.BlockAllocator.Set(&attached.BlockAllocator)
			}
			table := attached.Arenas.Get()
			count := attached.ArenaCount
			limit := atomic.LoadUint64(&attached.MemoryLimit)
			free := shmalloc.FreeSize(&attached.BlockAllocator)
			poolFree := zoneFree(instance)

			_, err := agent.Extend(instance, tc.agent, tc.size)

			require.ErrorIs(t, err, tc.want)
			require.Same(t, table, attached.Arenas.Get())
			require.Equal(t, count, attached.ArenaCount)
			require.Equal(t, limit, atomic.LoadUint64(&attached.MemoryLimit))
			require.Equal(t, free, shmalloc.FreeSize(&attached.BlockAllocator))
			require.Equal(t, poolFree, zoneFree(instance))
		})
	}
}

// Test_Extend_RollsBackPartialAllocation verifies that failure at each
// reservation stage returns all new blocks and permits a later retry.
func Test_Extend_RollsBackPartialAllocation(t *testing.T) {
	const added = shmalloc.MaxSize + 8
	tableSize := 3 * unsafe.Sizeof(layout.AgentArena{})
	cases := []struct {
		name string
		kept []uintptr
	}{
		{name: "arena table refused"},
		{name: "first arena refused", kept: []uintptr{tableSize}},
		{name: "later arena refused", kept: []uintptr{tableSize, shmalloc.MaxSize}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			instance := newDataplane(t, 96*datasize.MB).Instance()
			attached := attach(t, instance, "probe", datasize.MB).Agent
			table := attached.Arenas.Get()
			count := attached.ArenaCount
			limit := attached.MemoryLimit
			free := shmalloc.FreeSize(&attached.BlockAllocator)
			func() {
				restore := nativetest.LeaveOnly(t, &instance.Cp.BlockAllocator, tc.kept...)
				defer restore()
				poolFree := zoneFree(instance)

				_, err := agent.Extend(instance, "probe", added)

				require.ErrorIs(t, err, shmalloc.ErrNoMemory)
				require.Equal(t, poolFree, zoneFree(instance))
				require.Same(t, table, attached.Arenas.Get())
				require.Equal(t, count, attached.ArenaCount)
				require.Equal(t, limit, attached.MemoryLimit)
				require.Equal(t, free, shmalloc.FreeSize(&attached.BlockAllocator))
			}()
			block := shmalloc.ContextAlloc(&attached.MemoryContext, 256)
			require.NotNil(t, block)
			shmalloc.ContextFree(&attached.MemoryContext, block, 256)
			grown, err := agent.Extend(instance, "probe", added)
			require.NoError(t, err)
			require.Equal(t, limit+added, grown)
		})
	}
}

// Test_Extend_TargetsLatestAttachmentAndSweeps verifies that growth targets
// the current attachment and every completed lookup sweeps reclaimable ones.
func Test_Extend_TargetsLatestAttachmentAndSweeps(t *testing.T) {
	cases := []struct {
		name  string
		agent string
		size  uint64
		want  error
	}{
		{name: "successful extension", agent: "probe", size: 8},
		{name: "zero extension", agent: "probe"},
		{name: "failed extension", agent: "probe", size: math.MaxUint64, want: agent.ErrInvalidArgument},
		{name: "missing agent", agent: "missing", size: 8, want: agent.ErrNotFound},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			instance := newDataplane(t, 0).Instance()
			oldest, current, _ := supersededChain(t, instance, "probe", datasize.MB)
			retired, other, held := supersededChain(t, instance, "other", datasize.MB)
			atomic.StoreUint64(&retired.LoadedEntityCount, 0)
			poolFree := zoneFree(instance)

			limit, err := agent.Extend(instance, tc.agent, tc.size)

			require.ErrorIs(t, err, tc.want)
			require.Nil(t, other.Prev.Get())
			require.Same(t, oldest, current.Prev.Get())
			require.Equal(t, uint64(datasize.MB), oldest.MemoryLimit)
			if tc.want == nil {
				require.Equal(t, uint64(datasize.MB)+tc.size, limit)
				require.Equal(t, limit, current.MemoryLimit)
			} else {
				require.Equal(t, uint64(datasize.MB), current.MemoryLimit)
			}
			if tc.size == 0 || tc.want != nil {
				require.Equal(t, poolFree+held, zoneFree(instance))
			}
		})
	}
}

// Test_Extend_ConcurrentReplacementAndReaders verifies that every growth
// reaches one retained attachment while replacements and snapshots race it.
func Test_Extend_ConcurrentReplacementAndReaders(t *testing.T) {
	instance := newDataplane(t, 0).Instance()
	const repetitions = 128
	const initial = 4096
	first := attach(t, instance, "probe", initial).Agent
	atomic.StoreUint64(&first.LoadedEntityCount, 1)
	var stop atomic.Bool
	var extensions, racedReads, racedReplacements atomic.Int64
	ready := make(chan struct{}, 4)
	start := make(chan struct{})
	growing := make(chan struct{})
	read := make(chan struct{})
	replaced := make(chan struct{})
	var finished atomic.Int64
	group, ctx := errgroup.WithContext(t.Context())
	group.Go(func() error {
		ready <- struct{}{}
		<-start
		select {
		case <-growing:
		case <-ctx.Done():
			return ctx.Err()
		}
		for range repetitions {
			during := extensions.Load() > 0
			attached, err := agent.Attach(instance, "probe", initial)
			if err != nil {
				return err
			}
			atomic.StoreUint64(&attached.Agent.LoadedEntityCount, 1)
			if during && extensions.Load() < 2*repetitions {
				if racedReplacements.Add(1) == 1 {
					close(replaced)
				}
			}
			runtime.Gosched()
		}
		return nil
	})
	group.Go(func() error {
		ready <- struct{}{}
		<-start
		select {
		case <-growing:
		case <-ctx.Done():
			return ctx.Err()
		}
		for !stop.Load() {
			if err := ctx.Err(); err != nil {
				return err
			}
			during := extensions.Load() > 0
			agents := instance.Agents()
			if len(agents) != 1 || agents[0].Name != "probe" || len(agents[0].Instances) == 0 {
				return fmt.Errorf("agent listing lost probe or its attachments: %v", agents)
			}
			for _, attachment := range agents[0].Instances {
				if attachment.MemoryLimit < initial || attachment.FreeBytes != attachment.MemoryLimit {
					return fmt.Errorf("agent listing lost capacity: %v", attachment)
				}
			}
			snapshots := instance.AgentMemory()
			if len(snapshots) != 1 || snapshots[0].Name != "probe" || len(snapshots[0].Instances) == 0 {
				return fmt.Errorf("memory snapshot lost probe or its attachments: %v", snapshots)
			}
			for _, attachment := range snapshots[0].Instances {
				if attachment.MemoryLimit < initial || attachment.FreeBytes != attachment.MemoryLimit || attachment.FreeBytes != attachment.Allocator.FreeBytes {
					return fmt.Errorf("memory snapshot lost capacity: %v", attachment)
				}
				var free uint64
				for _, pool := range attachment.Allocator.Pools {
					free += pool.FreeBlocks * pool.BlockSizeBytes
				}
				if free != attachment.FreeBytes {
					return fmt.Errorf("allocator classes total %d, expected %d", free, attachment.FreeBytes)
				}
			}
			if during && extensions.Load() < 2*repetitions {
				if racedReads.Add(1) == 1 {
					close(read)
				}
			}
			runtime.Gosched()
		}
		return nil
	})
	for range 2 {
		group.Go(func() error {
			defer func() {
				if finished.Add(1) == 2 {
					stop.Store(true)
				}
			}()
			ready <- struct{}{}
			<-start
			for idx := range repetitions {
				if _, err := agent.Extend(instance, "probe", 9); err != nil {
					return err
				}
				if extensions.Add(1) == 1 {
					close(growing)
				}
				if idx == 0 {
					for _, observed := range []<-chan struct{}{read, replaced} {
						select {
						case <-observed:
						case <-ctx.Done():
							return ctx.Err()
						}
					}
				}
				runtime.Gosched()
			}
			return nil
		})
	}
	for range 4 {
		<-ready
	}
	close(start)
	require.NoError(t, group.Wait())
	require.Positive(t, racedReads.Load(), "a snapshot completed during the extension workload")
	require.Positive(t, racedReplacements.Load(), "an attachment completed during the extension workload")
	var total uint64
	var count int
	for attached := registered(instance, "probe"); attached != nil; attached = attached.Prev.Get() {
		total += atomic.LoadUint64(&attached.MemoryLimit)
		count++
	}
	require.Equal(t, repetitions+1, count)
	require.Equal(t, uint64((repetitions+1)*initial+2*repetitions*16), total)
}
