//go:build sdk_rust_fixtures && linux && (amd64 || arm64)

package sdkfixture_test

import (
	"errors"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk/sdkfixture"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// Test_NewTallyConfig_RefusesNameItsFieldCannotHold verifies that a name its
// field cannot hold is refused before the agent is touched.
//
// The owner has no agent, so a build that reaches for its memory panics,
// which fails the test.
func Test_NewTallyConfig_RefusesNameItsFieldCannotHold(t *testing.T) {
	var err error
	require.NotPanics(t, func() {
		_, err = sdkfixture.NewTallyConfig(&agent.Agent{}, strings.Repeat("n", len(layout.CpModule{}.Name)), 7, true)
	})

	require.ErrorIs(t, err, cpconfig.ErrInvalidName)
}

// Test_NewTallyConfig_RefusesOversizedSlots verifies that an impossible
// worker count is invalid, not exhaustion, and leaves no configuration.
func Test_NewTallyConfig_RefusesOversizedSlots(t *testing.T) {
	owner := newOwner(t, 1)
	free := owner.FreeSize()
	owner.Instance.Dp.WorkerCount = ^uint64(0)
	defer func() { owner.Instance.Dp.WorkerCount = 1 }()

	module, err := sdkfixture.NewTallyConfig(owner, "config", 7, true)

	require.ErrorIs(t, err, sdkfixture.ErrInvalidArgument)
	require.Nil(t, module)
	require.Equal(t, free, owner.FreeSize())
}

// Test_NewTallyConfig_PerWorkerFieldHoldsEveryWorker verifies that the slots
// per worker of a tally configuration hold one for each worker of the
// owner's dataplane, which the dataplane's handles trust unchecked.
func Test_NewTallyConfig_PerWorkerFieldHoldsEveryWorker(t *testing.T) {
	owner := newOwner(t, perWorkerWorkers)
	module, err := sdkfixture.NewTallyConfig(owner, "config", 7, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, module.Free()) })

	seen := &module.Body().Seen

	require.Equal(t, owner.Instance.Dp.WorkerCount, seen.Workers)
	require.False(t, seen.Slots.IsNil(), "no slot block")
}

// Test_BuildModule_AlignedBody verifies actual placement against the offset
// Rust uses, not the weaker alignment of the Go view.
func Test_BuildModule_AlignedBody(t *testing.T) {
	owner := newOwner(t, 1)
	module, err := sdkfixture.NewTallyConfig(owner, "aligned", 7, true)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, module.Free()) })

	base := uintptr(unsafe.Pointer(module.Header()))
	body := uintptr(unsafe.Pointer(module.Body()))
	require.Zero(t, base%sdkfixture.TallyModuleAlign)
	require.Zero(t, body%sdkfixture.TallyConfigAlign)
	// Padding separates the body from the header only while the header's
	// size is not a multiple of the body's alignment; without it the offset
	// check below still pins the placement Rust uses.
	require.GreaterOrEqual(t, body-base, unsafe.Sizeof(layout.CpModule{}))
	require.Equal(t, uintptr(sdkfixture.TallyBodyOffset), body-base)
}

type extendedTally[S any] struct {
	sdkfixture.TallyModule
	Suffix S
}

func (*extendedTally[S]) ModuleKey() sdk.Registration[extendedTally[S]] {
	return sdk.Registration[extendedTally[S]](sdkfixture.TallyType)
}

// Test_BuildModule_BlockLimit verifies that a small arena can exhaust a
// valid request, but more memory could never fit an oversized root.
func Test_BuildModule_BlockLimit(t *testing.T) {
	type largest = extendedTally[[shmalloc.MaxSize - sdkfixture.TallyModuleSize]byte]
	type oversized = extendedTally[[shmalloc.MaxSize - sdkfixture.TallyModuleSize + 1]byte]

	owner := newOwner(t, 1)
	module, err := sdk.BuildModule(owner, "largest", func(*largest) error {
		t.Fatal("the arena is smaller than the requested block")
		return nil
	})
	require.Nil(t, module)
	require.ErrorIs(t, err, shmalloc.ErrNoMemory)

	tooLarge, err := sdk.BuildModule(owner, "oversized", func(*oversized) error {
		t.Fatal("the root exceeds the block limit")
		return nil
	})
	require.Nil(t, tooLarge)
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
	require.ErrorIs(t, err, cpconfig.ErrInvalidInput)
	require.NotErrorIs(t, err, shmalloc.ErrNoMemory)
}

type shiftedTally struct {
	prefix uint64
	sdkfixture.TallyModule
}

func (*shiftedTally) ModuleKey() sdk.Registration[shiftedTally] {
	return sdk.Registration[shiftedTally](sdkfixture.TallyType)
}

// Test_BuildModule_RejectsShiftedHeader verifies that a custom binding
// cannot publish a header that lookup would mistake for the root address.
func Test_BuildModule_RejectsShiftedHeader(t *testing.T) {
	owner := newOwner(t, 1)
	free := owner.FreeSize()
	module, err := sdk.BuildModule(owner, "shifted", func(*shiftedTally) error {
		t.Fatal("an invalid projection must fail before fill")
		return nil
	})
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
	require.Nil(t, module)
	require.Equal(t, free, owner.FreeSize())
	require.Zero(t, owner.Agent.LoadedEntityCount)
}

// Test_BuildModule_ReusedBlock verifies that stale fields are cleared before
// fill and that a failed fill releases an attached child as well as the root.
func Test_BuildModule_ReusedBlock(t *testing.T) {
	owner := newOwner(t, 1)
	free := owner.FreeSize()
	ctx := &owner.Agent.MemoryContext
	dirty := shmalloc.AllocNode[sdkfixture.TallyModule](ctx, 0)
	require.NotNil(t, dirty)
	dirty.Body.Word = 123
	dirty.Body.Seen.Workers = 99
	shmalloc.FreeNode(ctx, dirty, 0)
	allocated, freed := ctx.BallocSize, ctx.BfreeSize

	rejected := errors.New("rejected after slots")
	module, err := sdk.BuildModule(owner, "partial", func(root *sdkfixture.TallyModule) error {
		require.Same(t, dirty, root)
		require.Zero(t, root.Body.Word)
		require.Zero(t, root.Body.Seen.Workers)
		require.NoError(t, sdk.BuildSlots(&root.Header.Entity.MemoryContext, &root.Body.Seen, 1, 42))
		return rejected
	})
	require.ErrorIs(t, err, rejected)
	require.Nil(t, module)
	require.Equal(t, free, owner.FreeSize())
	require.EqualValues(t, sdkfixture.TallyModuleSize, ctx.BallocSize-allocated)
	require.EqualValues(t, sdkfixture.TallyModuleSize, ctx.BfreeSize-freed)
	require.True(t, ctx.FirstChild.IsNil())
	require.Zero(t, owner.Agent.LoadedEntityCount)
}
