package yanetsnap

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"reflect"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/gopacket/gopacket/pcapgo"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
	"google.golang.org/protobuf/reflect/protoreflect"

	plainpb "github.com/yanet-platform/yanet2/devices/plain/controlplane/plainpb/v1"
	trafgenpb "github.com/yanet-platform/yanet2/devices/trafgen/controlplane/trafgenpb/v1"
	vlanpb "github.com/yanet-platform/yanet2/devices/vlan/controlplane/vlanpb/v1"
	vxlanpb "github.com/yanet-platform/yanet2/devices/vxlan/controlplane/vxlanpb/v1"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	blackholepb "github.com/yanet-platform/yanet2/modules/blackhole/controlplane/blackholepb/v1"
	decappb "github.com/yanet-platform/yanet2/modules/decap/controlplane/decappb/v1"
	dscppb "github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscppb/v1"
	forwardpb "github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardpb/v1"
	fwstatepb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatepb/v1"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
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

// moduleKind is how one module type is read back and rewritten.
type moduleKind struct {
	// Service is the fully-qualified name of the control plane service.
	Service string
	// Order places the type at replay.
	Order int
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
var moduleKinds = map[string]moduleKind{
	"acl": showUpdate(
		aclpb.ACLService_ServiceDesc.ServiceName, orderACL, "name",
		func(name string) *aclpb.ShowConfigRequest { return &aclpb.ShowConfigRequest{Name: name} },
		func(connection grpc.ClientConnInterface, ctx context.Context, request *aclpb.ShowConfigRequest) (*aclpb.ShowConfigResponse, error) {
			return aclpb.NewACLServiceClient(connection).ShowConfig(ctx, request)
		},
		func(connection grpc.ClientConnInterface, ctx context.Context, request *aclpb.UpdateConfigRequest) (*aclpb.UpdateConfigResponse, error) {
			return aclpb.NewACLServiceClient(connection).UpdateConfig(ctx, request)
		},
	),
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
			client := unrduppb.NewUnrdupServiceClient(connection)
			current, err := client.ShowConfig(ctx, &unrduppb.ShowConfigRequest{Name: request.Name})
			if err != nil && status.Code(err) != codes.NotFound {
				return nil, err
			}
			if err == nil && proto.Equal(current.Config, request.Config) {
				return &unrduppb.UpdateConfigResponse{Revision: current.Revision}, nil
			}
			request.ExpectedRevision = current.GetRevision()
			desired := map[string]bool{}
			for _, service := range request.GetConfig().GetServices() {
				desired[string(service.GetIncarnation())] = true
			}
			for _, service := range current.GetConfig().GetServices() {
				if !desired[string(service.GetIncarnation())] {
					request.Retire = append(request.Retire, service.GetIncarnation())
				}
			}
			return client.UpdateConfig(ctx, request)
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
	// Replaying a module alone cannot restore its services and live health.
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
) moduleKind {
	return moduleKind{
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
	NewRead func() proto.Message
	Read    func(ctx context.Context, connection grpc.ClientConnInterface, name string) (proto.Message, error)
	Write   func(ctx context.Context, connection grpc.ClientConnInterface, request proto.Message) error
	// NewFrames returns an empty response of the read of the frames a
	// device holds; nil for a type whose devices hold none.
	NewFrames  func() proto.Message
	ReadFrames func(ctx context.Context, connection grpc.ClientConnInterface, name string) (proto.Message, error)
	// Restore writes what a read returns beyond what the write derives from
	// it, once the device is written; nil for a type whose write carries
	// everything.
	Restore func(ctx context.Context, connection grpc.ClientConnInterface, name string, config, frames proto.Message) error
	// Guard runs before the write and fails a device the target holds in a
	// state the write keeps and the captured frames have none of; nil for a
	// type whose write replaces everything.
	Guard func(ctx context.Context, connection grpc.ClientConnInterface, name string, frames proto.Message) error
}

// deviceKinds maps the device type of the registry to its kind.
var deviceKinds = map[string]deviceKind{
	"plain": {
		NewRead: func() proto.Message { return &plainpb.ShowDevicePlainResponse{} },
		Read: func(ctx context.Context, connection grpc.ClientConnInterface, name string) (proto.Message, error) {
			return plainpb.NewDevicePlainServiceClient(connection).ShowDevice(ctx, &plainpb.ShowDevicePlainRequest{Name: name})
		},
		Write: func(ctx context.Context, connection grpc.ClientConnInterface, request proto.Message) error {
			_, err := plainpb.NewDevicePlainServiceClient(connection).UpdateDevice(ctx, request.(*plainpb.UpdateDevicePlainRequest))
			return err
		},
	},
	"vlan": {
		NewRead: func() proto.Message { return &vlanpb.ShowDeviceVlanResponse{} },
		Read: func(ctx context.Context, connection grpc.ClientConnInterface, name string) (proto.Message, error) {
			return vlanpb.NewDeviceVlanServiceClient(connection).ShowDevice(ctx, &vlanpb.ShowDeviceVlanRequest{Name: name})
		},
		Write: func(ctx context.Context, connection grpc.ClientConnInterface, request proto.Message) error {
			_, err := vlanpb.NewDeviceVlanServiceClient(connection).UpdateDevice(ctx, request.(*vlanpb.UpdateDeviceVlanRequest))
			return err
		},
	},
	// The overlay device is read from the control plane's own state, so a
	// tunnel of a control plane that restarted since is lost.
	"vxlan": {
		NewRead: func() proto.Message { return &vxlanpb.GetDeviceVxlanResponse{} },
		Read: func(ctx context.Context, connection grpc.ClientConnInterface, name string) (proto.Message, error) {
			return vxlanpb.NewDeviceVxlanServiceClient(connection).GetDevice(ctx, &vxlanpb.GetDeviceVxlanRequest{Name: name})
		},
		Write: func(ctx context.Context, connection grpc.ClientConnInterface, request proto.Message) error {
			_, err := vxlanpb.NewDeviceVxlanServiceClient(connection).UpdateDevice(ctx, request.(*vxlanpb.UpdateDeviceVxlanRequest))
			return err
		},
	},
	// A generator keeps its pipelines, its frames and its rate apart: the
	// write binds the pipelines, and two reads return the frames and the
	// rate.
	"trafgen": {
		NewRead: func() proto.Message { return &trafgenpb.ShowConfigResponse{} },
		Read: func(ctx context.Context, connection grpc.ClientConnInterface, name string) (proto.Message, error) {
			return trafgenpb.NewTrafgenServiceClient(connection).ShowConfig(ctx, &trafgenpb.ShowConfigRequest{Name: name})
		},
		Write: func(ctx context.Context, connection grpc.ClientConnInterface, request proto.Message) error {
			_, err := trafgenpb.NewTrafgenServiceClient(connection).UpdateDevice(ctx, request.(*trafgenpb.UpdateDeviceRequest))
			return err
		},
		NewFrames: func() proto.Message { return &trafgenpb.ShowPacketsResponse{} },
		ReadFrames: func(ctx context.Context, connection grpc.ClientConnInterface, name string) (proto.Message, error) {
			return trafgenpb.NewTrafgenServiceClient(connection).ShowPackets(ctx, &trafgenpb.ShowPacketsRequest{Name: name})
		},
		Restore: restoreGenerator,
		Guard:   guardGenerator,
	},
}

// guardGenerator fails a generator of the target that holds frames where
// the capture holds none, before the write binds it to the captured
// pipelines: the write keeps the frames, and bound and set to the captured
// rate the generator would send them as the traffic of the capture.
// Nothing empties a generator short of deleting its device.
func guardGenerator(
	ctx context.Context,
	connection grpc.ClientConnInterface,
	name string,
	frames proto.Message,
) error {
	if len(frames.(*trafgenpb.ShowPacketsResponse).GetPackets()) > 0 {
		// The upload replaces the frames of the target.
		return nil
	}
	held, err := trafgenpb.NewTrafgenServiceClient(connection).ShowPackets(ctx,
		&trafgenpb.ShowPacketsRequest{Name: name})
	if status.Code(err) == codes.NotFound {
		// The target holds no generator of the name yet: the write creates
		// it empty.
		return nil
	}
	if err != nil {
		return err
	}
	if len(held.GetPackets()) == 0 {
		return nil
	}
	return errors.New(
		"the target holds frames of the generator and the capture holds none; delete the device before the replay",
	)
}

// restoreGenerator loads the frames the capture holds for a generator and
// sets the rate it read, once the generator is bound.
//
// The frames go up as the capture file the service reads. A generator that
// holds no frames takes none, as the service refuses a file without a
// packet.
func restoreGenerator(
	ctx context.Context,
	connection grpc.ClientConnInterface,
	name string,
	config, frames proto.Message,
) error {
	client := trafgenpb.NewTrafgenServiceClient(connection)
	packets := frames.(*trafgenpb.ShowPacketsResponse).GetPackets()
	if len(packets) > 0 {
		capture, err := captureFile(packets)
		if err != nil {
			return err
		}
		if _, err := client.UploadPcap(ctx, &trafgenpb.UploadPcapRequest{Name: name, Pcap: capture}); err != nil {
			return err
		}
	}
	_, err := client.SetRate(ctx, &trafgenpb.SetRateRequest{
		Name:    name,
		RatePps: config.(*trafgenpb.ShowConfigResponse).GetRatePps(),
	})
	return err
}

// captureFile writes frames as a capture file of the classic format, the
// one the generator reads.
func captureFile(frames [][]byte) ([]byte, error) {
	var file bytes.Buffer
	writer := pcapgo.NewWriter(&file)
	if err := writer.WriteFileHeader(65535, layers.LinkTypeEthernet); err != nil {
		return nil, fmt.Errorf("write the capture header: %w", err)
	}
	for idx, frame := range frames {
		info := gopacket.CaptureInfo{Timestamp: time.Unix(0, 0), CaptureLength: len(frame), Length: len(frame)}
		if err := writer.WritePacket(info, frame); err != nil {
			return nil, fmt.Errorf("write frame %d of %d bytes: %w", idx+1, len(frame), err)
		}
	}
	return file.Bytes(), nil
}

// newWriteRequest returns the empty write request of a device type.
func newDeviceWriteRequest(deviceType string) proto.Message {
	switch deviceType {
	case "plain":
		return &plainpb.UpdateDevicePlainRequest{}
	case "vlan":
		return &vlanpb.UpdateDeviceVlanRequest{}
	case "vxlan":
		return &vxlanpb.UpdateDeviceVxlanRequest{}
	case "trafgen":
		return &trafgenpb.UpdateDeviceRequest{}
	}
	return nil
}

// WriteRequest derives the write that recreates a named object from the
// response its read returned.
//
// Every module and device writes what its read returns under the same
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
