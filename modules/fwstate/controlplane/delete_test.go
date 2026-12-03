package fwstate_test

import (
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	fwstate "github.com/yanet-platform/yanet2/modules/fwstate/controlplane"
	"github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatepb/v1"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
)

const (
	deleteTestCPMemory = 64 * datasize.MB
	deleteTestAgentMem = 16 * datasize.MB
	fwstateModuleType  = "fwstate"
)

// testDataplane is a one-worker dataplane the tests publish to through
// their agent.
type testDataplane struct {
	*nativetest.Dataplane
}

// deliver returns the option that hands a publication to the worker.
func (m *testDataplane) deliver() cpconfig.UpdateOption {
	return cpconfig.WithDelivery(m.Deliver)
}

// newDeleteTestHarness returns a one-worker dataplane loading the modules,
// the plain device and both map types, and the agent of the name attached
// to it.
func newDeleteTestHarness(
	testingTB testing.TB,
	modules []string,
	agentName string,
) (*testDataplane, *agent.Agent) {
	testingTB.Helper()

	dataplane := nativetest.NewDataplane(testingTB, nativetest.Config{
		CPMemory:    uint64(deleteTestCPMemory),
		Devices:     []string{"port0"},
		Modules:     modules,
		DeviceTypes: []string{"plain"},
		ObjectTypes: []string{"fwstate_map_v4", "fwstate_map_v6"},
	})
	owner, err := agent.Attach(dataplane.Instance(), agentName, uint64(deleteTestAgentMem))
	require.NoError(testingTB, err)

	return &testDataplane{Dataplane: dataplane}, owner
}

// newTestService returns a fwstate service publishing through the agent
// to the dataplane.
func newTestService(
	dataplane *testDataplane,
	owner *agent.Agent,
	options ...fwstate.Option,
) *fwstate.FWStateService {
	return fwstate.NewFWStateService(fwstate.NewBackend(owner, dataplane.deliver()), options...)
}

// isPublished reports whether the published generation holds the module
// config of the type and name.
func isPublished(testingTB testing.TB, owner *agent.Agent, moduleType, moduleName string) bool {
	testingTB.Helper()
	generation, err := owner.Instance.Pin()
	require.NoError(testingTB, err)
	defer generation.Release()
	return generation.LookupModule(moduleType, moduleName) != nil
}

// fwstateTestMaps owns a published pair of fwstate-map objects a module
// config links by name.
type fwstateTestMaps struct {
	name string
	v4   *fwstatemapshm.Map
	v6   *fwstatemapshm.Map
}

func (m fwstateTestMaps) v4Name() string { return m.name + "-v4" }
func (m fwstateTestMaps) v6Name() string { return m.name + "-v6" }

// newFWStateTestMaps publishes one v4 and one v6 map object pair under
// name+"-v4"/name+"-v6" with the given first-layer index size.
func newFWStateTestMaps(
	testingTB testing.TB,
	dataplane *testDataplane,
	owner *agent.Agent,
	name string,
	indexSize uint32,
) fwstateTestMaps {
	testingTB.Helper()

	newMap := func(kind fwstatemapshm.Kind) *fwstatemapshm.Map {
		testingTB.Helper()

		mapObject, err := fwstatemapshm.NewMap(owner, name+"-"+kind.String(), kind, fwstatemapshm.Config{IndexSize: indexSize, ExtraBucketCount: 64, WorkerCount: 1})
		require.NoError(testingTB, err)
		require.NoError(testingTB, cpconfig.UpdateObjects(owner.Instance, []*layout.CpObject{mapObject.Object()}, dataplane.deliver()))
		return mapObject
	}

	return fwstateTestMaps{
		name: name,
		v4:   newMap(fwstatemapshm.KindV4),
		v6:   newMap(fwstatemapshm.KindV6),
	}
}

// newACLDeleteTestConfig builds an empty ACL config of the name natively
// through the agent, freed when the test ends.
func newACLDeleteTestConfig(
	testingTB testing.TB,
	owner *agent.Agent,
	name string,
) *layout.CpModule {
	testingTB.Helper()

	config, err := aclshm.NewConfig(owner, name, nil, "", "")
	require.NoError(testingTB, err)
	testingTB.Cleanup(func() { _ = aclshm.FreeConfig(config) })

	return config
}

func TestFWStateDeleteKeepsSameNamedACLConfig(t *testing.T) {
	const configName = "shared-name"

	harness, agent := newDeleteTestHarness(t, []string{"acl", "fwstate"}, "acl")
	aclConfig := newACLDeleteTestConfig(t, agent, configName)
	require.NoError(t, cpconfig.UpdateModules(
		agent.Instance,
		[]*layout.CpModule{aclConfig},
		harness.deliver(),
	))
	maps := newFWStateTestMaps(t, harness, agent, configName, 1024)

	service := newTestService(harness, agent)
	_, err := service.UpdateConfig(t.Context(), validDeleteTestUpdateRequest(
		configName, maps.v4Name(), maps.v6Name(),
	))
	require.NoError(t, err)

	_, err = service.DeleteConfig(t.Context(), &fwstatepb.DeleteConfigRequest{
		Name: configName,
	})
	require.NoError(t, err)

	require.True(t, isPublished(t, agent, "acl", configName))
	require.False(t, isPublished(t, agent, fwstateModuleType, configName))
}

