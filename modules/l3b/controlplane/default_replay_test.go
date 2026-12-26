package l3b_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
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
		grant, err := publisher.PrepareCreate(ctx, &pb.PrepareCreateRequestT{Kind: new(kind), Name: name})
		require.NoError(t, err)
		return grant.Permit
	}
	parent, err := publisher.CreateService(ctx, &pb.CreateServiceRequestT{PolicyRef: &pb.PolicyRefT{Source: "test", Key: "allow"}, Name: "parent", Permit: prepare(pb.KindService, "parent")})
	require.NoError(t, err)
	for idx, tc := range []struct {
		name    string
		set     func(*pb.VirtualServiceT)
		changed bool
	}{
		{"unchanged", func(*pb.VirtualServiceT) {}, false},
		{"ops", func(service *pb.VirtualServiceT) { service.Ops = new(false) }, false},
		{"power", func(service *pb.VirtualServiceT) { service.WlcPower = new(uint32(0)) }, false},
		{"ipip", func(service *pb.VirtualServiceT) { service.Encapsulation = new(pb.EncapsulationIpip) }, false},
		{"base", func(service *pb.VirtualServiceT) { service.SourceBaseIpv6 = make([]byte, 16) }, false},
		{"prefix", func(service *pb.VirtualServiceT) { service.SourceTemplateIpv6.PrefixLength = new(uint32(128)) }, false},
		{"timeouts", func(service *pb.VirtualServiceT) { service.SessionTimeouts = &pb.SessionTimeoutsT{} }, false},
		{"udp", func(service *pb.VirtualServiceT) {
			service.SessionTimeouts = &pb.SessionTimeoutsT{Udp: new(uint32(60000))}
		}, false},
		{"zero", func(service *pb.VirtualServiceT) { service.SessionTimeouts = &pb.SessionTimeoutsT{Udp: new(uint32(0))} }, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture, _, _ := realUpdateFixture(t, pb.SchedulerHash)
			service, _, _, err := pb.DecodeVirtualState(fixture.Export)
			require.NoError(t, err)
			service.Name = tc.name
			service.Key.Vip[3] = byte(idx + 1)
			service.Parent.Incarnation = parent.Accepted.Incarnation
			service.SourceTemplateIpv6 = &pb.Ipv6SourceTemplateT{Address: []byte{15: 1}}
			service.MaxSessionSlots = new(uint32(1024))
			created, err := publisher.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequestT{
				Vs: service, Permit: prepare(pb.KindVirtualService, tc.name), InitialSessionSlots: new(uint32(64)),
			})
			require.NoError(t, err)
			before := deliveries
			next := pb.Clone(service, pb.GetRootAsVirtualService)
			tc.set(next)
			result, err := publisher.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequestT{Vs: next, ExpectedToken: created.Accepted.Token})
			require.NoError(t, err)
			t.Logf("version changed: %t, deliveries: %d", !pb.Equal(created.Accepted, result.Accepted), deliveries-before)
			require.Equal(t, tc.changed, !pb.Equal(created.Accepted, result.Accepted))
			require.Equal(t, tc.changed, deliveries != before)
		})
	}
}
