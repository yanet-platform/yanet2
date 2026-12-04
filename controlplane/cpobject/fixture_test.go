//go:build linux && (amd64 || arm64)

package cpobject_test

import (
	"testing"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// ringType is the object type of the tests' objects, which the helper
// loads without a plugin.
const ringType = "ring"

// dataplane loads blackhole modules and rings.
type dataplane struct {
	*nativetest.Dataplane
}

// newDataplane starts one worker with object types used by lifetime tests.
func newDataplane(t *testing.T) *dataplane {
	t.Helper()

	return &dataplane{Dataplane: nativetest.NewDataplane(t, nativetest.Config{
		Modules:     []string{"blackhole"},
		DeviceTypes: []string{"plain"},
		ObjectTypes: []string{ringType},
	})}
}

// attach attaches an agent of 16 MB under the name.
func (m *dataplane) attach(t *testing.T, name string) *agent.Agent {
	t.Helper()

	owner, err := agent.Attach(m.Instance(), name, uint64(16*datasize.MB))
	require.NoError(t, err)
	return owner
}

// deliver returns the option that hands each publication to the
// dataplane's workers.
func (m *dataplane) deliver() cpconfig.UpdateOption {
	return cpconfig.WithDelivery(m.Deliver)
}

// publishObject builds a ring object of the name in the agent's memory and
// publishes it.
func (m *dataplane) publishObject(t *testing.T, owner *agent.Agent, name string) *layout.CpObject {
	t.Helper()

	object := (*layout.CpObject)(shmalloc.ContextAlloc(&owner.Agent.MemoryContext, unsafe.Sizeof(layout.CpObject{})))
	require.NotNil(t, object)
	require.NoError(t, cpconfig.InitObject(object, owner, ringType, name))
	require.NoError(t, cpconfig.UpdateObjects(m.Instance(), []*layout.CpObject{object}, m.deliver()))
	return object
}

// publishModule builds a blackhole module of the name linking the ring
// objects of the names and publishes it.
func (m *dataplane) publishModule(t *testing.T, owner *agent.Agent, name string, objects ...string) {
	t.Helper()

	module, err := cpconfig.NewBlackhole(owner, name)
	require.NoError(t, err)
	for _, object := range objects {
		_, err := cpconfig.LinkObject(module, ringType, object)
		require.NoError(t, err)
	}
	require.NoError(t, cpconfig.UpdateModules(m.Instance(), []*layout.CpModule{module}, m.deliver()))
}
