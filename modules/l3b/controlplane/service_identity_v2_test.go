package l3b_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/identity"
)

// identityFixture binds a mixed-protocol selector to one parent incarnation.
func identityFixture() *pb.VirtualServiceT {
	return &pb.VirtualServiceT{
		Name:            "edge",
		Parent:          &pb.ObjectRefT{Name: "Web", Incarnation: []byte{1}},
		Key:             &pb.VsKeyT{Vip: []byte{192, 0, 2, 1}, Port: new(uint32(443))},
		Reals:           &pb.RealListT{},
		Scheduler:       new(pb.SchedulerWrr),
		MaxSessionSlots: new(uint32(1024)),
	}
}

// Test_CheckVirtualServiceCreate_Intersection verifies that both transport
// and port must overlap on the same address for a conflict in either order.
func Test_CheckVirtualServiceCreate_Intersection(t *testing.T) {
	address := identityFixture().Key.Vip
	tcp := new(pb.TransportTcp)
	udp := new(pb.TransportUdp)
	port := new(uint32(443))
	for _, tc := range []struct {
		name        string
		left, right *pb.VsKeyT
		want        codes.Code
	}{
		{"mixed covers UDP", &pb.VsKeyT{Vip: address, Port: port}, &pb.VsKeyT{Vip: address, Protocol: udp, Port: port}, codes.InvalidArgument},
		{"distinct transports", &pb.VsKeyT{Vip: address, Protocol: tcp, Port: port}, &pb.VsKeyT{Vip: address, Protocol: udp, Port: port}, codes.OK},
		{"all ports cover zero", &pb.VsKeyT{Vip: address, Protocol: tcp}, &pb.VsKeyT{Vip: address, Port: new(uint32(0))}, codes.InvalidArgument},
		{"zero is not a wildcard", &pb.VsKeyT{Vip: address, Port: new(uint32(0))}, &pb.VsKeyT{Vip: address, Port: port}, codes.OK},
		{"different VIP", &pb.VsKeyT{Vip: address}, &pb.VsKeyT{Vip: []byte{192, 0, 2, 2}}, codes.OK},
		{"different family", &pb.VsKeyT{Vip: address}, &pb.VsKeyT{Vip: []byte{15: 1}}, codes.OK},
	} {
		t.Run(tc.name, func(t *testing.T) {
			service := identityFixture()
			request := &pb.CreateVirtualServiceRequestT{Vs: service, Permit: []byte{1}}
			service.Key = tc.left
			require.NoError(t, request.Validate())
			require.Equal(t, tc.want, status.Code(identity.CheckCreate(request.Vs, service.Parent, []*pb.VsKeyT{tc.right})))
			service.Key = tc.right
			require.NoError(t, request.Validate())
			require.Equal(t, tc.want, status.Code(identity.CheckCreate(request.Vs, service.Parent, []*pb.VsKeyT{tc.left})))
		})
	}
}

// Test_CheckVirtualServiceCreate_Parent verifies that recreation invalidates
// the original reference even if the exact name is reused.
func Test_CheckVirtualServiceCreate_Parent(t *testing.T) {
	service := identityFixture()
	request := &pb.CreateVirtualServiceRequestT{Vs: service, Permit: []byte{1}}
	require.NoError(t, request.Validate())
	empty := []*pb.VsKeyT{}
	require.NoError(t, identity.CheckCreate(request.Vs, service.Parent, empty))
	require.Equal(t, codes.NotFound, status.Code(identity.CheckCreate(request.Vs, nil, empty)))
	recreated := &pb.ObjectRefT{Name: "Web", Incarnation: []byte{2}}
	require.Equal(t, codes.Aborted, status.Code(identity.CheckCreate(request.Vs, recreated, empty)))
	require.Equal(t, codes.Unavailable, status.Code(identity.CheckCreate(request.Vs, service.Parent, nil)))
}

// Test_CheckVirtualServiceReplacement_Immutable verifies that stale tokens
// take precedence over a change to the parent or selector.
func Test_CheckVirtualServiceReplacement_Immutable(t *testing.T) {
	current := identityFixture()
	token := []byte{1}
	for _, tc := range []struct {
		name   string
		change func(*pb.VirtualServiceT)
		want   codes.Code
	}{
		{"mutable metadata", func(next *pb.VirtualServiceT) { next.Metadata = "new" }, codes.OK},
		{"recreated parent", func(next *pb.VirtualServiceT) { next.Parent.Incarnation[0]++ }, codes.FailedPrecondition},
		{"case change", func(next *pb.VirtualServiceT) { next.Parent.Name = "web" }, codes.FailedPrecondition},
		{"new VIP", func(next *pb.VirtualServiceT) { next.Key.Vip[3]++ }, codes.FailedPrecondition},
		{"single protocol", func(next *pb.VirtualServiceT) { next.Key.Protocol = new(pb.TransportTcp) }, codes.FailedPrecondition},
		{"all ports", func(next *pb.VirtualServiceT) { next.Key.Port = nil }, codes.FailedPrecondition},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := &pb.UpdateVirtualServiceRequestT{Vs: pb.Clone(current, pb.GetRootAsVirtualService), ExpectedToken: []byte{2}}
			tc.change(request.Vs)
			require.NoError(t, request.Validate())
			require.Equal(t, codes.Aborted, status.Code(identity.CheckReplacement(request, current, token)))
			request.ExpectedToken = token
			require.NoError(t, request.Validate())
			require.Equal(t, tc.want, status.Code(identity.CheckReplacement(request, current, token)))
		})
	}
}
