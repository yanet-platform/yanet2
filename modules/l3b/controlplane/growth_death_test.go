//go:build l3b_death && linux && (amd64 || arm64)

package l3b_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

const deathVS = "growth-death"

// Test_GrowthDeathChild runs only in the re-executed test binary.
func Test_GrowthDeathChild(t *testing.T) {
	role := os.Getenv("L3B_DEATH_ROLE")
	if role == "" {
		t.Skip("subprocess only")
	}
	require.Contains(t, []string{"owner", "late", "successor"}, role)
	cut := os.Getenv("L3B_DEATH_CUT")
	path := os.Getenv("L3B_DEATH_STORAGE")
	storage, err := zone.Attach(path)
	require.NoError(t, err)
	defer storage.Close()
	instance := storage.Instances[0]
	if role == "owner" {
		l3b.GrowthDeathPoint = func(point string) {
			if point == cut {
				// Write the witness before terminating this child without defers.
				if _, err := fmt.Fprintln(os.Stdout, "CUT", point); err != nil {
					os.Exit(90)
				}
				_ = syscall.Kill(os.Getpid(), syscall.SIGKILL)
				os.Exit(91)
			}
		}
	}
	fmt.Println("attaching", role)
	checks := 0
	owner, err := agent.AttachChecked(instance, "l3b", 16<<20, func(generation *zone.Generation) error {
		checks++
		fmt.Println("pinned", role)
		if role == "late" {
			// Preflight has passed. Only now let the owner acquire locks and die.
			require.Equal(t, 1, checks)
			growthProcess(t, path, cut, "owner")
			require.Same(t, generation.Gen, instance.Cp.CpConfigGen.Load())
			fmt.Println("verified death after preflight", cut)
		}
		return nil
	})
	if role != "owner" && cut != "settled" {
		require.ErrorIs(t, err, syscall.EBUSY)
		require.Nil(t, owner)
		if role == "late" {
			require.Equal(t, 1, checks)
		} else {
			require.Zero(t, checks)
		}
		fmt.Println("refused before registration")
		return
	}
	require.NoError(t, err)
	fmt.Println("registered", role)
	publisher := l3b.NewModulePublisher(owner, cpconfig.WithDelivery(func(*layout.DpConfig, *layout.CpConfigGen) {
		t.Fatal("unexpected publication in the child")
	}))
	if role == "owner" {
		switch cut {
		case "stale", "unlinked", "claimed", "freed", "before-live", "after-live":
			require.NoError(t, publisher.ReclaimSessions(t.Context()))
		case "settled":
			l3b.GrowthDeathPoint("settled")
		}
		t.Fatalf("owner did not reach %s", cut)
	}
	read, err := publisher.GetVirtualService(t.Context(), &pb.GetVirtualServiceRequest{Name: deathVS})
	require.NoError(t, err)
	page := read.GetPage()
	_, slots, _, err := pb.DecodeVirtualServiceExport(page.GetChunk())
	require.NoError(t, err)
	require.EqualValues(t, 128, slots)
	fmt.Printf("READ %x %x\n", page.GetAccepted().GetIncarnation(), sha256.Sum256(page.GetChunk()))
}

// Keep all potentially blocking control-plane calls in a bounded child.
func growthProcess(t *testing.T, path, cut, role string) string {
	t.Helper()
	bin, err := os.Executable()
	require.NoError(t, err)
	limit := 5 * time.Second
	if role == "late" {
		limit = 10 * time.Second // Includes the nested owner watchdog.
	}
	ctx, cancel := context.WithTimeout(t.Context(), limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, bin, "-test.run=^Test_GrowthDeathChild$", "-test.count=1")
	cmd.Env = append(os.Environ(), "L3B_DEATH_STORAGE="+path, "L3B_DEATH_CUT="+cut, "L3B_DEATH_ROLE="+role)
	cmd.WaitDelay = time.Second
	out, err := cmd.CombinedOutput()
	require.NoError(t, ctx.Err(), "%s stalled at %s: %s", role, cut, out)
	if role == "owner" {
		var exit *exec.ExitError
		require.ErrorAs(t, err, &exit, "%s", out)
		require.Equal(t, syscall.SIGKILL, exit.Sys().(syscall.WaitStatus).Signal(), "%s", out)
		require.Contains(t, string(out), "CUT "+cut+"\n")
		fmt.Println("killed owner", cmd.Process.Pid)
	} else {
		require.NoError(t, err, "%s", out)
	}
	return string(out)
}

