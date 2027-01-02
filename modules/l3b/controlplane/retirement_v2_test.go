package l3b_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_ModulePublisher_GrowSessions verifies that physical occupancy triggers
// one CAS update and that a detached layer still consumes the second slot.
func Test_ModulePublisher_GrowSessions(t *testing.T) {
	ctx := t.Context()
	module := growthModule(t, 16*datasize.MB)
	publisher := module.Publisher()
	service := identityFixture()
	service.MaxSessionSlots = new(uint32(256))
	service.SourceBaseIpv4 = []byte{198, 51, 100, 1}
	for idx := range 32 {
		service.Reals.Members = append(service.Reals.Members, &pb.RealT{
			Key: &pb.RealKeyT{DestinationAddress: []byte{10, 0, 0, byte(idx + 1)}},
		})
	}
	assignReals(service)
	created := growthService(t, publisher, service, 64)
	read := func() *pb.SnapshotPageT {
		t.Helper()
		response, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: service.Name})
		require.NoError(t, err)
		return response.Page
	}
	first := read()
	require.NotEmpty(t, first.NextCursor)
	instance := module.NativeAgent().Instance
	pin, err := instance.Pin()
	require.NoError(t, err)
	defer pin.Release()
	table := growthTable(t, pin, service.Name)
	old := table.Table.Head.Load()
	for _, occupied := range []uint32{47, 65} {
		atomic.StoreUint32(&old.KeyCursor, occupied)
		require.NoError(t, publisher.GrowSessions(ctx))
		require.Same(t, old, table.Table.Head.Load())
		require.Equal(t, created.Token, read().Accepted.Token)
	}
	atomic.StoreUint32(&old.KeyCursor, 48)
	atomic.StoreUint32(&table.Retirement, objectshm.LayerUnlinking)
	require.NoError(t, publisher.GrowSessions(ctx))
	require.Equal(t, created.Token, read().Accepted.Token)
	atomic.StoreUint32(&table.Retirement, objectshm.LayerLive)
	require.NoError(t, publisher.ReclaimSessions(ctx))
	require.Same(t, old, table.Table.Head.Load())
	require.NoError(t, publisher.GrowSessions(ctx))
	front := table.Table.Head.Load()
	require.EqualValues(t, 128, front.IndexSize)
	require.Same(t, old, front.Next.Load())
	grown := read().Accepted
	require.Equal(t, created.Incarnation, grown.Incarnation)
	require.NotEqual(t, created.Token, grown.Token)
	_, err = publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: service.Name, Cursor: first.NextCursor})
	require.Equal(t, codes.Aborted, status.Code(err))

	replace := &pb.UpdateVirtualServiceRequestT{Vs: service, ExpectedToken: created.Token}
	_, err = publisher.UpdateVirtualService(ctx, replace)
	require.Equal(t, codes.Aborted, status.Code(err))
	service.Metadata = "replacement"
	service.MaxSessionSlots = new(uint32(64))
	_, err = publisher.UpdateVirtualService(ctx, replace)
	require.Equal(t, codes.Aborted, status.Code(err))
	replace.ExpectedToken = grown.Token
	_, err = publisher.UpdateVirtualService(ctx, replace)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	service.MaxSessionSlots = new(uint32(256))
	replaced, err := publisher.UpdateVirtualService(ctx, replace)
	require.NoError(t, err)
	atomic.StoreUint32(&front.KeyCursor, 96)
	require.NoError(t, publisher.GrowSessions(ctx))
	require.Same(t, old, front.Next.Load())
	require.Equal(t, replaced.Accepted.Token, read().Accepted.Token)
	blockCleanup := func() {
		t.Helper()
		lock := shm.LockPid(&instance.Cp.ConfigLock, int32(os.Getpid()))
		defer lock.Unlock()
		wait, cancel := context.WithTimeout(ctx, time.Second)
		defer cancel()
		require.Error(t, publisher.ReclaimSessions(wait))
		require.NoError(t, wait.Err())
	}
	blockCleanup()
	require.Same(t, old, front.Next.Load())
	synctest.Test(t, func(t *testing.T) {
		lock := &instance.Cp.GenLock.Locked
		shm.LockSpin(lock)
		done := make(chan error, 1)
		go func() {
			_, err := publisher.PrepareCreate(t.Context(), &pb.PrepareCreateRequestT{
				Kind: new(pb.KindModuleConfig), Name: "busy", ResolveIncarnation: make([]byte, 32),
			})
			done <- err
		}()
		synctest.Wait()
		time.AfterFunc(2*time.Millisecond, func() { shm.UnlockSpin(lock) })
		err := publisher.ReclaimSessions(t.Context())
		require.NoError(t, <-done)
		require.NoError(t, err)
	})
	require.Nil(t, front.Next.Load())
	require.Same(t, old, table.Table.Stale.Load())
	require.NoError(t, publisher.GrowSessions(ctx))
	require.Equal(t, replaced.Accepted.Token, read().Accepted.Token)
	require.Same(t, front, table.Table.Head.Load())
	pin.Release()
	current, err := instance.Pin()
	require.NoError(t, err)
	defer current.Release()
	table = growthTable(t, current, service.Name)
	blockCleanup()
	require.Same(t, old, table.Table.Stale.Load())
	require.NoError(t, publisher.ReclaimSessions(ctx))
	require.NoError(t, publisher.GrowSessions(ctx))
	state, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequestT{Name: service.Name})
	require.NoError(t, err)
	require.EqualValues(t, 256, state.Page.VsState.FrontSlots)
	require.EqualValues(t, 128, pb.Value(state.Page.VsState.BackSlots))
}

