//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"testing/synctest"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
)

// Test_L3BModule_SetMSSConfig verifies atomic startup and restart on live storage.
func Test_L3BModule_SetMSSConfig(t *testing.T) {
	t.Run("cold start", func(t *testing.T) { checkMSSStartup(t, false) })
	t.Run("superseded during switch", func(t *testing.T) { checkMSSStartup(t, true) })
}

func checkMSSStartup(t *testing.T, switchDuringStartup bool) {
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers: 1, CPMemory: 256 << 20, Modules: []string{"set_mss", "l3b"},
		DeviceTypes: []string{"plain"}, Devices: []string{"port0"},
	})
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	attach := func(entries string, options ...l3b.Option) (*l3b.Attachment, error) {
		config := l3b.DefaultConfig()
		if err := xcfg.Decode([]byte("instance_id: 0\nset_mss: ["+entries+"]"), config); err != nil {
			return nil, err
		}
		config.MemoryPath = xcfg.MustNonEmptyString(files[0])
		config.MemoryRequirements = xcfg.MustNonZero(16 * datasize.MB)
		return l3b.Attach(config, options...)
	}
	start := func(entries string, options ...l3b.Option) (*l3b.L3BModule, error) {
		attachment, err := attach(entries, options...)
		if err != nil {
			return nil, err
		}
		module, err := attachment.Start()
		if module != nil {
			t.Cleanup(func() { require.NoError(t, module.Close()) })
		}
		return module, err
	}
	const accepted = "{name: a}, {name: b, limit: null}, {name: c, limit: 0}, {name: d, limit: 65535}"
	// Replace the writer after registration but before a no-op installation.
	rejectSuperseded := func(entries string) {
		t.Helper()
		instance := dataplane.Instance()
		before := instance.Cp.CpConfigGen.Load()
		previous, err := agent.Attach(instance, "l3b", 16<<20)
		require.NoError(t, err)
		attachment, err := attach(entries)
		require.NoError(t, err)
		alias := *attachment
		defer alias.Close()
		shm.LockSpin(&instance.Cp.AgentLock.Locked)
		current := agent.IsCurrent(instance.Cp, previous.Agent)
		shm.UnlockSpin(&instance.Cp.AgentLock.Locked)
		require.False(t, current)
		dataplane.AttachAgent(t, "l3b", 16<<20)
		module, err := attachment.Start()
		if module != nil {
			require.NoError(t, module.Close())
		}
		require.Nil(t, module)
		require.ErrorContains(t, err, cpconfig.ErrSupersededOwner.Error())
		_, err = alias.Start()
		require.ErrorContains(t, err, "already consumed")
		require.Same(t, before, dataplane.Instance().Cp.CpConfigGen.Load())
	}
	rejectSuperseded("")
	original := dataplane.Instance()
	failed, err := start(accepted)
	require.ErrorIs(t, err, cpconfig.ErrNeedsDelivery)
	require.Nil(t, failed)
	require.Same(t, original, dataplane.Instance())
	deliver := cpconfig.WithDelivery(func(_ *layout.DpConfig, generation *layout.CpConfigGen) error {
		local := original.Cp.Proposal.Load()
		if local == nil {
			local = original.Cp.CpConfigGen.Load()
		}
		require.Equal(t, generation.Gen, local.Gen)
		return dataplane.Deliver(original.Dp, local)
	})
	instance := dataplane.Instance()
	other, err := agent.Attach(instance, "other", 16<<20)
	require.NoError(t, err)
	foreign, err := l3bshm.NewSetMSS(other, "foreign", 1220)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{foreign}, cpconfig.WithDelivery(dataplane.Deliver)))
	before := instance.Cp.CpConfigGen.Load()
	// An equal effective limit does not give L3B ownership of another agent's step.
	for _, entry := range []string{"{name: foreign}", "{name: foreign, limit: 0}"} {
		module, err := start(accepted+", {name: e}, "+entry, l3b.WithUpdateOptions(cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
			t.Fatal("foreign name reached publication")
			return nil
		})))
		require.Nil(t, module)
		require.ErrorContains(t, err, `set_mss "foreign" conflicts with accepted configuration`)
		require.Same(t, before, instance.Cp.CpConfigGen.Load())
	}
	refused := errors.New("reject both new entries")
	_, err = start(accepted+", {name: e}, {name: f}", l3b.WithUpdateOptions(deliver, cpconfig.WithGenerationCheck(func(_, built *layout.CpConfigGen) error {
		candidate := &zone.Generation{Gen: built}
		require.Len(t, candidate.Modules(), 7)
		return refused
	})))
	require.ErrorIs(t, err, refused)
	require.Same(t, before, instance.Cp.CpConfigGen.Load())
	if switchDuringStartup {
		// A takeover during the switch must reject startup without freeing the committed step.
		switchOwner := cpconfig.WithDelivery(func(_ *layout.DpConfig, _ *layout.CpConfigGen) error {
			if proposal := instance.Cp.Proposal.Load(); proposal != nil {
				return dataplane.Deliver(instance.Dp, proposal)
			}
			dataplane.AttachAgent(t, "l3b", 16<<20)
			return dataplane.Deliver(instance.Dp, instance.Cp.CpConfigGen.Load())
		})
		module, err := start(accepted+", {name: e}", l3b.WithUpdateOptions(switchOwner))
		require.ErrorIs(t, err, cpconfig.ErrSupersededOwner)
		require.Nil(t, module)
		committed, err := instance.Pin()
		require.NoError(t, err)
		defer committed.Release()
		require.NotNil(t, committed.LookupModule("set_mss", "e"))
		return
	}
	first, err := start(accepted, l3b.WithUpdateOptions(deliver))
	require.NoError(t, err)
	unbind, err := dataplane.BindAllocatorMapping(first.NativeAgent().Instance)
	require.NoError(t, err)
	t.Cleanup(unbind)
	published, err := instance.Pin()
	require.NoError(t, err)
	defer published.Release()
	check := func() {
		t.Helper()
		current, err := instance.Pin()
		require.NoError(t, err)
		defer current.Release()
		require.Same(t, published.Gen, current.Gen)
		require.Len(t, current.Modules(), 5)
		require.Same(t, foreign, current.LookupModule("set_mss", "foreign"))
		require.EqualValues(t, 1220, (*layout.SetMssConfig)(unsafe.Pointer(foreign)).Limit)
		for name, limit := range map[string]uint16{"a": 1220, "b": 1220, "c": 0, "d": 65535} {
			step := current.LookupModule("set_mss", name)
			require.NotNil(t, step)
			require.Equal(t, limit, (*layout.SetMssConfig)(unsafe.Pointer(step)).Limit)
		}
	}
	check()
	for _, entry := range []string{"{name: a}", "{name: e, limit: -1}", "{name: e, limit: 65536}", "{name: e, limit: 1.5}", "{name: e, limit: '1'}", "{name: e, limit: false}", "{name: e, unknown: null}", "{limit: 42}", "null"} {
		_, err := start(accepted+", "+entry, l3b.WithUpdateOptions(cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
			t.Fatalf("invalid entry reached publication: %s", entry)
			return nil
		})))
		require.Error(t, err, entry)
	}
	for _, entries := range []string{"", accepted, "{name: a, limit: 1}, {name: b}, {name: c, limit: 0}, {name: d, limit: 65535}"} {
		_, err := start(entries)
		require.ErrorContains(t, err, "retained L3B state requires a cold start")
	}
	shm.LockSpin(&instance.Cp.AgentLock.Locked)
	otherCurrent := agent.IsCurrent(instance.Cp, other.Agent)
	shm.UnlockSpin(&instance.Cp.AgentLock.Locked)
	require.True(t, otherCurrent)
	check()
	rejectSuperseded(accepted)
	check()
}