// Test_ModulePublisher_GrowthOwnerDeath uses fresh storage for every cut.
// The settled control also kills the child, but only after it drops its locks.
func Test_ModulePublisher_GrowthOwnerDeath(t *testing.T) {
	for _, cut := range []string{"settled", "head", "first-request", "stale", "unlinked", "claimed", "freed", "before-live", "after-live"} {
		t.Run(cut, func(t *testing.T) {
			dir := t.TempDir()
			t.Setenv(nativetest.KeepEnv, dir)
			dp := nativeDataplaneWorkers(t, 2)
			files, err := os.ReadDir(dir)
			require.NoError(t, err)
			require.Len(t, files, 1)
			path := filepath.Join(dir, files[0].Name())
			instance := dp.Instance()
			delivery := cpconfig.WithDelivery(dp.Deliver)
			require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
			owner, err := agent.Attach(instance, "l3b", 16<<20)
			require.NoError(t, err)
			publisher := l3b.NewModulePublisher(owner, delivery)
			ctx := t.Context()
			permit := func(kind pb.Kind) []byte {
				t.Helper()
				grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: deathVS})
				require.NoError(t, err)
				return grant.Permit
			}
			parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{Name: deathVS, Permit: permit(pb.Kind_KIND_SERVICE)})
			require.NoError(t, err)
			fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
			service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
			require.NoError(t, err)
			service.Name = deathVS
			service.Parent = &pb.ObjectRef{Name: deathVS, Incarnation: parent.Accepted.Incarnation}
			service.MaxSessionSlots = new(uint32(1024))
			created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
				Vs:                  service,
				Permit:              permit(pb.Kind_KIND_VIRTUAL_SERVICE),
				InitialSessionSlots: new(uint32(64)),
			})
			require.NoError(t, err)
			old, err := instance.Pin()
			require.NoError(t, err)
			_, err = publisher.ResizeVirtualServiceSessions(ctx, &pb.ResizeVirtualServiceSessionsRequest{
				Name:          deathVS,
				ExpectedToken: created.Accepted.Token,
				NewSlots:      new(uint32(128)),
			})
			require.NoError(t, err)
			read, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: deathVS})
			require.NoError(t, err)
			want := fmt.Sprintf("READ %x %x\n", created.Accepted.Incarnation, sha256.Sum256(read.GetPage().GetChunk()))
			first, err := instance.Pin()
			require.NoError(t, err)
			second, err := instance.Pin()
			require.NoError(t, err)
			require.Same(t, first.Gen, second.Gen)
			var table *layout.L3bSessionTableObject
			for _, entry := range first.Objects() {
				if entry.Type == objectshm.SessionTableObjectType {
					table = (*layout.L3bSessionTableObject)(unsafe.Pointer(first.LookupObject(entry.Type, entry.Name)))
				}
			}
			require.NotNil(t, table)
			front := table.Table.Head.Load()
			back := front.Next.Load()
			require.NotNil(t, back)
			require.EqualValues(t, 64, back.IndexSize)
			switch cut {
			case "settled", "head", "first-request":
				// Construct the published-but-unswitched state with workers idle.
				table.Table.Head.Store(back)
				for idx := range 2 {
					require.NoError(t, dp.BeginRound(idx))
				}
			case "claimed", "freed", "before-live", "after-live":
				require.NoError(t, publisher.ReclaimSessions(ctx))
				require.Same(t, back, table.Table.Stale.Load())
				old.Release()
				first.Release()
				second.Release()
				require.EqualValues(t, 1, atomic.LoadUint64(&table.CpObject.Entity.ConfigItem.Refcnt))
			}
			published := instance.Cp.CpConfigGen.Load()
			// No pin cleanup or graceful helper shutdown on a poisoned zone.
			dp.Abandon()
			var lateOutput string
			if cut == "settled" {
				growthProcess(t, path, cut, "owner")
			} else {
				lateOutput = growthProcess(t, path, cut, "late")
				require.Contains(t, lateOutput, "verified death after preflight "+cut+"\n")
				require.Contains(t, lateOutput, "refused before registration")
			}
			require.Same(t, published, instance.Cp.CpConfigGen.Load())
			require.Same(t, front, table.Table.Head.Load())
			workers := unsafe.Slice(instance.Dp.Workers.Get(), 2)
			fences := func() [2]uint32 {
				return [2]uint32{atomic.LoadUint32(&workers[0].Get().GrowthFence), atomic.LoadUint32(&workers[1].Get().GrowthFence)}
			}
			t.Logf("%s: agent=%d generation=%d config=%d fences=%v", cut,
				atomic.LoadUint32(&instance.Cp.AgentLock.Locked), atomic.LoadUint32(&instance.Cp.GenLock.Locked),
				atomic.LoadInt32(&instance.Cp.ConfigLock), fences())
			// The helper and both children have exited, so inspect the abandoned registry directly.
			registered := func() *layout.Agent {
				registry := instance.Cp.AgentRegistry.Get()
				slots := registry.Agents(int(registry.Count))
				for idx := range slots {
					current := slots[idx].Get()
					if current != nil && shm.Equal(current.Name[:], "l3b") {
						return current
					}
				}
				return nil
			}
			previous := registered()
			require.NotNil(t, previous)
			phase := atomic.LoadUint32(&table.Retirement)
			switch cut {
			case "settled":
				require.Equal(t, [2]uint32{1, 1}, fences())
			case "head":
				require.Equal(t, [2]uint32{2, 2}, fences())
			case "first-request":
				require.Equal(t, [2]uint32{1, 2}, fences())
			case "stale":
				require.Equal(t, objectshm.LayerUnlinking, phase)
				require.Same(t, back, table.Table.Stale.Load())
				require.Same(t, back, front.Next.Load())
			case "unlinked":
				require.Equal(t, objectshm.LayerUnlinking, phase)
				require.Same(t, back, table.Table.Stale.Load())
				require.Nil(t, front.Next.Load())
			case "claimed", "freed":
				// Compare addresses only. The block may already be on a free list.
				require.True(t, table.Table.Stale.Load() == back)
				require.Equal(t, objectshm.LayerFreeing, phase)
				require.Nil(t, front.Next.Load())
			case "before-live", "after-live":
				require.Nil(t, table.Table.Stale.Load())
				require.Nil(t, front.Next.Load())
				if cut == "before-live" {
					require.Equal(t, objectshm.LayerFreeing, phase)
				} else {
					require.Equal(t, objectshm.LayerLive, phase)
				}
			}
			if cut == "head" || cut == "first-request" {
				done := make(chan error, 1)
				go func() {
					if err := dp.BeginRound(0); err != nil {
						done <- err
						return
					}
					done <- dp.BeginRound(1)
				}()
				select {
				case err := <-done:
					require.NoError(t, err)
				case <-time.After(2 * time.Second):
					t.Fatal("surviving workers stalled")
				}
				if cut == "head" {
					require.Equal(t, [2]uint32{2, 2}, fences())
				} else {
					require.Equal(t, [2]uint32{0, 2}, fences())
				}
			}
			locks := func() [3]uint32 {
				return [3]uint32{uint32(atomic.LoadInt32(&instance.Cp.ConfigLock)), atomic.LoadUint32(&instance.Cp.AgentLock.Locked), atomic.LoadUint32(&instance.Cp.GenLock.Locked)}
			}
			before := locks()
			stale := table.Table.Stale.Load()
			allocations := instance.Cp.MemoryContext.BallocCount
			out := growthProcess(t, path, cut, "successor")
			require.Same(t, published, instance.Cp.CpConfigGen.Load())
			require.Same(t, front, table.Table.Head.Load())
			if cut != "settled" {
				require.Contains(t, out, "refused before registration")
				require.NotContains(t, out, "pinned successor")
				require.NotEqual(t, [3]uint32{}, before)
				require.Same(t, previous, registered())
				require.Contains(t, lateOutput, fmt.Sprintln("killed owner", previous.Pid))
				require.Equal(t, before, locks())
				require.Equal(t, allocations, instance.Cp.MemoryContext.BallocCount)
				require.Equal(t, phase, atomic.LoadUint32(&table.Retirement))
				require.True(t, stale == table.Table.Stale.Load())
				return
			}
			require.Contains(t, out, want)
			require.Equal(t, [2]uint32{1, 1}, fences())
			require.Same(t, back, front.Next.Load())
			require.Nil(t, table.Table.Stale.Load())
		})
	}
}