// Test_ModulePublisher_GrowthPeak verifies that a front that fits alone
// cannot displace the current layer to make room for itself.
func Test_ModulePublisher_GrowthPeak(t *testing.T) {
	ctx := t.Context()
	module := growthModule(t, 2*datasize.MB)
	owner := module.NativeAgent()
	publisher := module.Publisher()
	probe, err := objectshm.NewSessionTable(owner, "probe", 1, 8192, 512)
	require.NoError(t, err)
	require.NoError(t, probe.Free())
	service := identityFixture()
	service.MaxSessionSlots = new(uint32(8192))
	growthService(t, publisher, service, 4096)
	pin, err := owner.Instance.Pin()
	require.NoError(t, err)
	defer pin.Release()
	table := growthTable(t, pin, service.Name)
	old := table.Table.Head.Load()
	atomic.StoreUint32(&old.KeyCursor, 4096)
	request := &pb.GetVirtualServiceRequestT{Name: service.Name}
	before, err := publisher.GetVirtualService(ctx, request)
	require.NoError(t, err)
	free := owner.FreeSize()
	err = publisher.GrowSessions(ctx)
	require.Equal(t, codes.ResourceExhausted, status.Code(err))
	require.ErrorContains(t, err, service.Name)
	require.ErrorContains(t, err, "8192")
	require.Equal(t, free, owner.FreeSize())
	after, err := publisher.GetVirtualService(ctx, request)
	require.NoError(t, err)
	require.Equal(t, before, after)
	require.Same(t, old, table.Table.Head.Load())
	require.Nil(t, old.Next.Load())
	_, err = agent.Extend(owner.Instance, "l3b", 2<<20)
	require.NoError(t, err)
	require.NoError(t, publisher.GrowSessions(ctx))
	require.EqualValues(t, 8192, table.Table.Head.Load().IndexSize)
	require.Same(t, old, table.Table.Head.Load().Next.Load())
}

