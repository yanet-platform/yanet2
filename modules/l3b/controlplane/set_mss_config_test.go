//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"errors"
	"path/filepath"
	"testing"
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
		current := agent.IsCurrent(instance.Cp, previous)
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
	incumbent, err := agent.Attach(original, "l3b", 16<<20)
	require.NoError(t, err)
	failed, err := start(accepted)
	require.ErrorIs(t, err, cpconfig.ErrNeedsDelivery)
	require.Nil(t, failed)
	require.Same(t, original, dataplane.Instance())
	shm.LockSpin(&original.Cp.AgentLock.Locked)
	stillCurrent := agent.IsCurrent(original.Cp, incumbent)
	shm.UnlockSpin(&original.Cp.AgentLock.Locked)
	require.True(t, stillCurrent)
	deliver := cpconfig.WithDelivery(func(_ *layout.DpConfig, generation *layout.CpConfigGen) error {
		local := original.Cp.Proposal.Load()
		if local == nil {
			local = original.Cp.CpConfigGen.Load()
		}
		require.Equal(t, generation.Gen, local.Gen)
		return dataplane.Deliver(original.Dp, local)
	})
	first, err := start(accepted, l3b.WithUpdateOptions(deliver))
	require.NoError(t, err)
	unbind, err := dataplane.BindAllocatorMapping(first.NativeAgent().Instance)
	require.NoError(t, err)
	t.Cleanup(unbind)
	instance := dataplane.Instance()
	other, err := agent.Attach(instance, "other", 16<<20)
	require.NoError(t, err)
	foreign, err := l3bshm.NewSetMSS(other, "foreign", 1220)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{foreign}, cpconfig.WithDelivery(dataplane.Deliver)))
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
	for _, entries := range []string{"", "{name: a, limit: 1}, {name: b}, {name: c, limit: 0}, {name: d, limit: 65535}"} {
		_, err := start(entries)
		require.ErrorContains(t, err, "conflicts with accepted configuration")
	}
	// An equal effective limit does not give L3B ownership of another agent's step.
	for _, entry := range []string{"{name: foreign}", "{name: foreign, limit: 0}"} {
		module, err := start(accepted+", {name: e}, "+entry, l3b.WithUpdateOptions(cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
			t.Fatal("foreign name reached publication")
			return nil
		})))
		require.Nil(t, module)
		require.ErrorContains(t, err, `set_mss "foreign" conflicts with accepted configuration`)
		check()
	}
	shm.LockSpin(&instance.Cp.AgentLock.Locked)
	current := agent.IsCurrent(instance.Cp, first.NativeAgent())
	otherCurrent := agent.IsCurrent(instance.Cp, other)
	shm.UnlockSpin(&instance.Cp.AgentLock.Locked)
	require.True(t, current)
	require.True(t, otherCurrent)
	check()
	refused := errors.New("reject both new entries")
	_, err = start(accepted+", {name: e}, {name: f}", l3b.WithUpdateOptions(cpconfig.WithDelivery(dataplane.Deliver), cpconfig.WithGenerationCheck(func(_, built *layout.CpConfigGen) error {
		candidate := &zone.Generation{Gen: built}
		require.Len(t, candidate.Modules(), 7)
		return refused
	})))
	require.ErrorIs(t, err, refused)
	check()
	prepare := cpconfig.WithDelivery(func(_ *layout.DpConfig, generation *layout.CpConfigGen) error {
		proposal := instance.Cp.Proposal.Load()
		require.NotNil(t, proposal)
		require.Equal(t, generation.Gen, proposal.Gen)
		return dataplane.Deliver(instance.Dp, proposal)
	})
	_, err = start(accepted+", {name: e}", l3b.WithUpdateOptions(prepare, cpconfig.WithGenerationCheck(func(_, _ *layout.CpConfigGen) error {
		_, err := agent.Attach(instance, "l3b", 16<<20)
		return err
	})))
	require.ErrorIs(t, err, cpconfig.ErrSupersededOwner)
	check()
	rejectSuperseded(accepted)
	_, err = start(accepted)
	require.NoError(t, err)
	check()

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
}
