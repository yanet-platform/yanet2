package l3b_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// Test_ModulePublisher_DefaultReplay verifies that spelling out defaults
// preserves the token and causes no additional worker delivery.
func Test_ModulePublisher_DefaultReplay(t *testing.T) {
	dataplane := nativeDataplane(t)
	require.NoError(t, cpconfig.UpdateModules(dataplane.Instance(), nil, cpconfig.WithDelivery(dataplane.Deliver)))
	owner, err := agent.Attach(dataplane.Instance(), "l3b", 16<<20)
	require.NoError(t, err)
	deliveries := 0
	publisher := l3b.NewModulePublisher(owner, cpconfig.WithDelivery(dataplane.BeforeSwitch(func(*layout.DpConfig, *layout.CpConfigGen) {
		deliveries++
	})))
	ctx := t.Context()
	prepare := func(kind pb.Kind, name string) []byte {
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
		require.NoError(t, err)
		return grant.GetPermit()
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequest{PolicyRef: &pb.PolicyRef{Source: "test", Key: "allow"}, Name: "parent", Permit: prepare(pb.Kind_KIND_SERVICE, "parent")})
	require.NoError(t, err)
	for idx, tc := range []struct {
		name    string
		set     func(*pb.VirtualService)
		changed bool
	}{
		{"unchanged", func(*pb.VirtualService) {}, false},
		{"ops", func(service *pb.VirtualService) { service.Ops = new(false) }, false},
		{"power", func(service *pb.VirtualService) { service.WlcPower = new(uint32(0)) }, false},
		{"ipip", func(service *pb.VirtualService) { service.Encapsulation = pb.Encapsulation_ENCAPSULATION_IPIP.Enum() }, false},
		{"base", func(service *pb.VirtualService) { service.SourceBaseIpv6 = make([]byte, 16) }, false},
		{"prefix", func(service *pb.VirtualService) { service.SourceTemplateIpv6.PrefixLength = new(uint32(128)) }, false},
		{"timeouts", func(service *pb.VirtualService) { service.SessionTimeouts = &pb.SessionTimeouts{} }, false},
		{"udp", func(service *pb.VirtualService) {
			service.SessionTimeouts = &pb.SessionTimeouts{Udp: new(uint32(60000))}
		}, false},
		{"zero", func(service *pb.VirtualService) { service.SessionTimeouts = &pb.SessionTimeouts{Udp: new(uint32(0))} }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, _, _ := realUpdateFixture(t, pb.Scheduler_SCHEDULER_HASH)
			service, _, _, err := pb.DecodeVirtualServiceExport(fixture.Export)
			require.NoError(t, err)
			service.Name = tc.name
			service.Key.Vip[3] = byte(idx + 1)
			service.Parent.Incarnation = parent.GetAccepted().GetIncarnation()
			service.SourceTemplateIpv6 = &pb.Ipv6SourceTemplate{Address: []byte{15: 1}}
			service.MaxSessionSlots = new(uint32(1024))
			created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{
				Vs: service, Permit: prepare(pb.Kind_KIND_VIRTUAL_SERVICE, tc.name), InitialSessionSlots: new(uint32(64)),
			})
			require.NoError(t, err)
			before := deliveries
			next := proto.CloneOf(service)
			tc.set(next)
			result, err := publisher.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: next, ExpectedToken: created.GetAccepted().GetToken()})
			require.NoError(t, err)
			t.Logf("version changed: %t, deliveries: %d", !proto.Equal(created.GetAccepted(), result.GetAccepted()), deliveries-before)
			require.Equal(t, tc.changed, !proto.Equal(created.GetAccepted(), result.GetAccepted()))
			require.Equal(t, tc.changed, deliveries != before)
		})
	}
}