// Test_ModulePublisher_GrowthIsolation verifies that one rejected update
// does not block a peer, and only eligible services reach publication.
func Test_ModulePublisher_GrowthIsolation(t *testing.T) {
	ctx := t.Context()
	var refuse bool
	module := growthModule(t, 16*datasize.MB, cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
		if refuse {
			refuse = false
			return zone.ErrNotReady
		}
		return nil
	}))
	publisher := module.Publisher()
	tokens := map[string][]byte{}
	var capped *pb.VirtualServiceT
	for idx, name := range []string{"capped", "first", "retiring", "second"} {
		service := identityFixture()
		service.Name, service.Key.Port = name, new(uint32(80+idx))
		if name == "capped" {
			capped = service
			service.Scheduler = new(pb.SchedulerWlc)
			service.MaxSessionSlots = new(uint32(64))
		}
		version := growthService(t, publisher, service, 64)
		if name == "retiring" {
			retired, err := publisher.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequestT{Name: name, ExpectedToken: version.Token})
			require.NoError(t, err)
			version = retired.Accepted
		}
		tokens[name] = version.Token
	}
	instance := module.NativeAgent().Instance
	pin, err := instance.Pin()
	require.NoError(t, err)
	defer pin.Release()
	for name := range tokens {
		atomic.StoreUint32(&growthTable(t, pin, name).Table.Head.Load().KeyCursor, 48)
	}
	free := module.NativeAgent().FreeSize()
	lock := shm.LockPid(&instance.Cp.ConfigLock, int32(os.Getpid()))
	defer lock.Unlock()
	wait, cancel := context.WithTimeout(ctx, 2*time.Second)
	defer cancel()
	for range 3 {
		require.Equal(t, codes.DeadlineExceeded, status.Code(publisher.GrowSessions(wait)))
		require.NoError(t, wait.Err())
		require.Equal(t, free, module.NativeAgent().FreeSize())
	}
	// Neither WLC nor a manual no-op should inherit a pending rollback.
	sample, stop := context.WithTimeout(ctx, time.Second)
	defer stop()
	require.Error(t, publisher.RecomputeWLC(sample))
	require.NoError(t, sample.Err())
	manual, finish := context.WithTimeout(ctx, time.Second)
	defer finish()
	result, err := publisher.ResizeVirtualServiceSessions(manual, &pb.ResizeVirtualServiceSessionsRequestT{
		Name: "first", ExpectedToken: tokens["first"], NewSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	require.NoError(t, manual.Err())
	require.Equal(t, tokens["first"], result.Accepted.Token)
	lock.Unlock()
	require.NoError(t, publisher.ReclaimSessions(ctx))
	require.Equal(t, free, module.NativeAgent().FreeSize())
	refuse = true
	require.Equal(t, codes.Unavailable, status.Code(publisher.GrowSessions(ctx)))
	for name, token := range tokens {
		current, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: name})
		require.NoError(t, err)
		front := growthTable(t, pin, name).Table.Head.Load()
		if name == "first" {
			require.EqualValues(t, 128, front.IndexSize)
			require.NotEqual(t, token, current.Page.Accepted.Token)
		} else {
			require.EqualValues(t, 64, front.IndexSize, name)
			require.Equal(t, token, current.Page.Accepted.Token, name)
		}
	}
	capped.MaxSessionSlots = new(uint32(128))
	_, err = publisher.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequestT{Vs: capped, ExpectedToken: tokens[capped.Name]})
	require.NoError(t, err)
	broken := growthTable(t, pin, "first").Table.Head.Load()
	workers := broken.WorkerCount
	broken.WorkerCount = 0
	err = publisher.GrowSessions(ctx)
	broken.WorkerCount = workers
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.EqualValues(t, 128, growthTable(t, pin, "second").Table.Head.Load().IndexSize)
	require.EqualValues(t, 128, growthTable(t, pin, "capped").Table.Head.Load().IndexSize)

	back := broken.Next.Load()
	require.NotNil(t, back)
	workers = back.WorkerCount
	back.WorkerCount = 0
	err = publisher.ReclaimSessions(ctx)
	back.WorkerCount = workers
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Same(t, back, broken.Next.Load())
	require.Nil(t, growthTable(t, pin, "second").Table.Head.Load().Next.Load())
	require.Nil(t, growthTable(t, pin, "capped").Table.Head.Load().Next.Load())
	synctest.Test(t, func(t *testing.T) {
		lock := shm.LockPid(&instance.Cp.ConfigLock, int32(os.Getpid()))
		defer lock.Unlock()
		start := time.Now()
		require.Equal(t, codes.DeadlineExceeded, status.Code(publisher.ReclaimSessions(t.Context())))
		require.Less(t, time.Since(start), 150*time.Millisecond)
	})
}

