package l3boperator

import (
	"bytes"
	"context"
	"fmt"
	"net/netip"

	"google.golang.org/grpc"
	"google.golang.org/grpc/metadata"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

func acceptedPages(ctx context.Context, read func([]byte) (*pb.SnapshotPage, error)) ([]byte, *pb.AcceptedVersion, error) {
	return readExport(ctx, 1, read)
}
func readExport(ctx context.Context, encoding uint32, read func([]byte) (*pb.SnapshotPage, error)) ([]byte, *pb.AcceptedVersion, error) {
	var body []byte
	var version *pb.AcceptedVersion
	var total uint64
	// The smallest publisher page carries 4096 bytes minus the envelope.
	const payload = 4096 - 256
	budget := max(defaultPageBudget, int((exportBudget(ctx)+payload-1)/payload))
	err := statusPages(budget, func(cursor []byte) (*pb.PageEnd, error) {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		p, err := read(cursor)
		if err != nil {
			return nil, err
		}
		if p == nil || p.EncodingVersion != encoding || p.Accepted == nil || p.Accepted.Validate() != nil {
			return nil, errIncomplete
		}
		if version == nil {
			if p.TotalBytes == 0 || p.TotalBytes > exportBudget(ctx) {
				return nil, errIncomplete
			}
			version = proto.CloneOf(p.Accepted)
			total = p.TotalBytes
		}
		if p.TotalBytes != total || !proto.Equal(version, p.Accepted) ||
			p.Offset != uint64(len(body)) || len(p.Chunk) == 0 || uint64(len(p.Chunk)) > total-p.Offset {
			return nil, errIncomplete
		}
		body = append(body, p.Chunk...)
		if p.Complete != (uint64(len(body)) == total) {
			return nil, errIncomplete
		}
		return &pb.PageEnd{Complete: p.Complete, NextCursor: p.NextCursor}, nil
	})
	if err != nil {
		return nil, nil, err
	}
	return body, version, nil
}

func acceptedModule(ctx context.Context, client pb.L3BServiceClient, name string) (*pb.ModuleConfig, *pb.AcceptedVersion, error) {
	body, version, err := readExport(ctx, 2, func(cursor []byte) (*pb.SnapshotPage, error) {
		var trailer metadata.MD
		r, err := client.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: name, Cursor: cursor}, grpc.Trailer(&trailer))
		return r.GetPage(), inventoryReadError(err, trailer)
	})
	if err != nil {
		return nil, nil, err
	}
	// F30 v2 wraps a single ModuleConfig in field 1.
	field, kind, n := protowire.ConsumeTag(body)
	if n < 0 || field != 1 || kind != protowire.BytesType {
		return nil, nil, errIncomplete
	}
	raw, size := protowire.ConsumeBytes(body[n:])
	var cfg pb.ModuleConfig
	if size != len(body)-n || proto.Unmarshal(raw, &cfg) != nil || cfg.Confirmed == nil || cfg.Name != name || cfg.Validate() != nil {
		return nil, nil, errIncomplete
	}
	encoded, err := pb.EncodeModuleConfigExport(&cfg)
	if err != nil || !bytes.Equal(encoded, body) {
		return nil, nil, errIncomplete
	}
	return &cfg, version, nil
}

var errUnbound = fmt.Errorf("no contributing bindings: %w", errIncomplete)

// ReadServingTarget uses one immutable desired projection. Recheck its generation
// after CheckServing and before issuing Ready.
func ReadServingTarget(ctx context.Context, client pb.L3BServiceClient, service VIPService) (ServingTarget, error) {
	if !service.VIP.IsValid() || service.VIP.Zone() != "" || pb.ValidateModuleName(service.Module) != nil || len(service.VirtualServices) == 0 {
		return ServingTarget{}, errIncomplete
	}
	mod, mv, err := acceptedModule(ctx, client, service.Module)
	if err != nil {
		return ServingTarget{}, err
	}
	return readServingTarget(ctx, client, service, mod, mv, mod.Confirmed.Members)
}

