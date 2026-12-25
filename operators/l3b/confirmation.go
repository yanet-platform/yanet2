package l3boperator

import (
	"bytes"
	"context"
	"slices"

	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

func readChild(ctx context.Context, c pb.L3BServiceClient, ref *pb.ObjectRef) (*pb.VirtualService, []pb.AcceptedRealState, *pb.AcceptedVersion, error) {
	body, v, err := readExport(ctx, 1, func(cursor []byte) (*pb.SnapshotPage, error) {
		r, err := c.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: ref.Name, Cursor: cursor})
		return r.GetPage(), err
	})
	if err != nil {
		return nil, nil, nil, err
	}
	vs, _, states, err := pb.DecodeVirtualServiceExport(body)
	if err != nil || vs.GetName() != ref.Name || !bytes.Equal(ref.Incarnation, v.Incarnation) || vs.Validate() != nil {
		return nil, nil, nil, errIncomplete
	}
	return vs, states, v, nil
}

func walkMembership(ctx context.Context, c pb.L3BServiceClient, binding *pb.ServiceBinding, visit func(*pb.InventoryPage) error) error {
	return statusPages(defaultPageBudget, func(cursor []byte) (*pb.PageEnd, error) {
		result, err := c.ListVirtualServices(ctx, &pb.ListVirtualServicesRequest{Parent: binding.Service, Cursor: cursor})
		if err != nil {
			return nil, err
		}
		page := result.GetPage()
		if len(page.GetMembershipRevision()) == 0 || binding.MembershipRevision != nil && !bytes.Equal(binding.MembershipRevision, page.MembershipRevision) {
			return nil, errIncomplete
		}
		binding.MembershipRevision = page.MembershipRevision
		return &pb.PageEnd{Complete: page.Complete, NextCursor: page.NextCursor}, visit(page)
	})
}

// Require the whole expansion to match the checked projection before sending a CAS.
func confirmation(ctx context.Context, c pb.L3BServiceClient, next *pb.ModuleConfig, inventory map[string]*desiredService, order ...string) (*pb.ModuleConfig, error) {
	intent := proto.CloneOf(next)
	intent.Confirmed = nil
	var bindings []*pb.ServiceBinding
	seen := map[string]bool{}
	remaining := next.Confirmed.Members
	included := map[string]bool{}
	var active map[string]bool
	local := map[string]bool{}
	for _, name := range order {
		local[name] = true
	}
	localVIP := map[string]bool{}
	for _, ref := range remaining {
		included[ref.Name] = true
	}
	for len(remaining) > 0 {
		child, _, _, err := readChild(ctx, c, remaining[0])
		if err != nil {
			return nil, err
		}
		parent := child.Parent
		if seen[parent.Name] || child.Retiring {
			return nil, errIncomplete
		}
		seen[parent.Name] = true
		binding := &pb.ServiceBinding{Service: parent}
		err = walkMembership(ctx, c, binding, func(page *pb.InventoryPage) error {
			for _, ref := range page.Members {
				if ref == nil || ref.Validate() != nil {
					return errIncomplete
				}
				if slices.Contains(page.Retiring, ref.Name) {
					continue
				}
				if len(remaining) > 0 && proto.Equal(remaining[0], ref) {
					remaining = remaining[1:]
					continue
				}
				other, _, _, err := readChild(ctx, c, ref)
				if err != nil {
					return err
				}
				if !proto.Equal(other.Parent, parent) || included[ref.Name] {
					return errIncomplete
				}
				if inventory == nil && order != nil {
					vip := string(other.Key.Vip)
					if inside, ok := localVIP[vip]; ok && inside != local[ref.Name] {
						return errIncomplete
					}
					localVIP[vip] = local[ref.Name]
				}
				if slices.ContainsFunc(next.ExcludedVips, func(v []byte) bool { return bytes.Equal(v, other.Key.Vip) }) {
					continue
				}
				// Exclusion has no desired order: keep new sibling VIPs excluded.
				if inventory != nil {
					want := inventory[ref.Name]
					if want == nil || want.Descriptor.Parent.Name != parent.Name || !proto.Equal(want.Descriptor.Key, other.Key) {
						return errIncomplete
					}
				}
				if active == nil {
					active = map[string]bool{}
					for _, member := range next.Confirmed.Members {
						vs, _, _, err := readChild(ctx, c, member)
						if err != nil {
							return err
						}
						active[string(vs.Key.Vip)] = true
					}
				}
				if active[string(other.Key.Vip)] {
					if inventory == nil && order == nil {
						continue
					}
					return errIncomplete
				}
				intent.ExcludedVips = append(intent.ExcludedVips, other.Key.Vip)
			}
			return nil
		})
		if err != nil {
			return nil, err
		}
		bindings = append(bindings, binding)
	}
	slices.SortFunc(intent.ExcludedVips, bytes.Compare)
	intent.ExcludedVips = slices.CompactFunc(intent.ExcludedVips, bytes.Equal)
	intent.Services = &pb.ServiceList{Members: bindings}
	next.Services = proto.CloneOf(intent.Services)
	next.ExcludedVips = intent.ExcludedVips
	return intent, intent.Validate()
}
