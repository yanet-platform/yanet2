package bundle

import (
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	plain "github.com/yanet-platform/yanet2/devices/plain/controlplane"
	trafgen "github.com/yanet-platform/yanet2/devices/trafgen/controlplane"
	vlan "github.com/yanet-platform/yanet2/devices/vlan/controlplane"
	vxlan "github.com/yanet-platform/yanet2/devices/vxlan/controlplane"
	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	blackhole "github.com/yanet-platform/yanet2/modules/blackhole/controlplane"
	decap "github.com/yanet-platform/yanet2/modules/decap/controlplane"
	dscp "github.com/yanet-platform/yanet2/modules/dscp/controlplane"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	fwstate "github.com/yanet-platform/yanet2/modules/fwstate/controlplane"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	mirror "github.com/yanet-platform/yanet2/modules/mirror/controlplane"
	nat64 "github.com/yanet-platform/yanet2/modules/nat64/controlplane"
	pdump "github.com/yanet-platform/yanet2/modules/pdump/controlplane"
	route_mpls "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane"
	route "github.com/yanet-platform/yanet2/modules/route/controlplane"
	trafgenmodule "github.com/yanet-platform/yanet2/modules/trafgen/controlplane"
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	vlanmodule "github.com/yanet-platform/yanet2/modules/vlan/controlplane"
	vxlanmodule "github.com/yanet-platform/yanet2/modules/vxlan/controlplane"
)

// ModulesConfig describes built-in modules in the standard YANET bundle.
type ModulesConfig struct {
	// Route is the configuration for the route module.
	Route xcfg.Optional[route.Config] `yaml:"route"`
	// RouteMPLS is the configuration for the route mpls module.
	RouteMPLS xcfg.Optional[route_mpls.Config] `yaml:"route-mpls"`
	// Decap is the configuration for the decap module.
	Decap xcfg.Optional[decap.Config] `yaml:"decap"`
	// DSCP is the configuration for the dscp module.
	DSCP xcfg.Optional[dscp.Config] `yaml:"dscp"`
	// Forward is the configuration for the forward module.
	Forward xcfg.Optional[forward.Config] `yaml:"forward"`
	// Mirror is the configuration for the mirror module.
	Mirror xcfg.Optional[mirror.Config] `yaml:"mirror"`
	// NAT64 is the configuration for the NAT64 module.
	NAT64 xcfg.Optional[nat64.Config] `yaml:"nat64"`
	// Pdump is the configuration for the packet dump module.
	Pdump xcfg.Optional[pdump.Config] `yaml:"pdump"`
	// ACL is the configuration for the acl module.
	ACL xcfg.Optional[acl.Config] `yaml:"acl"`
	// FWState is the configuration for the fwstate module.
	FWState xcfg.Optional[fwstate.Config] `yaml:"fwstate"`
	// L3B is the configuration for the l3b module.
	L3B xcfg.Optional[l3b.Config] `yaml:"l3b"`
	// Blackhole is the configuration for the blackhole module.
	Blackhole xcfg.Optional[blackhole.Config] `yaml:"blackhole"`
	// Vlan configures the VLAN rewrite module independently of the VLAN device.
	Vlan    xcfg.Optional[vlanmodule.Config]    `yaml:"vlan"`
	Trafgen xcfg.Optional[trafgenmodule.Config] `yaml:"trafgen"`
	Vxlan   xcfg.Optional[vxlanmodule.Config]   `yaml:"vxlan"`
	// Unrdup is the configuration for the unrdup module.
	Unrdup xcfg.Optional[unrdup.Config] `yaml:"unrdup"`
}

// DevicesConfig describes built-in devices in the standard YANET bundle.
type DevicesConfig struct {
	// Plain is the configuration for the plain device.
	Plain xcfg.Optional[plain.Config] `yaml:"plain"`
	// Vlan is the configuration for the vlan device.
	Vlan xcfg.Optional[vlan.Config] `yaml:"vlan"`
	// Trafgen is the configuration for the traffic generator device.
	Trafgen xcfg.Optional[trafgen.Config] `yaml:"trafgen"`
	// Vxlan is the configuration for the vxlan device.
	Vxlan xcfg.Optional[vxlan.Config] `yaml:"vxlan"`
}
