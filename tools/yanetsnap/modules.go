package yanetsnap

import (
	"context"
	"fmt"
	"reflect"

	"google.golang.org/grpc"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	plainfb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainfb/v1"
	trafgenfb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenfb/v1"
	vlanfb "github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanfb/v1"
	vxlanfb "github.com/yanet-platform/yanet2/devices/vxlan/controlplane/vxlanfb/v1"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	blackholepb "github.com/yanet-platform/yanet2/modules/blackhole/controlplane/blackholepb/v1"
	decappb "github.com/yanet-platform/yanet2/modules/decap/controlplane/decappb/v1"
	dscppb "github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscppb/v1"
	forwardpb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardpb/v1"
	fwstatepb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatepb/v1"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v1"
	mirrorpb "github.com/yanet-platform/yanet2/modules/mirror/controlplane/mirrorpb/v1"
	nat64pb "github.com/yanet-platform/yanet2/modules/nat64/controlplane/nat64pb/v1"
	pdumppb "github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumppb/v1"
	routemplspb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplspb/v1"
	routepb "github.com/yanet-platform/yanet2/modules/route/controlplane/routepb/v1"
	unrduppb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrduppb/v1"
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
	// Order places the type at replay.
	Order int
	// FlatBuffers handles binary snapshots. The remaining fields describe
	// the protobuf contract for modules that use JSON.
	FlatBuffers FlatBuffersModule
	// NewRead returns an empty response of the read of one config, or nil
	// for a type whose read returns less than its configuration.
	NewRead  func() proto.Message
	Read     func(ctx context.Context, connection grpc.ClientConnInterface, name string) (proto.Message, error)
	NewWrite func() proto.Message
	Write    func(ctx context.Context, connection grpc.ClientConnInterface, request proto.Message) error
	// NameField is the field of the write request that carries the config name.
	NameField string
}