// Test_MSSSettings_ConfigLock verifies that a blocked startup can be retried.
func Test_MSSSettings_ConfigLock(t *testing.T) {
	directory := t.TempDir()
	t.Setenv(nativetest.KeepEnv, directory)
	dp := nativetest.NewDataplane(t, nativetest.Config{Modules: []string{"set_mss", "l3b"}, CPMemory: 128 << 20})
	files, err := filepath.Glob(filepath.Join(directory, "*"))
	require.NoError(t, err)
	require.Len(t, files, 1)
	config := l3b.DefaultConfig()
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.MemoryPath = xcfg.MustNonEmptyString(files[0])
	config.MemoryRequirements = xcfg.MustNonZero(16 * datasize.MB)
	config.SetMSS = []l3b.MSSStep{{Name: "clamp"}}
	instance := dp.Instance()
	deliver := cpconfig.WithDelivery(func(_ *layout.DpConfig, _ *layout.CpConfigGen) error {
		local := instance.Cp.Proposal.Load()
		if local == nil {
			local = instance.Cp.CpConfigGen.Load()
		}
		return dp.Deliver(instance.Dp, local)
	})
	before := instance.Cp.CpConfigGen.Load()
	refs := before.Refcnt
	previous := dp.AttachAgent(t, "l3b", 16<<20)
	synctest.Test(t, func(t *testing.T) {
		candidate, err := l3bshm.NewSetMSS(previous, "blocked", 1220)
		require.NoError(t, err)
		holds := previous.Agent.LoadedEntityCount
		parent, cancel := context.WithTimeout(t.Context(), time.Second)
		defer cancel()
		shm.LockSpin(&instance.Cp.AgentLock.Locked)
		err = cpconfig.UpdateModules(instance, []*layout.CpModule{candidate}, deliver,
			cpconfig.WithLockContext(parent), cpconfig.WithLockTimeout(10*time.Millisecond))
		shm.UnlockSpin(&instance.Cp.AgentLock.Locked)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.NoError(t, parent.Err())
		require.Same(t, before, instance.Cp.CpConfigGen.Load())
		require.Equal(t, holds, previous.Agent.LoadedEntityCount)
		l3bshm.DiscardSetMSS(candidate)
	})
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	module, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(deliver, cpconfig.WithLockContext(ctx)))
	shm.LockSpin(&instance.Cp.AgentLock.Locked)
	current := agent.IsCurrent(instance.Cp, previous.Agent)
	shm.UnlockSpin(&instance.Cp.AgentLock.Locked)
	require.True(t, current)
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, module)
	func() {
		shm.LockSpin(&instance.Cp.AgentLock.Locked)
		defer shm.UnlockSpin(&instance.Cp.AgentLock.Locked)
		wait, stop := context.WithTimeout(t.Context(), 25*time.Millisecond)
		defer stop()
		_, err := l3b.Attach(config, l3b.WithUpdateOptions(cpconfig.WithLockContext(wait)))
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.True(t, agent.IsCurrent(instance.Cp, previous.Agent))
	}()
	ctx, cancel = context.WithCancel(t.Context())
	pending, err := l3b.Attach(config, l3b.WithUpdateOptions(deliver, cpconfig.WithLockContext(ctx)))
	cancel()
	require.NoError(t, err)
	module, err = pending.Start()
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, module)
	for _, blockAgent := range []bool{false, true} {
		func() {
			options := []cpconfig.UpdateOption{deliver, cpconfig.WithLockContext(t.Context())}
			want := context.DeadlineExceeded
			locked := make(chan struct{})
			if blockAgent {
				want = errors.New("generation refused")
				options = append(options, cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
					shm.LockSpin(&instance.Cp.AgentLock.Locked)
					close(locked)
					return want
				}))
			}
			attachment, err := l3b.Attach(config, l3b.WithUpdateOptions(options...))
			require.NoError(t, err)
			agents := instance.Cp.AgentRegistry.Get()
			require.EqualValues(t, 1, agents.Count)
			owner := &agent.Agent{Agent: agents.Agents(1)[0].Get()}
			holds, free := owner.Agent.LoadedEntityCount, owner.FreeSize()
			if !blockAgent {
				lock := instance.LockConfig(t.Context())
				defer lock.Unlock()
			}
			done := make(chan error, 1)
			go func() {
				module, err := attachment.Start()
				if module != nil {
					err = errors.Join(err, module.Close())
				}
				done <- err
			}()
			if blockAgent {
				select {
				case <-locked:
					defer shm.UnlockSpin(&instance.Cp.AgentLock.Locked)
				case err := <-done:
					t.Fatalf("did not reach generation check: %v", err)
				case <-time.After(5 * time.Second):
					t.Fatal("generation check timed out")
				}
			}
			select {
			case err := <-done:
				require.ErrorIs(t, err, want)
			case <-time.After(5 * time.Second):
				t.Fatal("startup kept waiting for a lock")
			}
			require.Same(t, before, instance.Cp.CpConfigGen.Load())
			require.Equal(t, refs, before.Refcnt)
			require.Equal(t, holds, owner.Agent.LoadedEntityCount)
			require.Equal(t, free, owner.FreeSize())
		}()
	}
	synctest.Test(t, func(t *testing.T) {
		const budget = 10 * time.Millisecond
		var prepared time.Time
		var aborted bool
		blockCommit := cpconfig.WithDelivery(func(_ *layout.DpConfig, gen *layout.CpConfigGen) error {
			local := instance.Cp.Proposal.Load()
			if gen.Verdict.State == layout.CpConfigGenVerdictAbort {
				aborted = true
				shm.UnlockSpin(&instance.Cp.GenLock.Locked)
				return dp.Deliver(instance.Dp, local)
			}
			require.Equal(t, layout.CpConfigGenVerdictPrepare, gen.Verdict.State)
			require.NoError(t, dp.Deliver(instance.Dp, local))
			shm.LockSpin(&instance.Cp.GenLock.Locked)
			prepared = time.Now()
			return nil
		})
		attachment, err := l3b.Attach(config, l3b.WithUpdateOptions(blockCommit, cpconfig.WithLockTimeout(budget)))
		require.NoError(t, err)
		owner := &agent.Agent{Agent: instance.Cp.AgentRegistry.Get().Agents(1)[0].Get()}
		holds, free := owner.Agent.LoadedEntityCount, owner.FreeSize()
		module, err := attachment.Start()
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Nil(t, module)
		require.True(t, aborted)
		elapsed := time.Since(prepared)
		require.GreaterOrEqual(t, elapsed, budget)
		require.LessOrEqual(t, elapsed, budget+time.Millisecond)
		require.Same(t, before, instance.Cp.CpConfigGen.Load())
		require.Equal(t, refs, before.Refcnt)
		require.Equal(t, holds, owner.Agent.LoadedEntityCount)
		require.Equal(t, free, owner.FreeSize())
	})
	// A slow prepare does not spend the lock budget. Cancellation during
	// the subsequent switch cannot roll back a committed generation.
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		switchStep := cpconfig.WithDelivery(func(_ *layout.DpConfig, _ *layout.CpConfigGen) error {
			local := instance.Cp.Proposal.Load()
			if local != nil {
				time.Sleep(300 * time.Millisecond)
			} else {
				cancel()
				local = instance.Cp.CpConfigGen.Load()
			}
			return dp.Deliver(instance.Dp, local)
		})
		module, err := l3b.NewL3BModule(config, l3b.WithUpdateOptions(switchStep, cpconfig.WithLockContext(ctx)))
		require.NoError(t, err)
		defer func() { require.NoError(t, module.Close()) }()
		require.ErrorIs(t, ctx.Err(), context.Canceled)
		current, err := instance.Pin()
		require.NoError(t, err)
		defer current.Release()
		require.NotNil(t, current.LookupModule("set_mss", "clamp"))
	})
}
