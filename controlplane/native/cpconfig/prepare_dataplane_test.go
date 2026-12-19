//go:build linux && (amd64 || arm64)

package cpconfig_test

import (
	"syscall"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/modules/decap/controlplane/decapshm"
)

// prepareBufferSize is the prepared buffer size the probed module types
// declare.
const prepareBufferSize = 64

// recordingProbe declares a buffer and a recording hook that never
// refuses.
var recordingProbe = nativetest.PrepareProbe{PreparedSize: prepareBufferSize, Record: true}

// newPrepareFixture returns a dataplane of that many workers whose
// blackhole type declares a buffer and a recording hook, to which the agent
// "owner" published the chain of blackholes hook-a and hook-b and decap
// no-buffer behind the device port0.
//
// Decap is probed to declare nothing, no buffer and no hook. The modules,
// the function func0, the pipeline pipe0 and the device go in that order,
// so only the device's publication runs the hook.
func newPrepareFixture(t *testing.T, workers int) *publishedFixture {
	t.Helper()
	memory := newFixture(t, nativetest.Config{
		Workers:     workers,
		Devices:     []string{"port0"},
		Modules:     []string{"blackhole", "decap"},
		DeviceTypes: []string{"plain"},
	})
	require.NoError(t, memory.ProbePrepare("blackhole", recordingProbe))
	require.NoError(t, memory.ProbePrepare("decap", nativetest.PrepareProbe{}))
	noBuffer, err := decapshm.NewConfig(memory.owner, "no-buffer", nil)
	require.NoError(t, err)
	require.NoError(t, updateModules(t, memory, newBlackhole(t, memory, "hook-a"), newBlackhole(t, memory, "hook-b"), noBuffer))
	require.NoError(t, updateFunctions(t, memory, cpconfig.FunctionConfig{
		Name: "func0",
		Chains: []cpconfig.FunctionChainConfig{{
			Chain: cpconfig.ChainConfig{Name: "chain0", Modules: []cpconfig.ChainModuleConfig{
				{Type: "blackhole", Name: "hook-a"},
				{Type: "blackhole", Name: "hook-b"},
				{Type: "decap", Name: "no-buffer"},
			}},
			Weight: 1,
		}},
	}))
	require.NoError(t, updatePipelines(t, memory, cpconfig.PipelineConfig{Name: "pipe0", Functions: []string{"func0"}}))
	installPrepareDevice(t, memory, "port0")
	return memory
}

