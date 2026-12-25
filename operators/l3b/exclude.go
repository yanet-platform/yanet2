package l3boperator

import (
	"bytes"
	"context"
	"maps"
	"net/netip"
	"slices"

	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// ExcludeVIPOnce requires a serialized writer. current must validate the same
// full exclusion intent on every call. Retry by starting a new read cycle.
func ExcludeVIPOnce(ctx context.Context, client pb.L3BServiceClient, module *pb.ObjectRef, vip netip.Addr, current func() bool) (*pb.AcceptedVersion, error) {
	return excludeVIPOnce(ctx, client, module, vip, current, nil, nil)
}

func excludeVIPOnce(ctx context.Context, client pb.L3BServiceClient, module *pb.ObjectRef, vip netip.Addr, current func() bool, beforeWrite func() error, afterWrite func()) (*pb.AcceptedVersion, error) {
	if module == nil || module.Validate() != nil || !vip.IsValid() || vip.Is4In6() || vip.Zone() != "" || current == nil || !current() {
		return nil, errIncomplete
	}
	mod, version, err := acceptedModule(ctx, client, module.Name)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(version.Incarnation, module.Incarnation) {
		return nil, errIncomplete
	}
	next := proto.CloneOf(mod)
	next.Confirmed = &pb.BindingList{}
	found := false
	live := map[netip.Addr]bool{}
	for _, ref := range mod.Confirmed.Members {
		vs, _, _, err := readChild(ctx, client, ref)
		if err != nil {
			return nil, err
		}
		addr, ok := netip.AddrFromSlice(vs.Key.Vip)
		if !ok || addr.Is4In6() {
			return nil, errIncomplete
		}
		if addr == vip {
			found = true
			continue
		}
		live[addr] = live[addr] || !vs.Retiring
		if !vs.Retiring {
			next.Confirmed.Members = append(next.Confirmed.Members, ref)
		}
	}
	if !found && !slices.ContainsFunc(mod.ExcludedVips, func(raw []byte) bool { return bytes.Equal(raw, vip.AsSlice()) }) {
		for _, link := range mod.Services.GetMembers() {
			err := walkMembership(ctx, client, &pb.ServiceBinding{Service: link.Service}, func(page *pb.InventoryPage) error {
				for _, ref := range page.Members {
					if ref == nil || ref.Validate() != nil {
						return errIncomplete
					}
					child, _, _, err := readChild(ctx, client, ref)
					if err != nil {
						return err
					}
					if !proto.Equal(child.Parent, link.Service) {
						return errIncomplete
					}
					if bytes.Equal(child.Key.Vip, vip.AsSlice()) {
						found = true
						break
					}
				}
				return nil
			})
			if err != nil {
				return nil, err
			}
			if found {
				break
			}
		}
	}
	if found {
		if !current() || ctx.Err() != nil {
			return nil, errIncomplete
		}
		next.ExcludedVips = append(next.ExcludedVips, vip.AsSlice())
		for addr, active := range live {
			if !active {
				next.ExcludedVips = append(next.ExcludedVips, addr.AsSlice())
			}
		}
		intent, err := confirmation(ctx, client, next, nil)
		if err != nil {
			return nil, err
		}
		if beforeWrite != nil {
			if err := beforeWrite(); err != nil {
				return nil, err
			}
		}
		if !current() || ctx.Err() != nil {
			return nil, errIncomplete
		}
		result, err := client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: intent, ExpectedToken: version.Token, ExcludeOnly: true})
		if afterWrite != nil {
			afterWrite()
		}
		if err != nil {
			return nil, err
		}
		accepted := result.GetAccepted()
		if accepted == nil || accepted.Validate() != nil || !bytes.Equal(accepted.Incarnation, module.Incarnation) || bytes.Equal(accepted.Token, version.Token) {
			return nil, errIncomplete
		}
		version = accepted
	} else {
		next = mod
	}
	return confirmExclusion(ctx, client, next, version, current)
}

func confirmExclusion(ctx context.Context, client pb.L3BServiceClient, next *pb.ModuleConfig, version *pb.AcceptedVersion, current func() bool) (*pb.AcceptedVersion, error) {
	module := &pb.ObjectRef{Name: next.Name, Incarnation: version.Incarnation}
	status, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: module.Name})
	if err != nil {
		return nil, err
	}
	page := status.GetPage()
	if len(page.GetTargetPublication()) == 0 || !proto.Equal(page.Object, module) || !bytes.Equal(page.AcceptedToken, version.Token) {
		return nil, errIncomplete
	}
	target := ServingTarget{Module: module, ModuleToken: version.Token, Publication: page.TargetPublication, bindings: len(next.Confirmed.Members)}
	// An empty module detached from every path can only attest exclusion, never admission.
	read := func(first *pb.PublicationStatusPage) (map[string]bool, []byte, error) {
		if page.Adoption != pb.Adoption_ADOPTION_NOT_APPLICABLE || len(next.Confirmed.Members) != 0 {
			return target.ReadWorkers(ctx, client)
		}
		return nil, nil, target.ReadDetached(ctx, client, first)
	}
	workers, cohort, err := read(page)
	if err != nil {
		return nil, err
	}
	stored, observed, err := acceptedModule(ctx, client, module.Name)
	if err != nil {
		return nil, err
	}
	if !proto.Equal(stored, next) || !proto.Equal(observed, version) {
		return nil, errIncomplete
	}
	last, finalCohort, err := read(nil)
	if err != nil {
		return nil, err
	}
	if !maps.Equal(workers, last) || !bytes.Equal(cohort, finalCohort) || !current() || ctx.Err() != nil {
		return nil, errIncomplete
	}
	return version, nil
}

// Counter groups can span pages even when no workers are relevant.
func (m ServingTarget) ReadDetached(ctx context.Context, client pb.L3BServiceClient, first *pb.PublicationStatusPage) error {
	return statusPages(max(defaultPageBudget, m.bindings+2), func(cursor []byte) (*pb.PageEnd, error) {
		page := first
		if page == nil || len(cursor) != 0 {
			reply, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: m.Module.Name, Cursor: cursor})
			if err != nil {
				return nil, err
			}
			page = reply.GetPage()
		}
		if page.GetAdoption() != pb.Adoption_ADOPTION_NOT_APPLICABLE || !proto.Equal(page.Object, m.Module) ||
			!bytes.Equal(page.AcceptedToken, m.ModuleToken) || !bytes.Equal(page.TargetPublication, m.Publication) ||
			len(page.Workers) != 0 || len(page.Cohort) != 0 {
			return nil, errIncomplete
		}
		return page.End, nil
	})
}