// TestFWStateDeleteReferencedConfigRefused checks that deleting a config a
// chain still references fails with FailedPrecondition and keeps it published.
func TestFWStateDeleteReferencedConfigRefused(t *testing.T) {
	const configName = "fwstate-referenced"

	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, "fwstate-referenced")
	maps := newFWStateTestMaps(t, harness, agent, configName, 1024)
	service := newTestService(harness, agent)
	_, err := service.UpdateConfig(t.Context(), validDeleteTestUpdateRequest(
		configName, maps.v4Name(), maps.v6Name(),
	))
	require.NoError(t, err)

	require.NoError(t, cpconfig.UpdateFunctions(agent.Instance, []cpconfig.FunctionConfig{{
		Name: "function0",
		Chains: []cpconfig.FunctionChainConfig{{
			Weight: 1,
			Chain: cpconfig.ChainConfig{
				Name:    "chain0",
				Modules: []cpconfig.ChainModuleConfig{{Type: fwstateModuleType, Name: configName}},
			},
		}},
	}}, harness.deliver()))
	require.NoError(t, cpconfig.UpdatePipelines(agent.Instance, []cpconfig.PipelineConfig{{
		Name:      "pipeline0",
		Functions: []string{"function0"},
	}}, harness.deliver()))
	device, err := cpconfig.NewPlainDevice(agent, cpconfig.DeviceConfig{
		Name:  "port0",
		Input: []cpconfig.DevicePipelineConfig{{Name: "pipeline0", Weight: 1}},
	})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(agent.Instance, []*layout.CpDevice{device}, harness.deliver()))

	_, err = service.DeleteConfig(t.Context(), &fwstatepb.DeleteConfigRequest{Name: configName})
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.True(t, isPublished(t, agent, fwstateModuleType, configName))
}

// TestFWStateUpdateUnknownMapNameRejected checks that an update naming a
// map object that is not published fails with FailedPrecondition carrying
// the C-side generation-install error naming the object, and that nothing
// is published by the failed update.
func TestFWStateUpdateUnknownMapNameRejected(t *testing.T) {
	const configName = "fwstate-unknown-map"

	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, "fwstate-unknown-map")
	maps := newFWStateTestMaps(t, harness, agent, "maps", 1024)
	service := newTestService(harness, agent)

	request := validDeleteTestUpdateRequest(configName, maps.v4Name(), maps.v6Name())
	request.MapNameV6 = new("no-such-map")

	_, err := service.UpdateConfig(t.Context(), request)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Contains(t, err.Error(), "no-such-map")
	require.Contains(t, err.Error(), "linked object")

	_, err = service.ShowConfig(t.Context(), &fwstatepb.ShowConfigRequest{Name: configName})
	require.Equal(t, codes.NotFound, status.Code(err))
}

func TestDeleteModuleConfigUsesRegisteredType(t *testing.T) {
	const configName = "fwstate-config"

	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, "fwstate-agent-instance")
	maps := newFWStateTestMaps(t, harness, agent, configName, 1024)
	backend := fwstate.NewBackend(agent, harness.deliver())
	config, err := backend.NewConfig(
		configName,
		validDeleteTestUpdateRequest(configName, maps.v4Name(), maps.v6Name()).SyncConfig,
		maps.v4Name(),
		maps.v6Name(),
	)
	require.NoError(t, err)
	t.Cleanup(func() { _ = config.Free() })
	_, err = backend.Update(configName, config)
	require.NoError(t, err)

	require.NoError(t, backend.Delete(configName))
	require.False(t, isPublished(t, agent, fwstateModuleType, configName))
}

func validDeleteTestUpdateRequest(name, fw4MapName, fw6MapName string) *fwstatepb.UpdateConfigRequest {
	addr := func() *commonpb.IPv6Address {
		return commonpb.NewIPv6Address([16]byte{1, 2, 3, 4, 5, 6, 7, 8, 9, 10, 11, 12, 13, 14, 15, 16})
	}
	return &fwstatepb.UpdateConfigRequest{
		Name:      name,
		MapNameV4: new(fw4MapName),
		MapNameV6: new(fw6MapName),
		SyncConfig: &fwstatepb.SyncConfig{
			Endpoints: []*fwstatepb.SyncEndpoint{{
				SrcAddr: addr(),
				DstAddr: addr(),
				Port:    proto.Uint32(9999),
			}},
		},
	}
}
