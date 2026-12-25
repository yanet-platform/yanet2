//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"crypto/sha256"
	"fmt"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_ModulePublisher_ObjectStorageAlias verifies that a cross-worker link
// hides incomplete totals only for the affected virtual service.
func Test_ModulePublisher_ObjectStorageAlias(t *testing.T) {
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
	names := []string{"target", "neighbor"}
	bindings := &pb.BindingList{}
	for idx, name := range names {
		service := &pb.VirtualService{
			Name:            name,
			Parent:          &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation},
			Key:             &pb.VsKey{Vip: []byte{192, 0, 2, byte(20 + idx)}, Port: new(uint32(80))},
			Scheduler:       pb.Scheduler_SCHEDULER_HASH.Enum(),
			Ops:             new(true),
			MaxSessionSlots: new(uint32(1024)),
			SourceBaseIpv4:  []byte{192, 0, 2, 30},
			Reals:           &pb.RealList{Members: []*pb.Real{{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, 1}}}}},
		}
		created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
			Vs:                  service,
			Permit:              permit(pb.Kind_KIND_VIRTUAL_SERVICE, name),
			InitialSessionSlots: new(uint32(64)),
		})
		require.NoError(t, err)
		bindings.Members = append(bindings.Members, &pb.ObjectRef{Name: name, Incarnation: created.Accepted.Incarnation})
	}
	_, err = publisher.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{
		Config: &pb.ModuleConfig{Name: "test", Services: checkedService(t, publisher, &pb.ObjectRef{Name: "parent", Incarnation: parent.Accepted.Incarnation}, bindings.Members...)},
		Permit: permit(pb.Kind_KIND_MODULE_CONFIG, "test"),
	})
	require.NoError(t, err)
	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	roots := unsafe.Slice(generation.Gen.ConfigGenEctxs.Get(), generation.Gen.ConfigGenEctxCount)
	require.Len(t, roots, 2)
	read := func(t *testing.T, name string) *pb.VsStatusPage {
		t.Helper()
		response, err := publisher.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: name})
		require.NoError(t, err)
		require.True(t, response.Page.End.Complete)
		require.Len(t, response.Page.Reals, 1)
		require.Len(t, response.Page.Groups, 2)
		return response.Page
	}
	var baseline [2]*pb.VsStatusPage
	var target [2]*layout.CounterStorage
	var registered, execution *shm.Ptr[layout.CounterStorage]
	for idx, name := range names {
		key := fmt.Sprintf("vs-%x", sha256.Sum256([]byte(name)))
		object := generation.LookupObject(objectshm.VirtualServiceObjectType, key)
		require.NotNil(t, object)
		real := read(t, name).Reals[0].Real
		factor := uint64(idx + 1)
		for worker := range roots {
			root := roots[worker].Get()
			storage := cpconfig.LookupObjectStorage(root, objectshm.VirtualServiceObjectType, key)
			require.NotNil(t, storage)
			require.Same(t, &object.CounterRegistry, storage.Registry.Get())
			if idx == 0 {
				target[worker] = storage
			}
			if idx == 0 && worker == 1 {
				registry := root.CounterStorageRegistry.Get()
				items := unsafe.Slice(registry.Items.Get(), registry.Count)
				for entry := range items {
					if items[entry].Storage.Get() == storage {
						require.Nil(t, registered)
						registered = &items[entry].Storage
					}
				}
				objects := unsafe.Slice(root.Objects.Get(), root.ObjectCount)
				for entry := range objects {
					if view := objects[entry].Get(); view != nil && view.CpObject.Get() == object {
						require.Nil(t, execution)
						require.EqualValues(t, worker, view.WorkerIdx)
						execution = &view.CounterStorage
					}
				}
			}
			registry := storage.Registry.Get()
			handles := unsafe.Slice(storage.CounterValueHandles.Get(), registry.Count)
			packets := factor * []uint64{3, 7}[worker]
			for metric, bytes := range map[string]uint64{"incoming": 60, fmt.Sprintf("real/%x", real.Incarnation): 80} {
				index := cpconfig.LookupCounter(registry, metric)
				require.Less(t, index, registry.Count)
				pair := (*[2]uint64)(unsafe.Pointer(handles[index].Get()))
				require.NotNil(t, pair)
				require.Zero(t, *pair)
				atomic.StoreUint64(&pair[0], packets)
				atomic.StoreUint64(&pair[1], packets*bytes)
			}
		}
		baseline[idx] = read(t, name)
		for groupIndex, group := range baseline[idx].Groups {
			require.Equal(t, pb.Availability_AVAILABILITY_AVAILABLE, group.Availability)
			require.NotEmpty(t, group.AccumulationId)
			require.NotEmpty(t, group.Values)
			require.Equal(t, []string{"incoming", "forwarded"}[groupIndex], group.Values[0].Metric)
			require.Equal(t, new(10*factor), group.Values[0].Packets)
			require.Equal(t, new([]uint64{600, 800}[groupIndex]*factor), group.Values[0].Bytes)
		}
	}
	require.NotSame(t, target[0], target[1])
	require.NotNil(t, registered)
	require.NotNil(t, execution)
	require.NotSame(t, registered, execution)
	t.Run("value_handle", func(t *testing.T) {
		registry := target[0].Registry.Get()
		index := cpconfig.LookupCounter(registry, "incoming")
		require.Less(t, index, registry.Count)
		link := &unsafe.Slice(target[1].CounterValueHandles.Get(), registry.Count)[index]
		defer link.Set(link.Get())
		link.Set(unsafe.Slice(target[0].CounterValueHandles.Get(), registry.Count)[index].Get())
		damaged := read(t, names[0])
		require.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, damaged.Groups[0].Availability)
		require.Empty(t, damaged.Groups[0].Values)
		require.Empty(t, damaged.Groups[0].AccumulationId)
		require.True(t, proto.Equal(baseline[0].Groups[1], damaged.Groups[1]))
		require.True(t, proto.Equal(baseline[1], read(t, names[1])))
	})
	for _, tc := range []struct {
		name string
		link *shm.Ptr[layout.CounterStorage]
	}{{"registry", registered}, {"object_context", execution}, {"both", registered}} {
		t.Run(tc.name, func(t *testing.T) {
			require.Same(t, target[1], tc.link.Get())
			func() {
				// No worker rounds or publications while these links disagree.
				defer tc.link.Set(target[1])
				tc.link.Set(target[0])
				if tc.name == "both" {
					defer execution.Set(target[1])
					execution.Set(target[0])
				} else {
					require.NotSame(t, registered.Get(), execution.Get())
				}
				damaged := read(t, names[0])
				for idx, group := range damaged.Groups {
					assert.Equal(t, baseline[0].Groups[idx].SemanticId, group.SemanticId)
					assert.Equal(t, baseline[0].VsState.Publication, group.Provenance)
					assert.Equal(t, pb.Availability_AVAILABILITY_UNAVAILABLE, group.Availability)
					assert.Empty(t, group.Values)
					assert.Empty(t, group.AccumulationId)
				}
				require.True(t, proto.Equal(baseline[1], read(t, names[1])))
			}()
			require.Same(t, target[1], registered.Get())
			require.Same(t, target[1], execution.Get())
			require.Same(t, generation.Gen, instance.Cp.CpConfigGen.Load())
			for idx, name := range names {
				require.True(t, proto.Equal(baseline[idx], read(t, name)))
			}
		})
	}
}
