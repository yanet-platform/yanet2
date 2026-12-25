//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"crypto/sha256"
	"fmt"
	"slices"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_ModulePublisher_CounterNameBoundary keeps independent groups readable
// when a counter name or its string index cannot be resolved.
func Test_ModulePublisher_CounterNameBoundary(t *testing.T) {
	ctx := t.Context()
	dataplane := nativeDataplaneWorkers(t, 2)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	publisher := l3b.NewModulePublisher(owner, delivery)
	permit := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: "parent", Permit: permit(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
	service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
	require.NoError(t, err)
	service.Parent.Incarnation = parent.Accepted.Incarnation
	service.MaxSessionSlots = new(uint32(1024))
	created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
		Vs:                  service,
		Permit:              permit(pb.Kind_KIND_VIRTUAL_SERVICE, service.Name),
		InitialSessionSlots: new(uint32(64)),
	})
	require.NoError(t, err)
	reference := &pb.ObjectRef{Name: service.Name, Incarnation: created.Accepted.Incarnation}
	_, err = publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Services: checkedService(t, publisher, service.Parent, reference)},
		Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test"),
	})
	require.NoError(t, err)
	nativePipeline(t, dataplane)
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	object := generation.LookupObject(objectshm.VirtualServiceObjectType, fmt.Sprintf("vs-%x", sha256.Sum256([]byte(service.Name))))
	module := generation.LookupModule("l3b", "test")
	require.NotNil(t, object)
	require.NotNil(t, module)
	read := func(t *testing.T) [2][]*pb.CounterGroup {
		t.Helper()
		virtual, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: service.Name})
		require.NoError(t, err)
		publication, err := publisher.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
		require.NoError(t, err)
		require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, publication.Page.Adoption)
		require.Equal(t, virtual.Page.VsState.Publication, publication.Page.TargetPublication)
		require.Len(t, virtual.Page.Groups, 3)
		require.Len(t, publication.Page.Groups, 3)
		return [2][]*pb.CounterGroup{virtual.Page.Groups, publication.Page.Groups}
	}
	baseline := read(t)
	for _, groups := range baseline {
		for _, group := range groups {
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
			require.NotEmpty(t, group.Values)
			require.NotEmpty(t, group.AccumulationId)
		}
	}
	check := func(t *testing.T, affected int, all bool) {
		t.Helper()
		for source, groups := range read(t) {
			for idx, group := range groups {
				before := baseline[source][idx]
				if source != affected || (!all && idx != 0) {
					require.Truef(t, proto.Equal(before, group), "changed neighbor %s", before.SemanticId)
					continue
				}
				require.Equal(t, before.SemanticId, group.SemanticId)
				require.Equal(t, before.Provenance, group.Provenance)
				require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, group.Availability)
				require.Empty(t, group.Values)
				require.Empty(t, group.AccumulationId)
			}
		}
	}
	for source, counters := range []*layout.CounterRegistry{&object.CounterRegistry, &module.CounterRegistry} {
		metric := []string{"incoming", "rx"}[source]
		t.Run(metric, func(t *testing.T) {
			index := &counters.StrIndex
			values := unsafe.Slice(index.Values.Get(), index.Capacity)
			position := cpconfig.LookupCounter(counters, metric)
			require.Less(t, position, counters.Count)
			slot := slices.Index(values, uint32(position))
			require.GreaterOrEqual(t, slot, 0)
			// Keep the probe chain intact for other names in the same cluster.
			t.Run("missing_metric", func(t *testing.T) {
				defer func() { values[slot] = uint32(position) }()
				values[slot] = uint32((position + 1) % counters.Count)
				require.Equal(t, layout.CounterInvalid, cpconfig.LookupCounter(counters, metric))
				check(t, source, false)
			})
			check(t, -1, false)
			t.Run("short_index", func(t *testing.T) {
				size := index.Size
				defer func() { index.Size = size }()
				index.Size = 0
				check(t, source, true)
			})
			check(t, -1, false)
			t.Run("missing_slots", func(t *testing.T) {
				defer index.Values.Set(index.Values.Get())
				index.Values.Set(nil)
				require.NotPanics(t, func() { check(t, source, true) })
			})
			check(t, -1, false)
			t.Run("outside_names", func(t *testing.T) {
				defer func() { values[slot] = uint32(position) }()
				values[slot] = uint32(counters.NameChunkCount * layout.CounterNameChunkLen)
				require.NotPanics(t, func() {
					require.Equal(t, layout.CounterInvalid, cpconfig.LookupCounter(counters, metric))
					groups := read(t)
					group := groups[source][0]
					require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, group.Availability)
					require.Empty(t, group.Values)
					require.Empty(t, group.AccumulationId)
					for idx, neighbor := range groups[1-source] {
						require.True(t, proto.Equal(baseline[1-source][idx], neighbor))
					}
				})
			})
			check(t, -1, false)
			require.Same(t, generation.Gen, instance.Cp.CpConfigGen.Load())
		})
	}
}