func readServingTarget(ctx context.Context, client pb.L3BServiceClient, service VIPService, mod *pb.ModuleConfig, mv *pb.AcceptedVersion, members []*pb.ObjectRef) (ServingTarget, error) {
	if service.BindingOrder != nil {
		remaining := members
		for _, name := range service.BindingOrder {
			// Only renewals may skip owned neighbours awaiting removal from the order.
			for len(remaining) > 0 && service.Retiring(remaining[0].Name) {
				remaining = remaining[1:]
			}
			if len(remaining) != 0 && remaining[0].Name == name {
				remaining = remaining[1:]
			}
		}
		for len(remaining) > 0 && service.Retiring(remaining[0].Name) {
			remaining = remaining[1:]
		}
		if len(remaining) != 0 {
			return ServingTarget{}, errIncomplete
		}
	}
	want := map[string]bool{}
	for _, name := range service.VirtualServices {
		if want[name] || !serviceName.MatchString(name) {
			return ServingTarget{}, errIncomplete
		}
		want[name] = true
	}
	target := ServingTarget{
		bindings:    len(mod.GetConfirmed().GetMembers()),
		Module:      &pb.ObjectRef{Name: mod.Name, Incarnation: mv.Incarnation},
		ModuleToken: mv.Token,
	}
	for _, ref := range members {
		body, ver, err := acceptedPages(ctx, func(cursor []byte) (*pb.SnapshotPage, error) {
			r, err := client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: ref.Name, Cursor: cursor})
			return r.GetPage(), err
		})
		if err != nil {
			return ServingTarget{}, err
		}
		vs, _, states, err := pb.DecodeVirtualServiceExport(body)
		if err != nil || vs.Name != ref.Name || !bytes.Equal(ver.Incarnation, ref.Incarnation) || vs.Validate() != nil {
			return ServingTarget{}, errIncomplete
		}
		vip, ok := netip.AddrFromSlice(vs.Key.Vip)
		if !ok || (vip.Unmap() == service.VIP.Unmap()) != want[ref.Name] {
			return ServingTarget{}, errIncomplete
		}
		if !want[ref.Name] {
			continue
		}
		if vs.Retiring || service.Parents != nil && !service.Parents[vs.GetParent().GetName()] {
			return ServingTarget{}, errIncomplete
		}
		delete(want, ref.Name)
		s := ServingVS{Ref: ref, Parent: vs.Parent, Token: ver.Token, Scheduler: vs.GetScheduler()}
		keys := map[string]bool{}
		for _, member := range vs.Reals.GetMembers() {
			key, err := proto.Marshal(member.Key)
			if err != nil || keys[string(key)] {
				return ServingTarget{}, errIncomplete
			}
			keys[string(key)] = true
		}
		for _, state := range states {
			key, err := proto.Marshal(state.Real.GetKey())
			if err != nil || !keys[string(key)] || state.Real.Validate() != nil {
				return ServingTarget{}, errIncomplete
			}
			delete(keys, string(key))
			s.Reals = append(s.Reals, state.Real)
		}
		if len(keys) != 0 || len(s.Reals) == 0 {
			return ServingTarget{}, errIncomplete
		}
		// Only the status header provides the current activation. CheckServing
		// subsequently reads all status pages against this publication.
		r, err := client.GetVirtualServiceStatus(ctx, &pb.GetVirtualServiceStatusRequest{Name: ref.Name, Incarnation: ref.Incarnation})
		if err != nil {
			return ServingTarget{}, err
		}
		p := r.GetPage()
		if !proto.Equal(p.GetVs(), ref) || !proto.Equal(p.GetParent(), s.Parent) || !bytes.Equal(p.GetAcceptedToken(), ver.Token) ||
			len(p.GetVsState().GetHealthActivationId()) == 0 || len(p.VsState.Publication) == 0 {
			return ServingTarget{}, errIncomplete
		}
		if target.Publication != nil && !bytes.Equal(target.Publication, p.VsState.Publication) {
			return ServingTarget{}, errPublicationChanged
		}
		s.Activation = p.VsState.HealthActivationId
		target.Publication = p.VsState.Publication
		target.Services = append(target.Services, s)
	}
	if len(target.Services) == 0 && len(want) > 0 {
		return ServingTarget{}, errUnbound
	}
	if len(want) != 0 || len(target.Services) == 0 {
		return ServingTarget{}, errIncomplete
	}
	last, current, err := acceptedModule(ctx, client, service.Module)
	if err != nil {
		return ServingTarget{}, err
	}
	if !proto.Equal(mod, last) || !proto.Equal(mv, current) || ctx.Err() != nil {
		return ServingTarget{}, errIncomplete
	}
	return target, nil
}
