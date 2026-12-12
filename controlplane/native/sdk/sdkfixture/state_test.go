//go:build sdk_rust_fixtures && linux && (amd64 || arm64)

package sdkfixture_test

import (
	"strings"
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk/sdkfixture"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// perWorkerWorkers is the worker count of the dataplane the per-worker
// fields are built for: more than one, so a field sized for one worker
// fails.
const perWorkerWorkers = 3

// newOwner returns an agent attached to a dataplane of that many workers,
// which knows the tally module and the state object type; both live until
// the test ends.
func newOwner(t *testing.T, workers int) *agent.Agent {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     workers,
		Devices:     []string{"port0"},
		Modules:     []string{"tally"},
		DeviceTypes: []string{"plain"},
		ObjectTypes: []string{sdkfixture.StateType},
		PluginDir:   sdkfixture.PluginDir,
	})
	owner, err := agent.Attach(dataplane.Instance(), "owner", uint64(16*datasize.MB))
	require.NoError(t, err)
	return owner
}

// Test_NewStateObject_RefusesInvalidInput verifies that a name its field
// cannot hold and slots past the largest block are refused before the agent
// is touched.
//
// The owner has no agent, so a build that reaches for its memory panics,
// which fails the case.
func Test_NewStateObject_RefusesInvalidInput(t *testing.T) {
	cases := []struct {
		name   string
		object string
		slots  uint64
		want   error
	}{
		{
			name:   "name without room for its terminator",
			object: strings.Repeat("n", len(layout.CpObject{}.Name)),
			want:   cpconfig.ErrInvalidName,
		},
		{
			name:   "slots past the largest block",
			object: "state",
			slots:  uint64(shmalloc.MaxSize)/8 + 1,
			want:   sdkfixture.ErrInvalidArgument,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var err error
			require.NotPanics(t, func() {
				_, err = sdkfixture.NewStateObject(&agent.Agent{}, tc.object, 10, tc.slots)
			})

			require.ErrorIs(t, err, tc.want)
		})
	}
}

// Test_NewStateObject_RefusesOversizedSlots verifies that an impossible
// worker count invalidates the build and releases the earlier allocations.
func Test_NewStateObject_RefusesOversizedSlots(t *testing.T) {
	owner := newOwner(t, 1)
	free := owner.FreeSize()
	owner.Instance.Dp.WorkerCount = ^uint64(0)
	defer func() { owner.Instance.Dp.WorkerCount = 1 }()

	object, err := sdkfixture.NewStateObject(owner, "state", 10, 4)

	require.ErrorIs(t, err, sdkfixture.ErrInvalidArgument)
	require.Nil(t, object)
	require.Equal(t, free, owner.FreeSize())
}

// Test_NewStateObject_PerWorkerFieldsHoldEveryWorker verifies that the slots
// and the regions per worker of a state object hold one for each worker of
// the owner's dataplane, which the dataplane's handles trust unchecked.
func Test_NewStateObject_PerWorkerFieldsHoldEveryWorker(t *testing.T) {
	owner := newOwner(t, perWorkerWorkers)
	object, err := sdkfixture.NewStateObject(owner, "state", 10, 4)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, sdkfixture.FreeStateObject(object)) })

	state := &(*sdkfixture.ObjectConfigStateConfig)(unsafe.Pointer(object)).Body

	require.Equal(t, owner.Instance.Dp.WorkerCount, state.Workers.Workers)
	require.False(t, state.Workers.Slots.IsNil(), "no slot block")
	require.Equal(t, owner.Instance.Dp.WorkerCount, state.Regions.Workers)
	require.False(t, state.Regions.Regions.IsNil(), "no region table")
}