// Test_ModulePublisher_GrowthConflict verifies that queued writes invalidate
// decisions already observed for later services in the pass.
func Test_ModulePublisher_GrowthConflict(t *testing.T) {
	var beforeCommit func(old, next *zone.Generation)
	module := growthModule(t, 16*datasize.MB, cpconfig.WithGenerationCheck(func(old, next *layout.CpConfigGen) error {
		if beforeCommit != nil {
			beforeCommit(&zone.Generation{Gen: old}, &zone.Generation{Gen: next})
		}
		return nil
	}))
	publisher := module.Publisher()
	services := map[string]*pb.VirtualServiceT{}
	tokens := map[string][]byte{}
	for idx, name := range []string{"first", "manual", "replace", "retire", "stage1", "stage2", "stage3", "stage4", "successor", "tail"} {
		service := identityFixture()
		service.Name, service.Key.Port = name, new(uint32(80+idx))
		services[name] = service
		tokens[name] = growthService(t, publisher, service, 64).Token
	}
	pin, err := module.NativeAgent().Instance.Pin()
	require.NoError(t, err)
	defer pin.Release()
	for name := range tokens {
		atomic.StoreUint32(&growthTable(t, pin, name).Table.Head.Load().KeyCursor, 48)
	}
	services["replace"].Metadata = "new"
	var successor *pb.CreateVirtualServiceResponseT
	var previous []byte
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		var writes errgroup.Group
		beforeCommit = func(_, _ *zone.Generation) {
			// Let each step of recreation queue for the writer before the
			// next growth. The fourth stage must see the new table.
			stage := 1
			beforeCommit = func(old, next *zone.Generation) {
				key := fmt.Sprintf("vs-%x", sha256.Sum256(fmt.Appendf(nil, "stage%d", stage)))
				if old.LookupObject(objectshm.VirtualServiceObjectType, key) == next.LookupObject(objectshm.VirtualServiceObjectType, key) {
					return
				}
				if stage == 4 {
					require.NotSame(t, growthTable(t, pin, "successor"), growthTable(t, old, "successor"))
				}
				stage++
				synctest.Wait()
			}
			require.Equal(t, codes.Unavailable, status.Code(publisher.GrowSessions(ctx)))
			writes.Go(func() error {
				_, err := publisher.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequestT{Vs: services["replace"], ExpectedToken: tokens["replace"]})
				return err
			})
			writes.Go(func() error {
				_, err := publisher.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequestT{Name: "retire", ExpectedToken: tokens["retire"]})
				return err
			})
			writes.Go(func() error {
				_, err := publisher.ResizeVirtualServiceSessions(ctx, &pb.ResizeVirtualServiceSessionsRequestT{
					Name: "manual", ExpectedToken: tokens["manual"], NewSlots: new(uint32(256)),
				})
				return err
			})
			writes.Go(func() error {
				retired, err := publisher.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequestT{Name: "successor", ExpectedToken: tokens["successor"]})
				if err != nil {
					return err
				}
				previous = retired.Accepted.Incarnation
				_, err = publisher.DeleteVirtualService(ctx, &pb.DeleteVirtualServiceRequestT{Name: "successor", ExpectedToken: retired.Accepted.Token})
				if err != nil {
					return err
				}
				grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(pb.KindVirtualService), Name: "successor"})
				if err != nil {
					return err
				}
				successor, err = publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequestT{
					Vs: services["successor"], Permit: grant.Permit, InitialSessionSlots: new(uint32(64)),
				})
				return err
			})
			synctest.Wait()
		}
		err := publisher.GrowSessions(ctx)
		require.NoError(t, writes.Wait())
		require.Equal(t, codes.Aborted, status.Code(err))
		beforeCommit = nil
	})
	require.EqualValues(t, 128, growthTable(t, pin, "first").Table.Head.Load().IndexSize)
	require.EqualValues(t, 256, growthTable(t, pin, "manual").Table.Head.Load().IndexSize)
	require.EqualValues(t, 64, growthTable(t, pin, "replace").Table.Head.Load().IndexSize)
	require.EqualValues(t, 64, growthTable(t, pin, "retire").Table.Head.Load().IndexSize)
	for _, name := range []string{"stage1", "stage2", "stage3", "stage4"} {
		require.EqualValues(t, 128, growthTable(t, pin, name).Table.Head.Load().IndexSize)
	}
	require.EqualValues(t, 128, growthTable(t, pin, "tail").Table.Head.Load().IndexSize)

	ctx := t.Context()
	require.NotEqual(t, previous, successor.Accepted.Incarnation)
	_, err = publisher.ResizeVirtualServiceSessions(ctx, &pb.ResizeVirtualServiceSessionsRequestT{
		Name: "successor", ExpectedToken: tokens["successor"], NewSlots: new(uint32(128)),
	})
	require.Equal(t, codes.Aborted, status.Code(err))
	require.NoError(t, publisher.GrowSessions(ctx))
	require.EqualValues(t, 128, growthTable(t, pin, "replace").Table.Head.Load().IndexSize)
	current, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequestT{Name: "successor"})
	require.NoError(t, err)
	require.Equal(t, successor.Accepted, current.Page.Accepted)
}

