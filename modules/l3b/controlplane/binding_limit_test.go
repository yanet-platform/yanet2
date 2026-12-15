package l3b_test

import (
	"bytes"
	"strings"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_ModulePublisher_BindingLimit verifies that unlinked services share one
// budget across owners and schedulers, charging only the replacement at the limit.
func Test_ModulePublisher_BindingLimit(t *testing.T) {
	dataplane := nativeDataplane(t)
	instance := dataplane.Instance()
	delivery := cpconfig.WithDelivery(dataplane.Deliver)
	require.NoError(t, cpconfig.UpdateModules(instance, nil, delivery))
	owner, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	publisher := l3b.NewModulePublisher(owner, delivery)
	ctx := t.Context()
	prepare := func(kind pb.Kind, name string) []byte {
		t.Helper()
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.GetPermit()
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{
		Name: "parent", Permit: prepare(pb.Kind_KIND_SERVICE, "parent"),
	})
	require.NoError(t, err)
	// Each service uses the same endpoints but a distinct virtual address.
	service := func(name string, address byte, scheduler pb.Scheduler) *pb.VirtualService {
		t.Helper()
		fixture, _, _ := realUpdateFixture(t, scheduler)
		value, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
		require.NoError(t, err)
		value.Name = name
		value.Parent = &pb.ObjectRef{Name: "parent", Incarnation: parent.GetAccepted().GetIncarnation()}
		value.Key.Vip = []byte{192, 0, 2, address}
		value.MaxSessionSlots = new(uint32(1024))
		require.Len(t, value.Reals.Members, 2)
		return value
	}
	create := func(value *pb.VirtualService) *pb.CreateVirtualServiceRequest {
		t.Helper()
		return &pb.CreateVirtualServiceRequest{
			Vs:                  value,
			Permit:              prepare(pb.Kind_KIND_VIRTUAL_SERVICE, value.Name),
			InitialSessionSlots: new(uint32(64)),
		}
	}
	unused, err := publisher.CreateVirtualService(ctx, create(service("unused", 20, pb.Scheduler_SCHEDULER_HASH)))
	require.NoError(t, err)
	target := service("target", 21, pb.Scheduler_SCHEDULER_WRR)
	replacement := proto.CloneOf(target)
	target.Reals.Members = target.Reals.Members[:1]
	original, err := publisher.CreateVirtualService(ctx, create(target))
	require.NoError(t, err)

	successor, err := agent.Attach(instance, "l3b", 16<<20)
	require.NoError(t, err)
	publisher = l3b.NewModulePublisher(successor, delivery)
	adaptive := service("adaptive", 22, pb.Scheduler_SCHEDULER_WLC)
	adaptive.Reals.Members[0].InitialWeight = new(uint32(0))
	_, err = publisher.CreateVirtualService(ctx, create(adaptive))
	require.NoError(t, err)
	readTarget := func() *pb.SnapshotPage {
		t.Helper()
		response, err := publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: target.Name})
		require.NoError(t, err)
		return response.GetPage()
	}
	before := readTarget()
	require.NotEqual(t, original.GetAccepted().GetToken(), before.GetAccepted().GetToken())

	generation, err := instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	var count *uint32
	for _, entry := range generation.Objects() {
		if entry.Type != objectshm.VirtualServiceObjectType || !strings.HasPrefix(entry.Name, "vs-") {
			continue
		}
		object := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(generation.LookupObject(entry.Type, entry.Name)))
		require.NotNil(t, object)
		if bytes.Equal(object.Incarnation[:], unused.GetAccepted().GetIncarnation()) {
			require.Same(t, owner.Agent, object.CpObject.Entity.Agent.Get())
			count = &object.VirtualService.RealServerCount
			break
		}
	}
	require.NotNil(t, count)
	// Only the unused HASH service reports a synthetic size. Restore the
	// allocation size before any readback or release of the pinned generation.
	withCharge := func(call func() error) error {
		t.Helper()
		actual := *count
		require.EqualValues(t, 2, actual)
		defer func() { *count = actual }()
		*count = 2_097_147
		return call()
	}
	unchanged := func(err error) {
		t.Helper()
		require.Equal(t, codes.ResourceExhausted, status.Code(err), "%v", err)
		require.Same(t, generation.Gen, instance.Cp.CpConfigGen.Load())
		require.True(t, proto.Equal(before, readTarget()))
	}

	// Creation: HASH 2,097,147 + WRR 1 + WLC 2 + new HASH 2 = 2,097,152.
	extra := create(service("extra", 23, pb.Scheduler_SCHEDULER_HASH))
	unchanged(withCharge(func() error {
		_, err := publisher.CreateVirtualService(ctx, extra)
		return err
	}))
	_, err = publisher.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: extra.Vs.Name})
	require.Equal(t, codes.NotFound, status.Code(err))

	// Replacement: HASH 2,097,147 + WLC 2 + WRR 3 = 2,097,152.
	tooMany := proto.CloneOf(replacement)
	tooMany.Reals.Members = append(tooMany.Reals.Members, &pb.Real{
		Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, 2}},
	})
	update := func(value *pb.VirtualService) error {
		return withCharge(func() error {
			_, err := publisher.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{
				Vs: value, ExpectedToken: before.GetAccepted().GetToken(),
			})
			return err
		})
	}
	unchanged(update(tooMany))

	// Replacing one binding with two reaches exactly 2,097,151.
	require.NoError(t, update(replacement))
	require.Equal(t, generation.Gen.Gen+1, instance.Cp.CpConfigGen.Load().Gen)
	after := readTarget()
	require.Equal(t, before.GetAccepted().GetIncarnation(), after.GetAccepted().GetIncarnation())
	require.NotEqual(t, before.GetAccepted().GetToken(), after.GetAccepted().GetToken())
	accepted, _, states, err := pb.DecodeVirtualServiceExport(after.GetChunk())
	require.NoError(t, err)
	require.Len(t, states, 2)
	require.True(t, proto.Equal(replacement.Reals, accepted.Reals))
	require.EqualValues(t, 2, *count)
}