// moduleKinds maps the module type of the dataplane registry to its kind.
// Every type the bundle ships is listed; a type absent here cannot be
// captured or replayed.
var moduleKinds = Modules{
	"acl": {
		Service:     aclfb.ACLService_ServiceDesc.ServiceName,
		Order:       orderACL,
		FlatBuffers: aclModule{},
	},
	"forward": showUpdate(
		forwardpb.ForwardService_ServiceDesc.ServiceName, orderForward, "name",
		func(name string) *forwardpb.ShowConfigRequest { return &forwardpb.ShowConfigRequest{Name: name} },
		func(connection grpc.ClientConnInterface, ctx context.Context, request *forwardpb.ShowConfigRequest) (*forwardpb.ShowConfigResponse, error) {
			return forwardpb.NewForwardServiceClient(connection).ShowConfig(ctx, request)
		},
		func(connection grpc.ClientConnInterface, ctx context.Context, request *forwardpb.UpdateConfigRequest) (*forwardpb.UpdateConfigResponse, error) {
			return forwardpb.NewForwardServiceClient(connection).UpdateConfig(ctx, request)
		},
	),
	"mirror": showUpdate(
		mirrorpb.MirrorService_ServiceDesc.ServiceName, orderMirror, "name",
		func(name string) *mirrorpb.ShowConfigRequest { return &mirrorpb.ShowConfigRequest{Name: name} },
		func(connection grpc.ClientConnInterface, ctx context.Context, request *mirrorpb.ShowConfigRequest) (*mirrorpb.ShowConfigResponse, error) {
			return mirrorpb.NewMirrorServiceClient(connection).ShowConfig(ctx, request)
		},
		func(connection grpc.ClientConnInterface, ctx context.Context, request *mirrorpb.UpdateConfigRequest) (*mirrorpb.UpdateConfigResponse, error) {
			return mirrorpb.NewMirrorServiceClient(connection).UpdateConfig(ctx, request)
		},
	),
	"nat64": showUpdate(
		nat64pb.NAT64Service_ServiceDesc.ServiceName, orderNAT64, "name",
		func(name string) *nat64pb.ShowConfigRequest { return &nat64pb.ShowConfigRequest{Name: name} },
		func(connection grpc.ClientConnInterface, ctx context.Context, request *nat64pb.ShowConfigRequest) (*nat64pb.ShowConfigResponse, error) {
			return nat64pb.NewNAT64ServiceClient(connection).ShowConfig(ctx, request)
		},
		func(connection grpc.ClientConnInterface, ctx context.Context, request *nat64pb.UpdateConfigRequest) (*nat64pb.UpdateConfigResponse, error) {
			return nat64pb.NewNAT64ServiceClient(connection).UpdateConfig(ctx, request)
		},
	),
	"unrdup": showUpdate(
		unrduppb.UnrdupService_ServiceDesc.ServiceName, orderUnrdup, "name",
		func(name string) *unrduppb.ShowConfigRequest { return &unrduppb.ShowConfigRequest{Name: name} },
		func(connection grpc.ClientConnInterface, ctx context.Context, request *unrduppb.ShowConfigRequest) (*unrduppb.ShowConfigResponse, error) {
			return unrduppb.NewUnrdupServiceClient(connection).ShowConfig(ctx, request)
		},
		func(connection grpc.ClientConnInterface, ctx context.Context, request *unrduppb.UpdateConfigRequest) (*unrduppb.UpdateConfigResponse, error) {
			return unrduppb.NewUnrdupServiceClient(connection).UpdateConfig(ctx, request)
		},
	),
	"dscp": showUpdate(
		dscppb.DscpService_ServiceDesc.ServiceName, orderDSCP, "name",
		func(name string) *dscppb.ShowConfigRequest { return &dscppb.ShowConfigRequest{Name: name} },
		func(connection grpc.ClientConnInterface, ctx context.Context, request *dscppb.ShowConfigRequest) (*dscppb.ShowConfigResponse, error) {
			return dscppb.NewDscpServiceClient(connection).ShowConfig(ctx, request)
		},
		func(connection grpc.ClientConnInterface, ctx context.Context, request *dscppb.UpdateConfigRequest) (*dscppb.UpdateConfigResponse, error) {
			return dscppb.NewDscpServiceClient(connection).UpdateConfig(ctx, request)
		},
	),
	"decap": showUpdate(
		decappb.DecapService_ServiceDesc.ServiceName, orderDecap, "name",
		func(name string) *decappb.ShowConfigRequest { return &decappb.ShowConfigRequest{Name: name} },
		func(connection grpc.ClientConnInterface, ctx context.Context, request *decappb.ShowConfigRequest) (*decappb.ShowConfigResponse, error) {
			return decappb.NewDecapServiceClient(connection).ShowConfig(ctx, request)
		},
		func(connection grpc.ClientConnInterface, ctx context.Context, request *decappb.UpdateConfigRequest) (*decappb.UpdateConfigResponse, error) {
			return decappb.NewDecapServiceClient(connection).UpdateConfig(ctx, request)
		},
	),
	"blackhole": showUpdate(
		blackholepb.BlackholeService_ServiceDesc.ServiceName, orderBlackhole, "name",
		func(name string) *blackholepb.ShowConfigRequest { return &blackholepb.ShowConfigRequest{Name: name} },
		func(connection grpc.ClientConnInterface, ctx context.Context, request *blackholepb.ShowConfigRequest) (*blackholepb.ShowConfigResponse, error) {
			return blackholepb.NewBlackholeServiceClient(connection).ShowConfig(ctx, request)
		},
		func(connection grpc.ClientConnInterface, ctx context.Context, request *blackholepb.UpdateConfigRequest) (*blackholepb.UpdateConfigResponse, error) {
			return blackholepb.NewBlackholeServiceClient(connection).UpdateConfig(ctx, request)
		},
	),
	"fwstate": showUpdate(
		fwstatepb.FWStateService_ServiceDesc.ServiceName, orderFWState, "name",
		func(name string) *fwstatepb.ShowConfigRequest { return &fwstatepb.ShowConfigRequest{Name: name} },
		func(connection grpc.ClientConnInterface, ctx context.Context, request *fwstatepb.ShowConfigRequest) (*fwstatepb.ShowConfigResponse, error) {
			return fwstatepb.NewFWStateServiceClient(connection).ShowConfig(ctx, request)
		},
		func(connection grpc.ClientConnInterface, ctx context.Context, request *fwstatepb.UpdateConfigRequest) (*fwstatepb.UpdateConfigResponse, error) {
			return fwstatepb.NewFWStateServiceClient(connection).UpdateConfig(ctx, request)
		},
	),
	// The packet dump changes only the fields a request carries, so the
	// replay sends every field the capture holds.
	"pdump": showUpdate(
		pdumppb.PdumpService_ServiceDesc.ServiceName, orderPdump, "name",
		func(name string) *pdumppb.ShowConfigRequest { return &pdumppb.ShowConfigRequest{Name: name} },
		func(connection grpc.ClientConnInterface, ctx context.Context, request *pdumppb.ShowConfigRequest) (*pdumppb.ShowConfigResponse, error) {
			return pdumppb.NewPdumpServiceClient(connection).ShowConfig(ctx, request)
		},
		func(connection grpc.ClientConnInterface, ctx context.Context, request *pdumppb.SetConfigRequest) (*pdumppb.SetConfigResponse, error) {
			return pdumppb.NewPdumpServiceClient(connection).SetConfig(ctx, request)
		},
	),
	// Multipoint labels are created as a whole; the incremental update is
	// not a shape a read returns.
	"route-mpls": showUpdate(
		routemplspb.RouteMPLSService_ServiceDesc.ServiceName, orderRouteMPLS, "name",
		func(name string) *routemplspb.ShowConfigRequest { return &routemplspb.ShowConfigRequest{Name: name} },
		func(connection grpc.ClientConnInterface, ctx context.Context, request *routemplspb.ShowConfigRequest) (*routemplspb.ShowConfigResponse, error) {
			return routemplspb.NewRouteMPLSServiceClient(connection).ShowConfig(ctx, request)
		},
		func(connection grpc.ClientConnInterface, ctx context.Context, request *routemplspb.CreateConfigRequest) (*routemplspb.CreateConfigResponse, error) {
			return routemplspb.NewRouteMPLSServiceClient(connection).CreateConfig(ctx, request)
		},
	),
	// The route module keeps a forwarding table rather than a config: the
	// read lists its entries and the write replaces the whole table. The
	// order of the entries is part of the table, as a later entry wins an
	// overlapping earlier one.
	"route": {
		Service:   routepb.RouteService_ServiceDesc.ServiceName,
		Order:     orderRoute,
		NameField: "module_name",
		NewRead:   func() proto.Message { return &routepb.ShowFIBResponse{} },
		Read: func(ctx context.Context, connection grpc.ClientConnInterface, name string) (proto.Message, error) {
			return routepb.NewRouteServiceClient(connection).ShowFIB(ctx, &routepb.ShowFIBRequest{Name: name})
		},
		NewWrite: func() proto.Message { return &routepb.UpdateFIBRequest{} },
		Write: func(ctx context.Context, connection grpc.ClientConnInterface, request proto.Message) error {
			_, err := routepb.NewRouteServiceClient(connection).UpdateFIB(ctx, request.(*routepb.UpdateFIBRequest))
			return err
		},
	},
	// The load balancer returns neither its module configs nor the filters
	// of its services; what it does return is too little to replay.
	"l3b": {
		Service: l3bpb.L3BService_ServiceDesc.ServiceName,
		Order:   orderLast,
	},
}