// Test_ModulePublisher_SlowGrowthCleanup verifies that a slow publication
// still releases the superseded service before the next write.
func Test_ModulePublisher_SlowGrowthCleanup(t *testing.T) {
	slow := false
	module := growthModule(t, 16*datasize.MB, cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
		if slow {
			time.Sleep(time.Second)
		}
		return nil
	}))
	publisher := module.Publisher()
	service := identityFixture()
	growthService(t, publisher, service, 64)
	owner := module.NativeAgent()
	pin, err := owner.Instance.Pin()
	require.NoError(t, err)
	defer pin.Release()
	atomic.StoreUint32(&growthTable(t, pin, service.Name).Table.Head.Load().KeyCursor, 48)
	pin.Release()

	slow = true
	synctest.Test(t, func(t *testing.T) {
		require.NoError(t, publisher.GrowSessions(t.Context()))
	})
	free := owner.FreeSize()
	current, err := publisher.GetVirtualService(t.Context(), &pb.GetVirtualServiceRequestT{Name: service.Name})
	require.NoError(t, err)
	replayed, err := publisher.ResizeVirtualServiceSessions(t.Context(), &pb.ResizeVirtualServiceSessionsRequestT{
		Name: service.Name, ExpectedToken: current.Page.Accepted.Token, NewSlots: new(uint32(128)),
	})
	require.NoError(t, err)
	require.Equal(t, current.Page.Accepted, replayed.Accepted)
	require.Equal(t, free, owner.FreeSize())
}

