//go:build linux && (amd64 || arm64)

package nat64shm_test

import (
	"encoding/binary"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64config"
	"github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64shm"
)

// nat64Dataplane is a dataplane whose device port0 runs the configuration
// nat64-0 of the agent "owner" on its input.
type nat64Dataplane struct {
	*nativetest.Dataplane
	owner *agent.Agent
}

// newNAT64Dataplane returns a one-worker dataplane of port0 knowing the
// nat64 and forward modules, with the agent "owner" attached and nothing
// published.
func newNAT64Dataplane(t testing.TB) *nat64Dataplane {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Devices:     []string{"port0"},
		Modules:     []string{"nat64", "forward"},
		DeviceTypes: []string{"plain"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "owner", uint64(8*datasize.MB))
	require.NoError(t, err)
	return &nat64Dataplane{Dataplane: dataplane, owner: owner}
}

// deliver returns the option that hands a publication to the dataplane's
// worker.
func (m *nat64Dataplane) deliver() cpconfig.UpdateOption {
	return cpconfig.WithDelivery(m.Deliver)
}

// publish publishes a nat64 configuration of the name built of the config
// and returns it.
func (m *nat64Dataplane) publish(t *testing.T, name string, config nat64config.Config) *layout.CpModule {
	t.Helper()
	module, err := nat64shm.NewConfig(m.owner, name, config)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(m.Instance(), []*layout.CpModule{module}, m.deliver()))
	return module
}

// publishTopology publishes port0 running nat64-0 on its input and an
// empty pipeline on its output.
func (m *nat64Dataplane) publishTopology(t *testing.T) {
	t.Helper()
	instance := m.Instance()
	require.NoError(t, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{
		Name: "nat64",
		Chains: []cpconfig.FunctionChainConfig{{
			Chain:  cpconfig.ChainConfig{Name: "nat64", Modules: []cpconfig.ChainModuleConfig{{Type: "nat64", Name: "nat64-0"}}},
			Weight: 1,
		}},
	}}, m.deliver()))
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{
		{Name: "nat64", Functions: []string{"nat64"}},
		{Name: "port0_out"},
	}, m.deliver()))
	device, err := cpconfig.NewPlainDevice(m.owner, cpconfig.DeviceConfig{
		Name:   "port0",
		Input:  []cpconfig.DevicePipelineConfig{{Name: "nat64", Weight: 1}},
		Output: []cpconfig.DevicePipelineConfig{{Name: "port0_out", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(instance, []*layout.CpDevice{device}, m.deliver()))
}

// malformedFrame returns an ICMPv6 error from the first mapping's IPv6
// address to the prefix's synthesis of 192.0.2.34, quoting an IPv6 packet
// of four bytes of UDP header, which the translation drops as malformed.
func malformedFrame(config nat64config.Config) []byte {
	source := config.Mappings[0].IPv6.As16()
	var destination [16]byte
	copy(destination[:], config.Prefixes[0][:])
	copy(destination[12:], []byte{192, 0, 2, 34})

	quoted := binary.BigEndian.AppendUint32(nil, 0x60000000)
	quoted = binary.BigEndian.AppendUint16(quoted, 4)
	quoted = append(quoted, 17, 64)
	quoted = append(quoted, destination[:]...)
	quoted = append(quoted, source[:]...)
	quoted = append(quoted, 0, 53, 0, 53)

	frame := []byte{0xff, 0xff, 0xff, 0xff, 0xff, 0xff, 0x02, 0, 0, 0, 0, 0, 0x86, 0xdd}
	frame = binary.BigEndian.AppendUint32(frame, 0x60000000)
	frame = binary.BigEndian.AppendUint16(frame, uint16(8+len(quoted)))
	frame = append(frame, 58, 64)
	frame = append(frame, source[:]...)
	frame = append(frame, destination[:]...)
	frame = append(frame, 1, 0, 0, 0, 0, 0, 0, 0)
	return append(frame, quoted...)
}

// Test_MalformedPackets_ReadsPublishedConfig verifies that the count is
// the one the dataplane keeps in the nat64 configuration the instance
// publishes under the name, and starts again from zero once a replace
// publishes another.
func Test_MalformedPackets_ReadsPublishedConfig(t *testing.T) {
	dataplane := newNAT64Dataplane(t)
	config := configOfSizes(1, 1)
	dataplane.publish(t, "nat64-0", config)
	dataplane.publishTopology(t)

	result, err := dataplane.Round(0, 0, malformedFrame(config), malformedFrame(config))
	require.NoError(t, err)
	require.Len(t, result.Drop, 2, "the malformed frames are dropped")

	count, err := nat64shm.MalformedPackets(dataplane.Instance(), "nat64-0")
	require.NoError(t, err)
	require.EqualValues(t, 2, count, "the count of the published configuration")

	dataplane.publish(t, "nat64-0", config)
	count, err = nat64shm.MalformedPackets(dataplane.Instance(), "nat64-0")
	require.NoError(t, err)
	require.Zero(t, count, "the count of the replacing configuration")
}

// Test_MalformedPackets_RefusesUnpublishedName verifies that a name the
// instance publishes no nat64 configuration under is not found.
func Test_MalformedPackets_RefusesUnpublishedName(t *testing.T) {
	dataplane := newNAT64Dataplane(t)
	dataplane.publish(t, "nat64-0", configOfSizes(1, 1))
	forward, err := forwardshm.NewConfig(
		dataplane.owner, "forward-only", []forwardshm.ForwardRule{{VlanRanges: filter.VlanRanges{{To: 4095}}, Target: "port0", Counter: "forward-only"}},
	)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), []*layout.CpModule{forward}, dataplane.deliver()))

	for _, tc := range []struct {
		name   string
		module string
	}{
		{name: "absent name", module: "missing"},
		{name: "name of another module type", module: "forward-only"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			count, err := nat64shm.MalformedPackets(dataplane.Instance(), tc.module)

			require.ErrorIs(t, err, cpconfig.ErrNotFound)
			require.Zero(t, count)
		})
	}
}

// Test_UpdateModules_RefusesSlicePastItsExtents verifies that the dataplane
// refuses a configuration when any one of its trees
// is longer than its extents hold.
func Test_UpdateModules_RefusesSlicePastItsExtents(t *testing.T) {
	dataplane := newNAT64Dataplane(t)
	module, err := nat64shm.NewConfig(dataplane.owner, "nat64-0", configOfSizes(5, 9))
	require.NoError(t, err)

	dataplane.RequireModuleSliceChecks(t, dataplane.owner, module, 3)
}

// Benchmark_UpdateModules measures building and publishing a nat64
// configuration of one prefix and 4,096 mappings over the one it replaces;
// each replaced build is freed outside the measurement.
func Benchmark_UpdateModules(b *testing.B) {
	b.ReportAllocs()
	config := configOfSizes(1, 4096)
	dataplane := newNAT64Dataplane(b)
	instance := dataplane.Instance()
	var replaced *layout.CpModule
	for b.Loop() {
		module, err := nat64shm.NewConfig(dataplane.owner, "nat64-0", config)
		require.NoError(b, err)
		require.NoError(b, cpconfig.UpdateModules(instance, []*layout.CpModule{module}, dataplane.deliver()))
		b.StopTimer()
		if replaced != nil {
			require.NoError(b, nat64shm.FreeConfig(replaced))
		}
		replaced = module
		b.StartTimer()
	}
	require.NoError(b, cpconfig.DeleteModule(instance, "nat64", "nat64-0", dataplane.deliver()))
	require.NoError(b, nat64shm.FreeConfig(replaced))
}