// showUpdate builds the kind of a module whose read takes a name and whose
// write replaces the whole config under that name.
func showUpdate[
	ShowRequest any,
	ShowResponse proto.Message,
	WriteRequest proto.Message,
	WriteResponse proto.Message,
](
	service string,
	order int,
	nameField string,
	showRequest func(name string) *ShowRequest,
	show func(grpc.ClientConnInterface, context.Context, *ShowRequest) (ShowResponse, error),
	update func(grpc.ClientConnInterface, context.Context, WriteRequest) (WriteResponse, error),
) Module {
	return Module{
		Service:   service,
		Order:     order,
		NameField: nameField,
		NewRead:   func() proto.Message { return newMessageOf[ShowResponse]() },
		Read: func(ctx context.Context, connection grpc.ClientConnInterface, name string) (proto.Message, error) {
			return show(connection, ctx, showRequest(name))
		},
		NewWrite: func() proto.Message { return newMessageOf[WriteRequest]() },
		Write: func(ctx context.Context, connection grpc.ClientConnInterface, request proto.Message) error {
			_, err := update(connection, ctx, any(request).(WriteRequest))
			return err
		},
	}
}

// newMessageOf returns a new message of a type that a read or a document
// fills in.
//
// The type is a pointer to the message, as the clients return messages,
// so the type of the message is the element of the element of a pointer
// to it.
func newMessageOf[Message proto.Message]() Message {
	pointer := reflect.TypeFor[Message]()
	return reflect.New(pointer.Elem()).Interface().(Message)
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
	"vlan": {
		Service:     vlanfb.DeviceVlanService_ServiceDesc.ServiceName,
		Method:      "ShowDevice",
		FlatBuffers: vlanDevice{},
	},
	"vxlan": {
		Service:     vxlanfb.DeviceVxlanService_ServiceDesc.ServiceName,
		Method:      "GetDevice",
		FlatBuffers: vxlanDevice{},
	},
	// A generator keeps its pipelines, its frames and its rate apart: the
	// write binds the pipelines, and two reads return the frames and the
	// rate.
	"trafgen": {
		Service:     trafgenfb.TrafgenService_ServiceDesc.ServiceName,
		Method:      "ShowConfig",
		FlatBuffers: generatorDevice{},
	},
}

