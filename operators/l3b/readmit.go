package l3boperator

import (
	"bytes"
	"context"
	"encoding/hex"
	"slices"

	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// BindingIdentity pins the deployment even across an operator restart.
type BindingIdentity struct {
	Module   string            `yaml:"module"`
	Services map[string]string `yaml:"virtual_services"`
	// Inventory evidence belongs to a single read cycle, never to the YAML.
	moduleToken []byte
	reordering  bool
	retiring    map[string]bool
	tokens      map[string][]byte
}

func validID(value string) bool {
	data, err := hex.DecodeString(value)
	return err == nil && len(data) == 32 && hex.EncodeToString(data) == value
}

func (m *BindingIdentity) MarkRetiring(name string) {
	if m.retiring == nil {
		m.retiring = map[string]bool{}
	}
	m.retiring[name] = true
}

func (m BindingIdentity) HasRetiring() bool { return len(m.retiring) != 0 }
func (m *BindingIdentity) MarkReordering()  { m.reordering = true }
func (m BindingIdentity) Reordering() bool  { return m.reordering }

func (m BindingIdentity) ApplyTransition(row *VIPService) {
	row.SetRetiring(m.retiring)
	if m.reordering {
		row.BindingOrder = nil
	}
}

func (m *BindingIdentity) SetModuleToken(token []byte) {
	m.moduleToken = token
}

func (m *BindingIdentity) PinService(name, incarnation string, token []byte) {
	if m.Services == nil {
		m.Services = map[string]string{}
	}
	if m.tokens == nil {
		m.tokens = map[string][]byte{}
	}
	m.Services[name] = incarnation
	m.tokens[name] = token
}

func (m BindingIdentity) MatchesModuleToken(token []byte) bool {
	return m.moduleToken == nil || bytes.Equal(m.moduleToken, token)
}

func (m BindingIdentity) Matches(target ServingTarget) bool {
	if m.Module != hex.EncodeToString(target.Module.Incarnation) || len(m.Services) != len(target.Services) {
		return false
	}
	for _, service := range target.Services {
		if m.Services[service.Ref.Name] != hex.EncodeToString(service.Ref.Incarnation) ||
			m.tokens != nil && !bytes.Equal(m.tokens[service.Ref.Name], service.Token) {
			return false
		}
	}
	return true
}

// Rebinding changes the module token and publication, but not the contributing services.
func (m ServingTarget) SameContributors(other ServingTarget) bool {
	sameReal := func(left, right *pb.RealRef) bool { return proto.Equal(left, right) }
	return proto.Equal(m.Module, other.Module) && slices.EqualFunc(m.Services, other.Services, func(before, after ServingVS) bool {
		return proto.Equal(before.Ref, after.Ref) && proto.Equal(before.Parent, after.Parent) &&
			bytes.Equal(before.Token, after.Token) && bytes.Equal(before.Activation, after.Activation) &&
			before.Scheduler == after.Scheduler && slices.EqualFunc(before.Reals, after.Reals, sameReal)
	})
}

// ReadmitVIPOnce verifies an unlinked projection before CAS and reads the
// actual publication afterwards. The adapter holds the opposing intent lock.
func ReadmitVIPOnce(ctx context.Context, client pb.L3BServiceClient, row VIPService, identity BindingIdentity, quorum *Quorum, policy QuorumPolicy, clock func() uint64, current func() bool, check PolicyCheck) (ServingTarget, error) {
	return readmitVIPOnce(ctx, client, row, identity, quorum, policy, clock, current, check, nil, nil)
}

func readmitVIPOnce(ctx context.Context, client pb.L3BServiceClient, row VIPService, identity BindingIdentity, quorum *Quorum, policy QuorumPolicy, clock func() uint64, current func() bool, check PolicyCheck, beforeWrite func() error, afterWrite func()) (ServingTarget, error) {
	if check == nil || current == nil || !current() || clock == nil || quorum == nil || len(row.VirtualServices) == 0 || len(identity.Services) != len(row.VirtualServices) {
		return ServingTarget{}, errIncomplete
	}
	module, version, err := acceptedModule(ctx, client, row.Module)
	if err != nil {
		return ServingTarget{}, err
	}
	if identity.Module != hex.EncodeToString(version.Incarnation) || !identity.MatchesModuleToken(version.Token) {
		return ServingTarget{}, errIncomplete
	}
	next := proto.CloneOf(module)
	order := row.BindingOrder
	if len(order) == 0 && len(module.Confirmed.Members) == 0 {
		order = row.VirtualServices
	}
	added := map[string]*pb.ObjectRef{}
	for _, name := range row.VirtualServices {
		incarnation, err := hex.DecodeString(identity.Services[name])
		if err != nil || len(incarnation) == 0 || added[name] != nil {
			return ServingTarget{}, errIncomplete
		}
		added[name] = &pb.ObjectRef{Name: name, Incarnation: incarnation}
	}
	// Retain the current neighbour references and skip other excluded VIPs.
	remaining := module.Confirmed.Members
	bound := map[string]bool{}
	next.Confirmed.Members = nil
	seen := map[string]bool{}
	for _, name := range order {
		if seen[name] || !serviceName.MatchString(name) {
			return ServingTarget{}, errIncomplete
		}
		seen[name] = true
		if ref := added[name]; ref != nil {
			if len(remaining) != 0 && proto.Equal(remaining[0], ref) {
				bound[name] = true
				remaining = remaining[1:]
			}
			next.Confirmed.Members = append(next.Confirmed.Members, ref)
			delete(added, name)
		} else if len(remaining) != 0 && remaining[0].Name == name {
			next.Confirmed.Members = append(next.Confirmed.Members, remaining[0])
			remaining = remaining[1:]
		}
	}
	if len(added) != 0 || len(remaining) != 0 || next.Validate() != nil {
		return ServingTarget{}, errIncomplete
	}
	target, err := readServingTarget(ctx, client, row, module, version, next.Confirmed.Members)
	if err != nil {
		return ServingTarget{}, err
	}
	if !identity.Matches(target) {
		return ServingTarget{}, errIncomplete
	}
	// Only the pre-CAS projection lacks worker contexts. The restored target
	// must pass the full serving check before any route can be announced.
	for idx := range target.Services {
		if !bound[target.Services[idx].Ref.Name] {
			target.Services[idx].MarkBeforeBind()
		}
	}
	target.CheckPolicy = check
	deadline, err := quorum.Check(ctx, client, target, policy, clock)
	if err != nil {
		return ServingTarget{}, err
	}
	if !current() || ctx.Err() != nil || clock() >= deadline {
		return ServingTarget{}, errIncomplete
	}
	next.ExcludedVips = slices.DeleteFunc(next.ExcludedVips, func(v []byte) bool { return bytes.Equal(v, row.VIP.AsSlice()) })
	intent, err := confirmation(ctx, client, next, row.Inventory, order...)
	if err != nil {
		return ServingTarget{}, err
	}
	if !current() || clock() >= deadline {
		return ServingTarget{}, errIncomplete
	}
	if beforeWrite != nil {
		if err := beforeWrite(); err != nil {
			return ServingTarget{}, err
		}
		if !current() || clock() >= deadline {
			afterWrite()
			return ServingTarget{}, errIncomplete
		}
	}
	result, err := client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: intent, ExpectedToken: version.Token, ExpectedPublication: target.Publication, AdmitBeforeMs: &deadline})
	if afterWrite != nil {
		afterWrite()
	}
	if err != nil {
		return ServingTarget{}, err
	}
	accepted := result.GetAccepted()
	if accepted == nil || accepted.Validate() != nil || !bytes.Equal(accepted.Incarnation, version.Incarnation) || bytes.Equal(accepted.Token, version.Token) {
		return ServingTarget{}, errIncomplete
	}
	restored, err := ReadServingTarget(ctx, client, row)
	if err != nil {
		return ServingTarget{}, err
	}
	if !bytes.Equal(accepted.Token, restored.ModuleToken) || !target.SameContributors(restored) {
		return ServingTarget{}, errIncomplete
	}
	actual, observed, err := acceptedModule(ctx, client, row.Module)
	if err != nil {
		return ServingTarget{}, err
	}
	if !proto.Equal(observed, accepted) || !proto.Equal(actual, next) {
		return ServingTarget{}, errIncomplete
	}
	restored.CheckPolicy = check
	if _, err := quorum.Check(ctx, client, restored, policy, clock); err != nil {
		return ServingTarget{}, err
	}
	if !current() || ctx.Err() != nil {
		return ServingTarget{}, errIncomplete
	}
	restored.CheckPolicy = nil
	return restored, nil
}
