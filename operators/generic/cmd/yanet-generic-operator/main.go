package main

import (
	"fmt"
	"os"

	"go.uber.org/zap"

	"github.com/yanet-platform/yanet2/common/go/operator"
	plainfb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainfb/v1"
	trafgenfb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenfb/v1"
	vlanfb "github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanfb/v1"
	vxlanfb "github.com/yanet-platform/yanet2/devices/vxlan/controlplane/vxlanfb/v1"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	blackholefb "github.com/yanet-platform/yanet2/modules/blackhole/controlplane/blackholefb/v1"
	decapfb "github.com/yanet-platform/yanet2/modules/decap/controlplane/decapfb/v1"
	dscpfb "github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscpfb/v1"
	forwardfb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardfb/v1"
	fwstatefb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatefb/v1"
	l3bfb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	mirrorfb "github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorfb/v1"
	nat64fb "github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64fb/v1"
	pdumpfb "github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpfb/v1"
	routemplsfb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsfb/v1"
	routefb "github.com/yanet-platform/yanet2/modules/route/controlplane/routefb/v1"
	unrdupfb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
	ringfb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringfb/v1"
	op "github.com/yanet-platform/yanet2/operators/generic/operator"
)

func main() {
	if err := operator.Run(
		"yanet-generic-operator",
		"YANET generic operator — pushes file-defined module configs and functions to gateways",
		factory,
	); err != nil {
		fmt.Printf("ERROR: %v\n", err)
		os.Exit(1)
	}
}

func factory(cfg *op.Config, log *zap.Logger) (operator.Runnable, error) {
	return op.NewOperator(cfg,
		op.WithFlatBuffers(
			aclfb.ACLService_BinarySchema,
			blackholefb.BlackholeService_BinarySchema,
			decapfb.DecapService_BinarySchema,
			dscpfb.DscpService_BinarySchema,
			forwardfb.ForwardService_BinarySchema,
			fwstatefb.FWStateService_BinarySchema,
			l3bfb.L3bService_BinarySchema,
			mirrorfb.MirrorService_BinarySchema,
			nat64fb.NAT64Service_BinarySchema,
			pdumpfb.PdumpService_BinarySchema,
			routemplsfb.RouteMPLSService_BinarySchema,
			routefb.RouteService_BinarySchema,
			unrdupfb.UnrdupService_BinarySchema,
			ringfb.RingService_BinarySchema,
			plainfb.DevicePlainService_BinarySchema,
			vlanfb.DeviceVlanService_BinarySchema,
			vxlanfb.DeviceVxlanService_BinarySchema,
			trafgenfb.TrafgenService_BinarySchema,
		),
		op.WithLog(log),
	)
}