// installPrepareDevice publishes a plain device whose input runs pipe0.
func installPrepareDevice(t *testing.T, memory *publishedFixture, name string) {
	t.Helper()
	device, err := cpconfig.NewPlainDevice(memory.owner, cpconfig.DeviceConfig{
		Name:  name,
		Input: []cpconfig.DevicePipelineConfig{{Name: "pipe0", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, updateDevices(t, memory, device))
}

// moduleContext returns the first worker's context of a module the input
// of a device of the published generation runs, failing the test when no
// device runs one.
func moduleContext(t *testing.T, memory *publishedFixture, moduleType, name string) *layout.ModuleEctx {
	t.Helper()
	root := firstWorkerRoot(memory)
	for device := range registry.Pointees(registry.Slice(root.DevicePtrs.Get(), root.DeviceCount)) {
		entry := device.InputPipelines.Get()
		for pipeline := range registry.Pointees(registry.EntryPipelines(entry)) {
			for function := range registry.Pointees(registry.PipelineFunctions(pipeline)) {
				for chain := range registry.Pointees(registry.FunctionChains(function)) {
					for module := range registry.Pointees(registry.ChainModules(chain)) {
						config := module.CpModule.Get()
						if shm.String(config.Type[:]) == moduleType && shm.String(config.Name[:]) == name {
							return module
						}
					}
				}
			}
		}
	}
	t.Fatalf("the published generation runs no module %s:%s", moduleType, name)
	return nil
}

// prepareCalls returns the calls of the probe's recording hook so far.
func prepareCalls(t *testing.T, memory *publishedFixture) []helperproto.PrepareCall {
	t.Helper()
	calls, err := memory.PrepareCalls()
	require.NoError(t, err)
	return calls
}

// Test_Prepare_HookInvokedPerEctx verifies that the hook runs once per
// module context on the delivery pass, each call seeing its own context,
// that context's module and the buffer allocated for it, and that sibling
// module instances get distinct buffers.
func Test_Prepare_HookInvokedPerEctx(t *testing.T) {
	memory := newPrepareFixture(t, 1)
	hookA := moduleContext(t, memory, "blackhole", "hook-a")
	hookB := moduleContext(t, memory, "blackhole", "hook-b")

	calls := prepareCalls(t, memory)

	require.Len(t, calls, 2, "one call per module instance in the delivery pass")
	require.NotEqual(t, calls[0].ModuleEctx, calls[1].ModuleEctx, "each call carries its own context")
	contexts := map[uint64]*layout.ModuleEctx{
		memory.Offset(t, unsafe.Pointer(hookA)): hookA,
		memory.Offset(t, unsafe.Pointer(hookB)): hookB,
	}
	for _, call := range calls {
		context, ok := contexts[call.ModuleEctx]
		require.True(t, ok, "a context of the probed type")
		require.Equal(t, memory.Offset(t, unsafe.Pointer(context.CpModule.Get())), call.CpModule, "the context's own module")
		buffer := context.ModulePrepared.Get()
		require.NotNil(t, buffer, "the allocated buffer")
		require.Equal(t, memory.Offset(t, unsafe.Pointer(buffer)), call.Buffer, "the derived buffer is the allocated one")
	}
	require.NotEqual(t, calls[0].Buffer, calls[1].Buffer, "sibling module instances do not share a buffer")
}

// Test_Prepare_RepeatPass verifies that a repeated assignment pass of a
// prepared generation only switches the workers and runs no hook.
func Test_Prepare_RepeatPass(t *testing.T) {
	memory := newPrepareFixture(t, 1)
	first := prepareCalls(t, memory)

	require.NoError(t, memory.Reassign())

	require.Equal(t, first, prepareCalls(t, memory), "the repeated pass runs no hook")
	requireWorkersRunPublished(t, memory)
}

// Test_Prepare_RefusalKeepsPublished verifies that a hook refusing on one
// worker refuses the whole generation.
//
// The publisher's error names the module, the worker and the errno. No
// worker switches, the published generation stays with nothing leaked,
// and the next update publishes.
func Test_Prepare_RefusalKeepsPublished(t *testing.T) {
	memory := newPrepareFixture(t, 2)
	refusing := recordingProbe
	refusing.Refusal = syscall.EIO
	refusing.RefusingWorker = 1
	require.NoError(t, memory.ProbePrepare("blackhole", refusing))
	before := sharedState(memory)
	generation := before.Published.Gen + 1
	module := newBlackhole(t, memory, "hook-a")

	err := updateModules(t, memory, module)

	var refusal *cpconfig.PrepareError
	require.ErrorAs(t, err, &refusal)
	require.Equal(t, &cpconfig.PrepareError{
		Gen:    generation,
		Kind:   "module",
		Type:   "blackhole",
		Name:   "hook-a",
		Worker: 1,
		Errno:  syscall.EIO,
	}, refusal)
	require.ErrorIs(t, err, syscall.EIO)
	require.ErrorIs(t, err, cpconfig.ErrPrecondition)
	requireLeftAsFound(t, before, memory, module)
	requireWorkersRunPublished(t, memory)

	require.NoError(t, memory.ProbePrepare("blackhole", recordingProbe))
	require.NoError(t, updateModules(t, memory, newBlackhole(t, memory, "hook-a")))
	require.Equal(t, generation, memory.Instance().Cp.CpConfigGen.Get().Gen, "the next update publishes")
	requireWorkersRunPublished(t, memory)
}

// Test_Prepare_ZeroSizeModuleNoBuffer verifies that a module declaring no
// buffer size gets none: its context holds no buffer, and the pass leaves
// the absolute one empty too.
func Test_Prepare_ZeroSizeModuleNoBuffer(t *testing.T) {
	memory := newPrepareFixture(t, 1)

	noBuffer := moduleContext(t, memory, "decap", "no-buffer")

	require.True(t, noBuffer.ModulePrepared.IsNil(), "no buffer")
	require.Zero(t, noBuffer.AbsModulePrepared, "no absolute buffer")
}

// Test_Prepare_NullHandlerBufferWithoutCall verifies that a module
// declaring a size without a hook gets its buffer, absolutised, on the
// next generation, and that no call is recorded for it.
//
// The helper maps the storage elsewhere, so an absolute buffer is read
// against a hooked context's: the hook's call shows where the helper sees
// that context's buffer.
func Test_Prepare_NullHandlerBufferWithoutCall(t *testing.T) {
	memory := newPrepareFixture(t, 1)
	require.NoError(t, memory.ProbePrepare("decap", nativetest.PrepareProbe{PreparedSize: prepareBufferSize}))

	installPrepareDevice(t, memory, "virt")

	noBuffer := moduleContext(t, memory, "decap", "no-buffer")
	hookA := moduleContext(t, memory, "blackhole", "hook-a")
	buffer := noBuffer.ModulePrepared.Get()
	require.NotNil(t, buffer, "a module with a declared size gets a buffer")
	module := memory.Offset(t, unsafe.Pointer(noBuffer.CpModule.Get()))
	hooked := memory.Offset(t, unsafe.Pointer(hookA))
	var hookedBuffer uint64
	for _, call := range prepareCalls(t, memory) {
		require.NotEqual(t, module, call.CpModule, "no call for a module without a hook")
		if call.ModuleEctx == hooked {
			hookedBuffer = call.Buffer
		}
	}
	require.NotZero(t, hookedBuffer, "the new generation ran the hook of hook-a")
	distance := memory.Offset(t, unsafe.Pointer(buffer)) - hookedBuffer
	require.Equal(t, uint64(hookA.AbsModulePrepared)+distance, uint64(noBuffer.AbsModulePrepared), "the pass absolutises the buffer")
}