// Test_ModulePublisher_GrowthInstall verifies that takeover during preparation
// or cancellation after worker acceptance leaves the old generation intact.
func Test_ModulePublisher_GrowthInstall(t *testing.T) {
	for _, tc := range []string{"superseded owner", "manual takeover", "detach takeover", "busy owner", "canceled after prepare"} {
		t.Run(tc, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			var instance *zone.Instance
			var interrupted, lockPreserved bool
			module := growthModule(t, 16*datasize.MB,
				cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
					if instance != nil && (tc == "superseded owner" || tc == "manual takeover" || tc == "detach takeover") {
						_, err := agent.Attach(instance, "l3b", 1<<20)
						require.NoError(t, err)
						interrupted = true
					}
					return nil
				}),
				cpconfig.WithInstallReservation(func() error {
					if instance != nil && tc == "busy owner" {
						shm.LockSpin(&instance.Cp.AgentLock.Locked)
						interrupted = true
					}
					return nil
				}, func() {
					if instance != nil && tc == "busy owner" {
						lockPreserved = atomic.SwapUint32(&instance.Cp.AgentLock.Locked, 0) == 1
					}
				}),
				cpconfig.WithInstallCheck(func() error {
					if instance != nil && tc == "canceled after prepare" {
						cancel()
						interrupted = true
					}
					return nil
				}),
			)
			service := identityFixture()
			publisher := module.Publisher()
			accepted := growthService(t, publisher, service, 64)
			if tc == "detach takeover" {
				_, err := publisher.ResizeVirtualServiceSessions(ctx, &pb.ResizeVirtualServiceSessionsRequestT{
					Name: service.Name, ExpectedToken: accepted.Token, NewSlots: new(uint32(128)),
				})
				require.NoError(t, err)
			}
			instance = module.NativeAgent().Instance
			pin, err := instance.Pin()
			require.NoError(t, err)
			defer pin.Release()
			table := growthTable(t, pin, service.Name)
			front := table.Table.Head.Load()
			atomic.StoreUint32(&front.KeyCursor, 48)
			free := module.NativeAgent().FreeSize()
			if tc == "detach takeover" {
				back := front.Next.Load()
				require.NotNil(t, back)
				err = publisher.ReclaimSessions(ctx)
				require.Same(t, back, front.Next.Load())
				require.Nil(t, table.Table.Stale.Load())
				require.Equal(t, objectshm.LayerLive, atomic.LoadUint32(&table.Retirement))
			} else if tc == "manual takeover" {
				_, err = publisher.ResizeVirtualServiceSessions(ctx, &pb.ResizeVirtualServiceSessionsRequestT{
					Name: service.Name, ExpectedToken: accepted.Token, NewSlots: new(uint32(128)),
				})
			} else {
				err = publisher.GrowSessions(ctx)
			}
			require.True(t, interrupted)
			if tc == "busy owner" {
				require.True(t, lockPreserved)
			}
			if tc != "canceled after prepare" {
				require.Equal(t, codes.Unavailable, status.Code(err))
			} else {
				require.Equal(t, codes.Canceled, status.Code(err))
			}
			require.Same(t, pin.Gen, instance.Cp.CpConfigGen.Load())
			require.Same(t, front, table.Table.Head.Load())
			require.Equal(t, free, module.NativeAgent().FreeSize())
		})
	}
}

