//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"context"
	"reflect"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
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
		return &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: name, Permit: grant.Permit}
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

func Test_ModulePublisher_InheritedRoot(t *testing.T) {
	for _, mode := range []string{"immediate", "deferred", "cancelled"} {
		t.Run(mode, func(t *testing.T) {
			ctx := t.Context()
			dp := nativeDataplane(t)
			instance := dp.Instance()
			var interrupt context.CancelFunc
			delivery := cpconfig.WithDelivery(dp.Deliver)
			published := cpconfig.WithPublished(func() {
				if interrupt != nil {
					interrupt()
				}
			})
			require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
			attach := func() *l3b.ModulePublisher {
				t.Helper()
				return l3b.NewModulePublisher(dp.AttachAgent(t, "l3b", 16<<20), delivery, published)
			}
			p := attach()
			const name = "inherited"
			permit, err := p.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: name})
			require.NoError(t, err)
			ref := &pb.PolicyRef{Source: "test", Key: "allow"}
			_, err = p.CreateService(ctx, &pb.CreateServiceRequest{Name: name, PolicyRef: ref, Permit: permit.Permit})
			require.NoError(t, err)
			current, err := p.GetService(ctx, &pb.GetServiceRequest{Name: name})
			require.NoError(t, err)
			version := current.Page.Accepted
			_, err = p.ApplyServicePolicy(ctx, &pb.ApplyServicePolicyRequest{
				Service: &pb.ObjectRef{Name: name, Incarnation: version.Incarnation}, ExpectedToken: version.Token,
				Policy: &pb.PolicyBinding{PolicyRef: ref, Revision: "1", DenyAll: new(true)},
			})
			require.NoError(t, err)
			reader, err := instance.Pin()
			require.NoError(t, err)
			defer reader.Release()
			if mode != "deferred" {
				reader.Release()
			}
			attempt, cancel := context.WithCancel(ctx)
			defer cancel()
			if mode == "cancelled" {
				interrupt = cancel
			}
			_, err = p.DeleteService(attempt, &pb.DeleteServiceRequest{Name: name, ExpectedToken: version.Token})
			require.NoError(t, err)
			if mode == "cancelled" {
				require.ErrorIs(t, attempt.Err(), context.Canceled)
				interrupt = nil
				require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
			}
			reader.Release()
			for _, entry := range instance.Agents() {
				if entry.Name == "l3b" {
					require.Zero(t, entry.Superseded)
				}
			}
			permit, err = p.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: name})
			require.NoError(t, err)
			created, err := p.CreateService(ctx, &pb.CreateServiceRequest{Name: name, PolicyRef: ref, Permit: permit.Permit})
			require.NoError(t, err)
			require.NotEqual(t, version.Incarnation, created.Accepted.Incarnation)
		})
	}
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
	created, err := previous.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: name, Permit: permit.Permit})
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
	request := &pb.GetServiceRequest{Name: name}
	_, err = previous.DeleteService(ctx, &pb.DeleteServiceRequest{Name: name, ExpectedToken: created.Accepted.Token})
	require.NoError(t, err)
	second, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	retained := func() int {
		for _, entry := range instance.Agents() {
			if entry.Name == "l3b" {
				return entry.Superseded
			}
		}
		return -1
	}
	require.Equal(t, 1, retained())
	next := l3b.NewModulePublisher(second, delivery)
	require.NoError(t, next.AvailabilityError())
	_, err = next.GetService(ctx, request)
	require.Equal(t, codes.NotFound, status.Code(err))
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
}