// WriteRequest derives the write that recreates a named object from the
// response its read returned.
//
// Each protobuf module writes what its read returns under the same
// field names, so the request is the response with its name bound. A
// field the write takes with a presence the read returns without is
// written whatever the read holds: left out, such a field keeps what the
// target holds, and a captured link to no map is an empty link, not the
// link the target came with. A field of the write the read never returns
// stays unset, and a field the two shape differently refuses the replay
// rather than publishing something else than what was captured.
func WriteRequest(response proto.Message, request proto.Message, nameField, name string) (proto.Message, error) {
	source := response.ProtoReflect()
	target := request.ProtoReflect()
	fields := target.Descriptor().Fields()
	bound := nameField == ""
	for idx := 0; idx < fields.Len(); idx++ {
		field := fields.Get(idx)
		if nameField != "" && field.Name() == protoreflect.Name(nameField) {
			target.Set(field, protoreflect.ValueOfString(name))
			bound = true
			continue
		}
		origin := source.Descriptor().Fields().ByName(field.Name())
		if origin == nil {
			continue
		}
		if !sameShape(field, origin) {
			return nil, fmt.Errorf(
				"the read returns %s as %s and the write takes %s",
				field.Name(), shape(origin), shape(field),
			)
		}
		switch {
		case source.Has(origin):
			target.Set(field, source.Get(origin))
		case field.HasPresence() && !origin.HasPresence():
			target.Set(field, field.Default())
		}
	}
	if !bound {
		return nil, fmt.Errorf("the write has no %q field to bind the name to", nameField)
	}
	return request, nil
}

// sameShape reports whether a value of the read's field fits the write's.
func sameShape(write, read protoreflect.FieldDescriptor) bool {
	if write.Kind() != read.Kind() {
		return false
	}
	switch write.Kind() {
	case protoreflect.MessageKind:
		return write.Message().FullName() == read.Message().FullName()
	case protoreflect.EnumKind:
		return write.Enum().FullName() == read.Enum().FullName()
	case protoreflect.GroupKind:
		return false
	}
	return true
}

func shape(field protoreflect.FieldDescriptor) string {
	switch field.Kind() {
	case protoreflect.MessageKind:
		return "message " + string(field.Message().FullName())
	case protoreflect.EnumKind:
		return "enum " + string(field.Enum().FullName())
	}
	return field.Kind().String()
}