// Test_ModulePublisher_GrowthAllocatorAdmission verifies that an inspector
// holding the allocator cannot strand the writer before preparation.
func Test_ModulePublisher_GrowthAllocatorAdmission(t *testing.T) {
	module := growthModule(t, 16*datasize.MB)
	service := identityFixture()
	publisher := module.Publisher()
	accepted := growthService(t, publisher, service, 64)
	owner := module.NativeAgent()
	pin, err := owner.Instance.Pin()
	require.NoError(t, err)
	defer pin.Release()
	table := growthTable(t, pin, service.Name)
	front := table.Table.Head.Load()
	atomic.StoreUint32(&front.KeyCursor, 48)
	// Leave a retired object ready for cleanup when admission times out.
	service.Metadata = "updated"
	updated, err := publisher.UpdateVirtualService(t.Context(), &pb.UpdateVirtualServiceRequestT{
		Vs: service, ExpectedToken: accepted.Token,
	})
	require.NoError(t, err)
	pin.Release()
	currentPin, err := owner.Instance.Pin()
	require.NoError(t, err)
	defer currentPin.Release()
	table = growthTable(t, currentPin, service.Name)
	free := owner.FreeSize()
	synctest.Test(t, func(t *testing.T) {
		lock := &owner.Instance.Cp.BlockAllocator.Lock.Locked
		shm.LockSpin(lock)
		refs := atomic.LoadUint64(&currentPin.Gen.Refcnt)
		done := make(chan error, 1)
		ctx, cancel := context.WithCancel(t.Context())
		go func() { done <- publisher.ReclaimSessions(ctx) }()
		synctest.Wait()
		during := atomic.LoadUint64(&currentPin.Gen.Refcnt)
		cancel()
		err := <-done
		shm.UnlockSpin(lock)
		require.Equal(t, codes.Canceled, status.Code(err))
		require.Equal(t, refs, during)
	})
	for _, lock := range []*uint32{&owner.Agent.BlockAllocator.Lock.Locked, &owner.Instance.Cp.BlockAllocator.Lock.Locked} {
		references := atomic.LoadUint64(&currentPin.Gen.Refcnt)
		holds := atomic.LoadUint64(&owner.Agent.LoadedEntityCount)
		shm.LockSpin(lock)
		// Release even if a regression spins past the admission deadline.
		released := make(chan struct{})
		guard := time.AfterFunc(2*time.Second, func() {
			shm.UnlockSpin(lock)
			close(released)
		})
		err = publisher.GrowSessions(t.Context())
		if guard.Stop() {
			shm.UnlockSpin(lock)
		} else {
			<-released
			t.Fatal("allocator wait exceeded the admission deadline")
		}
		require.Equal(t, codes.DeadlineExceeded, status.Code(err))
		require.Equal(t, references, atomic.LoadUint64(&currentPin.Gen.Refcnt))
		require.Equal(t, holds, atomic.LoadUint64(&owner.Agent.LoadedEntityCount))
		require.Equal(t, free, owner.FreeSize())
	}
	require.Same(t, front, table.Table.Head.Load())
	current, err := publisher.GetVirtualService(t.Context(), &pb.GetVirtualServiceRequestT{Name: service.Name})
	require.NoError(t, err)
	require.Equal(t, updated.Accepted, current.Page.Accepted)
	require.NoError(t, publisher.ReclaimSessions(t.Context()))
	require.Greater(t, owner.FreeSize(), free)
	require.NoError(t, publisher.GrowSessions(t.Context()))
	require.EqualValues(t, 128, table.Table.Head.Load().IndexSize)
}

// Test_ModulePublisher_MaintenanceAdmission verifies that blocked pins time
// out without leaking a generation reference or monopolizing the writer.
func Test_ModulePublisher_MaintenanceAdmission(t *testing.T) {
	module := growthModule(t, 16*datasize.MB)
	publisher := module.Publisher()
	service := identityFixture()
	accepted := growthService(t, publisher, service, 64)
	control := module.NativeAgent().Instance.Cp
	generation := control.CpConfigGen.Load()
	refs := atomic.LoadUint64(&generation.Refcnt)
	synctest.Test(t, func(t *testing.T) {
		for idx, pass := range []func(context.Context) error{
			publisher.GrowSessions, publisher.ReclaimSessions,
			func(ctx context.Context) error {
				_, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequestT{Name: service.Name})
				return err
			},
			func(ctx context.Context) error {
				_, err := publisher.ListRealServerStates(ctx, &pb.ListRealServerStatesRequestT{
					Vs: &pb.ObjectRefT{Name: service.Name, Incarnation: accepted.Incarnation},
				})
				return err
			},
		} {
			for _, lock := range []*uint32{&control.GenLock.Locked, &control.AgentLock.Locked} {
				ctx, cancel := context.WithTimeout(t.Context(), time.Second)
				shm.LockSpin(lock)
				err := pass(ctx)
				shm.UnlockSpin(lock)
				want := codes.DeadlineExceeded
				if idx >= 2 {
					want = codes.Unavailable
				}
				require.Equal(t, want, status.Code(err))
				require.NoError(t, ctx.Err())
				cancel()
				short, stop := context.WithTimeout(t.Context(), time.Millisecond)
				shm.LockSpin(lock)
				err = pass(short)
				shm.UnlockSpin(lock)
				stop()
				require.Equal(t, codes.DeadlineExceeded, status.Code(err))
				require.Equal(t, refs, atomic.LoadUint64(&generation.Refcnt))
			}
			require.NoError(t, pass(t.Context()))
		}
	})
}
