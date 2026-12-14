//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

func Test_ModulePublisher_SuccessorIsolation(t *testing.T) {
	ctx := t.Context()
	dp := nativeDataplane(t)
	instance := dp.Instance()
	delivery := cpconfig.WithDelivery(dp.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	attach := func() *l3b.ModulePublisher {
		t.Helper()
		owner, err := agent.Attach(instance, "l3b", 16<<20)
		require.NoError(t, err)
		return l3b.NewModulePublisher(owner, delivery)
	}
	prepare := func(p *l3b.ModulePublisher, name string) *pb.CreateServiceRequest {
		t.Helper()
		grant, err := p.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: name})
		require.NoError(t, err)
		return &pb.CreateServiceRequest{Name: name, Permit: grant.Permit}
	}
	previous := attach()
	old := prepare(previous, "pending")
	created, err := previous.CreateService(ctx, prepare(previous, "retired"))
	require.NoError(t, err)
	reader, err := instance.Pin()
	require.NoError(t, err)
	defer reader.Release()
	_, err = previous.DeleteService(ctx, &pb.DeleteServiceRequest{Name: "retired", ExpectedToken: created.Accepted.Token})
	require.NoError(t, err)
	current := attach()
	// Release the predecessor's arena before the successor runs write cleanup.
	reader.Release()
	for _, method := range []string{"Attach", "Factory"} {
		_, exposed := reflect.TypeOf(previous).MethodByName(method)
		require.False(t, exposed, "live publisher exposes %s", method)
	}
	before := instance.Cp.CpConfigGen.Load()
	_, err = current.CreateService(ctx, old)
	require.Equal(t, codes.Aborted, status.Code(err))
	require.Same(t, before, instance.Cp.CpConfigGen.Load())
	fresh, err := current.CreateService(ctx, prepare(current, old.Name))
	require.NoError(t, err)
	_, err = previous.CreateService(ctx, old)
	require.Equal(t, codes.Unavailable, status.Code(err))
	read, err := current.GetService(ctx, &pb.GetServiceRequest{Name: old.Name})
	require.NoError(t, err)
	require.Equal(t, fresh.Accepted.Token, read.Page.Accepted.Token)
}

// Test_ModulePublisher_OwnerLifetime verifies that a retired publisher stays
// readable to its pinned readers without regaining publication authority.
func Test_ModulePublisher_OwnerLifetime(t *testing.T) {
	ctx := t.Context()
	dataplane := nativeDataplaneWorkers(t, 2)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	first, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	previous := l3b.NewModulePublisher(first, delivery)
	const name = "retained"
	permit, err := previous.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: name})
	require.NoError(t, err)
	created, err := previous.CreateService(ctx, &pb.CreateServiceRequest{Name: name, Permit: permit.Permit})
	require.NoError(t, err)
	reader, err := instance.Pin()
	require.NoError(t, err)
	defer reader.Release()
	var key string
	for _, entry := range reader.Objects() {
		if entry.Type == objectshm.VirtualServiceObjectType {
			key = entry.Name
		}
	}
	require.NotEmpty(t, key)
	second, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	require.EqualValues(t, 1, atomic.LoadUint32(&first.Agent.Superseded))
	retained := func() int {
		for _, entry := range instance.Agents() {
			if entry.Name == "l3b" {
				return entry.Superseded
			}
		}
		return -1
	}
	require.Equal(t, 1, retained())
	t.Run("restoring the predecessor does not undo revocation", func(t *testing.T) {
		// Model just the C removal splice. Both attachments stay live and the
		// registry is restored before unlocking, even on an assertion failure.
		control := instance.Cp
		shm.LockSpin(&control.AgentLock.Locked)
		defer shm.UnlockSpin(&control.AgentLock.Locked)
		require.Same(t, first.Agent, second.Agent.Prev.Get())
		require.True(t, agent.IsCurrent(control, second))
		require.False(t, agent.IsCurrent(control, first))
		registry := control.AgentRegistry.Get()
		slots := registry.Agents(int(registry.Count))
		for idx := range slots {
			if slots[idx].Get() == second.Agent {
				defer slots[idx].Set(second.Agent)
				slots[idx].Set(second.Agent.Prev.Get())
				require.Same(t, first.Agent, slots[idx].Get())
				require.False(t, agent.IsCurrent(control, first))
				return
			}
		}
		t.Fatal("successor slot missing")
	})
	current := l3b.NewModulePublisher(second, delivery)
	request := &pb.GetServiceRequest{Name: name}
	read, err := current.GetService(ctx, request)
	require.NoError(t, err)
	require.Equal(t, created.Accepted.Incarnation, read.Page.Accepted.Incarnation)
	require.NotEqual(t, created.Accepted.Token, read.Page.Accepted.Token)
	_, err = current.DeleteService(ctx, &pb.DeleteServiceRequest{Name: name, ExpectedToken: read.Page.Accepted.Token})
	require.NoError(t, err)
	require.NotSame(t, reader.Gen, instance.Cp.CpConfigGen.Load())
	require.Equal(t, 1, retained())
	// Only the old reader still owns a reference to the removed service.
	object := reader.LookupObject(objectshm.VirtualServiceObjectType, key)
	require.NotNil(t, object)
	require.Same(t, first.Agent, object.Entity.Agent.Get())
	require.Positive(t, atomic.LoadUint64(&first.Agent.LoadedEntityCount))
	stale, err := previous.GetService(ctx, request)
	require.Equal(t, codes.Unavailable, status.Code(err))
	require.Nil(t, stale)
	snapshot := instance.Agents()
	reader.Release()
	require.Equal(t, 0, retained())
	for _, entry := range snapshot {
		if entry.Name == "l3b" {
			require.Len(t, entry.Instances, 2)
			require.EqualValues(t, 16<<20, entry.Instances[1].MemoryLimit)
		}
	}
	_, err = current.GetService(ctx, request)
	require.Equal(t, codes.NotFound, status.Code(err))
}
