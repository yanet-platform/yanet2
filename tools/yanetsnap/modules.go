package yanetsnap

import (
	plainfb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainfb/v1"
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
	trafgenfb "github.com/yanet-platform/yanet2/modules/trafgen/controlplane/trafgenfb/v1"
	unrdupfb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
	vlanfb "github.com/yanet-platform/yanet2/modules/vlan/controlplane/vlanfb/v1"
	vxlanfb "github.com/yanet-platform/yanet2/modules/vxlan/controlplane/vxlanfb/v1"
)

// The replay positions of the module types. A config links the objects and
// the configs of the types before it: the stateful firewall links the maps
// of its state table, the packet dump the ring it captures into.
const (
	orderFWState   = 10
	orderACL       = 20
	orderRoute     = 30
	orderRouteMPLS = 31
	orderDecap     = 40
	orderDSCP      = 41
	orderVLAN      = 42
	orderVXLAN     = 43
	orderTrafgen   = 44
	orderForward   = 50
	orderMirror    = 60
	orderNAT64     = 70
	orderUnrdup    = 80
	orderBlackhole = 90
	orderPdump     = 100
	orderLast      = 1000
)

// Modules maps each dataplane type to one capture and replay contract.
type Modules map[string]Module

// Module describes a module's read, storage and replay operations.
type Module struct {
	// Service is the fully-qualified name of the control plane service.
	Service string
	// Method overrides the default ShowConfig read.
	Method string
	// Order places the type at replay.
	Order int
	// FlatBuffers is nil when the service cannot return a replayable config.
	FlatBuffers FlatBuffersModule
}

// ReadMethod returns the RPC used to capture a module config.
func (m Module) ReadMethod() string {
	if m.Method != "" {
		return m.Method
	}
	return "ShowConfig"
}

// moduleKinds lists the module types recognized by the snapshot tools.
var moduleKinds = Modules{
	"vlan":    {Service: vlanfb.VlanService_ServiceDesc.ServiceName, Order: orderVLAN, FlatBuffers: vlanModule{}},
	"vxlan":   {Service: vxlanfb.VxlanService_ServiceDesc.ServiceName, Order: orderVXLAN, FlatBuffers: vxlanModule{}},
	"trafgen": {Service: trafgenfb.TrafgenService_ServiceDesc.ServiceName, Order: orderTrafgen, FlatBuffers: trafgenModule{}},

	"acl": {
		Service:     aclfb.ACLService_ServiceDesc.ServiceName,
		Order:       orderACL,
		FlatBuffers: aclModule{},
	},
	"forward": {
		Service:     forwardfb.ForwardService_ServiceDesc.ServiceName,
		Order:       orderForward,
		FlatBuffers: forwardModule{},
	},
	"mirror": {
		Service:     mirrorfb.MirrorService_ServiceDesc.ServiceName,
		Order:       orderMirror,
		FlatBuffers: mirrorModule{},
	},
	"nat64": {
		Service:     nat64fb.NAT64Service_ServiceDesc.ServiceName,
		Order:       orderNAT64,
		FlatBuffers: nat64Module{},
	},
	"unrdup": {
		Service:     unrdupfb.UnrdupService_ServiceDesc.ServiceName,
		Order:       orderUnrdup,
		FlatBuffers: unrdupModule{},
	},
	"dscp": {
		Service:     dscpfb.DscpService_ServiceDesc.ServiceName,
		Order:       orderDSCP,
		FlatBuffers: dscpModule{},
	},
	"decap": {
		Service:     decapfb.DecapService_ServiceDesc.ServiceName,
		Order:       orderDecap,
		FlatBuffers: decapModule{},
	},
	"blackhole": {
		Service:     blackholefb.BlackholeService_ServiceDesc.ServiceName,
		Order:       orderBlackhole,
		FlatBuffers: blackholeModule{},
	},
	"fwstate": {
		Service:     fwstatefb.FWStateService_ServiceDesc.ServiceName,
		Order:       orderFWState,
		FlatBuffers: fwstateModule{},
	},
	"fwstate-receive": {
		Service:     fwstatefb.FWStateService_ServiceDesc.ServiceName,
		Order:       orderFWState,
		FlatBuffers: fwstateModule{target: fwstatefb.Receiver},
	},
	"pdump": {
		Service:     pdumpfb.PdumpService_ServiceDesc.ServiceName,
		Order:       orderPdump,
		FlatBuffers: pdumpModule{},
	},
	"route-mpls": {
		Service:     routemplsfb.RouteMPLSService_ServiceDesc.ServiceName,
		Order:       orderRouteMPLS,
		FlatBuffers: routeMPLSModule{},
	},
	"route": {
		Service:     routefb.RouteService_ServiceDesc.ServiceName,
		Method:      "ShowFIB",
		Order:       orderRoute,
		FlatBuffers: routeModule{},
	},
	// The load balancer does not expose a complete configuration for replay.
	"l3b": {
		Service: l3bfb.L3bService_ServiceDesc.ServiceName,
		Order:   orderLast,
	},
}

// deviceKind is how one device type is read back and rewritten.
type deviceKind struct {
	Service     string
	Method      string
	FlatBuffers FlatBuffersModule
}

// deviceKinds maps the device type of the registry to its kind.
var deviceKinds = map[string]deviceKind{
	"plain": {
		Service:     plainfb.DevicePlainService_ServiceDesc.ServiceName,
		Method:      "ShowDevice",
		FlatBuffers: plainDevice{},
	},
}
