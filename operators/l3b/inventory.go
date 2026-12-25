package l3boperator

import (
	"bytes"
	"context"
	"encoding/hex"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"

	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

type acceptedService struct {
	Version    *pb.AcceptedVersion
	Descriptor *pb.VirtualService
	States     map[string]pb.AcceptedRealState
	Slots      uint32
}

func endpointKey(key *pb.RealKey) string {
	address, _ := netip.AddrFromSlice(key.GetDestinationAddress())
	if key.Port == nil {
		return address.String()
	}
	return netip.AddrPortFrom(address, uint16(key.GetPort())).String()
}

// A gateway registry miss proves nothing about the object's existence.
func inventoryReadError(err error, trailer metadata.MD) error {
	if status.Code(err) == codes.NotFound && slices.Contains(trailer.Get("x-yanet-error-reason"), "service-unregistered") {
		return status.Error(codes.Unavailable, "L3B is not registered at the gateway")
	}
	return err
}

func (m *process) readVirtual(ctx context.Context, name string) (*acceptedService, error) {
	body, version, err := readExport(ctx, 1, func(cursor []byte) (*pb.SnapshotPage, error) {
		var trailer metadata.MD
		result, err := m.client.GetVirtualService(ctx, &pb.GetVirtualServiceRequest{Name: name, Cursor: cursor}, grpc.Trailer(&trailer))
		return result.GetPage(), inventoryReadError(err, trailer)
	})
	if err != nil {
		return nil, err
	}
	service, slots, states, err := pb.DecodeVirtualServiceExport(body)
	if err != nil || service.GetName() != name || service.Validate() != nil || len(states) != len(service.Reals.GetMembers()) {
		return nil, errIncomplete
	}
	index := map[string]pb.AcceptedRealState{}
	for _, state := range states {
		if state.Real == nil || state.Real.Validate() != nil || state.AdminEnabled == nil {
			return nil, errIncomplete
		}
		index[endpointKey(state.Real.Key)] = state
	}
	for _, member := range service.Reals.GetMembers() {
		if !proto.Equal(index[endpointKey(member.Key)].Real.GetKey(), member.Key) {
			return nil, errIncomplete
		}
	}
	return &acceptedService{version, service, index, slots}, nil
}

func (m *process) parentRef(ctx context.Context, name string) (*pb.ObjectRef, error) {
	_, version, err := ReadParent(ctx, m.client, name)
	if err != nil {
		return nil, err
	}
	select {
	case m.checkpoint <- struct{}{}:
	default:
		return nil, ErrCheckpointBusy
	}
	id := m.state.Parents[name]
	<-m.checkpoint
	if id != nil && !bytes.Equal(id, version.Incarnation) {
		return nil, errIncomplete
	}
	return &pb.ObjectRef{Name: name, Incarnation: version.Incarnation}, nil
}

// The export contains resolved TCP classes and cannot distinguish omission from explicit zero.
func explicitTCP(values *pb.SessionTimeouts) uint8 {
	if values == nil {
		return 0
	}
	var mask uint8
	for idx, class := range []*uint32{values.TcpSyn, values.TcpEstablished, values.TcpTimeWait} {
		if values.Tcp != nil || class != nil {
			mask |= 1 << idx
		}
	}
	return mask
}

func (m *process) rememberTCP(name string, mask uint8) error {
	m.checkpoint <- struct{}{}
	defer func() { <-m.checkpoint }()
	if previous, ok := m.state.ExplicitTCP[name]; ok && previous == mask {
		return nil
	}
	previous := m.state.ExplicitTCP
	m.state.ExplicitTCP = maps.Clone(previous)
	m.state.ExplicitTCP[name] = mask
	if err := m.SaveCheckpoint(); err != nil {
		m.state.ExplicitTCP = previous
		return err
	}
	return nil
}

// Match resolved values without reapplying a changed global policy to a survivor.
func (m *acceptedService) Matches(want *pb.VirtualService) bool {
	next := proto.CloneOf(want)
	if next.SourceBaseIpv4 == nil {
		next.SourceBaseIpv4 = make([]byte, 4)
	}
	if next.SourceBaseIpv6 == nil {
		next.SourceBaseIpv6 = make([]byte, 16)
	}
	if template := next.SourceTemplateIpv6; template != nil && template.PrefixLength == nil {
		template.PrefixLength = new(uint32(128))
	}
	previous := proto.CloneOf(m.Descriptor)
	initial := map[string]*uint32{}
	for _, member := range previous.Reals.GetMembers() {
		initial[endpointKey(member.Key)] = member.InitialWeight
	}
	for _, member := range next.Reals.GetMembers() {
		if value, ok := initial[endpointKey(member.Key)]; ok {
			member.InitialWeight = value
		}
	}
	for _, service := range []*pb.VirtualService{previous, next} {
		service.NormalizeMetadata()
		service.Ops = new(service.GetOps())
		service.WlcPower = new(service.GetWlcPower())
		if service.Encapsulation == nil {
			service.Encapsulation = pb.Encapsulation_ENCAPSULATION_IPIP.Enum()
		}
		if service.SessionTimeouts == nil {
			service.SessionTimeouts = &pb.SessionTimeouts{}
		}
		values := service.SessionTimeouts
		for idx, field := range []**uint32{&values.TcpSyn, &values.TcpEstablished, &values.TcpTimeWait, &values.Udp, &values.Other} {
			if *field != nil {
				continue
			}
			switch {
			case idx < 3 && values.Tcp != nil:
				*field = values.Tcp
			case idx < 3 && service == next:
				old := previous.SessionTimeouts
				*field = []*uint32{old.TcpSyn, old.TcpEstablished, old.TcpTimeWait}[idx]
			default:
				*field = new(uint32(60000))
			}
		}
		values.Tcp = nil
	}
	return proto.Equal(previous, next)
}

func (m *process) reconcileVirtual(ctx context.Context, desired *desiredService, current func() bool) error {
	want := proto.CloneOf(desired.Descriptor)
	name := want.Name
	parent, err := m.parentRef(ctx, want.Parent.Name)
	if err != nil {
		return err
	}
	want.Parent = parent
	owned := m.state.Virtual[name]
	mask := explicitTCP(want.SessionTimeouts)
	previous, known := m.state.ExplicitTCP[name]
	resolve := !known || previous&^mask != 0
	var expected *pb.AcceptedVersion
	var writer *moduleWriter
	var mutation *moduleWriter
	defer func() {
		if writer != nil {
			writer.Changed()
		}
		if mutation != nil {
			<-mutation.Mutations
		}
	}()
	acquire := func() error {
		if writer != nil {
			return nil
		}
		address, _ := netip.AddrFromSlice(want.Key.Vip)
		module := m.writers[m.config.Managed[address.String()]]
		if module == nil {
			return errIncomplete
		}
		select {
		case module.Mutations <- struct{}{}:
			mutation = module
		case <-ctx.Done():
			return ctx.Err()
		}
		service := module.Virtual[address.String()]
		if service == nil {
			return errIncomplete
		}
		select {
		case service.Gate <- struct{}{}:
			writer = service
		case <-ctx.Done():
			return ctx.Err()
		}
		return ctx.Err()
	}
	// Each successful step must advance the token and be visible on readback.
	for range 7 {
		actual, err := m.readVirtual(ctx, name)
		if status.Code(err) == codes.NotFound && expected == nil && owned == nil {
			permit, err := m.permit(ctx, pb.Kind_KIND_VIRTUAL_SERVICE, name, current)
			if err != nil {
				return err
			}
			created, err := m.client.CreateVirtualService(ctx, &pb.CreateVirtualServiceRequest{Vs: want, Permit: permit, InitialSessionSlots: desired.Initial})
			if err != nil {
				return err
			}
			expected = created.GetAccepted()
			if expected == nil || expected.Validate() != nil {
				return errIncomplete
			}
			owned = expected.Incarnation
			// Creation changes the publication before the new VS is linked.
			address, _ := netip.AddrFromSlice(want.Key.Vip)
			if module := m.writers[m.config.Managed[address.String()]]; module != nil {
				module.Epoch.Add(1)
			}
			resolve = false
			if err := m.remember(pb.Kind_KIND_VIRTUAL_SERVICE, name, owned); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if !bytes.Equal(owned, actual.Version.Incarnation) || expected != nil && !proto.Equal(expected, actual.Version) {
			return errIncomplete
		}
		if actual.Descriptor.Retiring {
			if err := acquire(); err != nil {
				return err
			}
			if err := m.DeleteOwned(ctx, pb.Kind_KIND_VIRTUAL_SERVICE, name, actual.Version, current); err != nil {
				return err
			}
			owned = nil
			continue
		}
		if !proto.Equal(parent, actual.Descriptor.Parent) || !proto.Equal(want.Key, actual.Descriptor.Key) || actual.Slots > want.GetMaxSessionSlots() {
			return errIncomplete
		}
		token := actual.Version.Token
		var disable, enable []*pb.SetState
		var weights, reduce []*pb.SetWeight
		var retained uint64
		for idx, member := range want.Reals.GetMembers() {
			state, ok := actual.States[endpointKey(member.Key)]
			if !ok {
				continue
			}
			if *state.AdminEnabled {
				retained += uint64(state.ConfiguredWeight)
			}
			if state.ConfiguredWeight != member.GetInitialWeight() {
				change := &pb.SetWeight{Real: state.Real, Weight: member.InitialWeight}
				weights = append(weights, change)
				if state.ConfiguredWeight > member.GetInitialWeight() {
					reduce = append(reduce, change)
				}
			}
			if desired.Reals[idx].Enabled != *state.AdminEnabled {
				change := &pb.SetState{Real: state.Real, Enabled: &desired.Reals[idx].Enabled}
				if *state.AdminEnabled {
					disable = append(disable, change)
				} else {
					enable = append(enable, change)
				}
			}
		}
		replace := resolve || !actual.Matches(want)
		if !replace && len(disable)+len(enable)+len(weights) == 0 {
			return m.rememberTCP(name, mask)
		}
		if err := acquire(); err != nil {
			return err
		}
		if !current() {
			return errIncomplete
		}
		if replace && want.GetScheduler() != pb.Scheduler_SCHEDULER_WLC && retained > 100*uint64(len(want.Reals.GetMembers())) && len(disable) == 0 {
			if len(reduce) == 0 {
				return errIncomplete
			}
			replace = false
			weights = reduce
		}
		switch {
		case len(disable) > 0:
			response, err := m.client.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{Name: name, ExpectedToken: token, Targets: disable})
			if err != nil {
				return err
			}
			expected = response.GetAccepted()
		case replace:
			// A lost reply can leave either set of overrides installed.
			if known && mask&^previous != 0 {
				if err := m.rememberTCP(name, previous|mask); err != nil {
					return err
				}
				if !current() {
					return errIncomplete
				}
			}
			response, err := m.client.UpdateVirtualService(ctx, &pb.UpdateVirtualServiceRequest{Vs: want, ExpectedToken: token})
			if err != nil {
				return err
			}
			expected = response.GetAccepted()
			// Clearing an explicit class can resolve to its previous value. Recheck even a no-op.
			if resolve && proto.Equal(expected, actual.Version) && actual.Matches(want) {
				resolve = false
				continue
			}
			resolve = false
		case len(weights) > 0:
			response, err := m.client.UpdateRealServerWeight(ctx, &pb.UpdateRealServerWeightRequest{Name: name, ExpectedToken: token, Targets: weights})
			if err != nil {
				return err
			}
			expected = response.GetAccepted()
		default:
			response, err := m.client.UpdateRealServerState(ctx, &pb.UpdateRealServerStateRequest{Name: name, ExpectedToken: token, Targets: enable})
			if err != nil {
				return err
			}
			expected = response.GetAccepted()
		}
		if expected == nil || expected.Validate() != nil || bytes.Equal(token, expected.Token) {
			return errIncomplete
		}
	}
	return errIncomplete
}

// Only whole previously admitted groups survive a change. New bindings always
// go through the VIP loop's quorum and worker checks.
func (m *process) applyModule(ctx context.Context, name string, snapshot *ServicesSnapshot, current func() bool) error {
	writer := m.writers[name]
	if writer == nil {
		return errIncomplete
	}
	epoch := writer.Epoch.Load()
	begin := func() error {
		select {
		case writer.Mutations <- struct{}{}:
		case <-ctx.Done():
			return ctx.Err()
		}
		select {
		case writer.Gate <- struct{}{}:
		case <-ctx.Done():
			<-writer.Mutations
			return ctx.Err()
		}
		if writer.Epoch.Load() != epoch || !current() {
			<-writer.Gate
			<-writer.Mutations
			return errIncomplete
		}
		return nil
	}
	end := func() {
		epoch = writer.Epoch.Add(1)
		<-writer.Gate
		<-writer.Mutations
	}
	desired, keep := snapshot.Modules()[name]
	owned := m.state.Modules[name]
	module, version, err := acceptedModule(ctx, m.client, name)
	if status.Code(err) == codes.NotFound {
		if !keep {
			return m.remember(pb.Kind_KIND_MODULE_CONFIG, name, nil)
		}
		if owned != nil {
			return errIncomplete
		}
		permit, err := m.permit(ctx, pb.Kind_KIND_MODULE_CONFIG, name, current)
		if err != nil {
			return err
		}
		config := &pb.ModuleConfig{Name: name, Metadata: desired.MetadataPointer(), Services: &pb.ServiceList{}}
		if err := begin(); err != nil {
			return err
		}
		created, err := m.client.CreateModuleConfig(ctx, &pb.CreateModuleConfigRequest{Config: config, Permit: permit})
		end()
		if err != nil {
			return err
		}
		if created.GetAccepted() == nil || created.Accepted.Validate() != nil {
			return errIncomplete
		}
		return m.remember(pb.Kind_KIND_MODULE_CONFIG, name, created.Accepted.Incarnation)
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(owned, version.Incarnation) {
		return errIncomplete
	}
	linked := map[string]*pb.ObjectRef{}
	removed := map[netip.Addr]bool{}
	retiring := map[string]bool{}
	for _, binding := range module.Services.GetMembers() {
		// Retirement can outlive the snapshot that requested it.
		err := walkMembership(ctx, m.client, &pb.ServiceBinding{Service: binding.Service}, func(page *pb.InventoryPage) error {
			for _, child := range page.Retiring {
				retiring[child] = true
			}
			return nil
		})
		if err != nil {
			return err
		}
	}
	retiringParents := map[netip.Addr]map[string]bool{}
	for _, ref := range module.Confirmed.Members {
		if !bytes.Equal(m.state.Virtual[ref.Name], ref.Incarnation) {
			return errIncomplete
		}
		if snapshot.VirtualServices()[ref.Name] == nil || retiring[ref.Name] {
			previous, err := m.readVirtual(ctx, ref.Name)
			if err != nil {
				return err
			}
			if !bytes.Equal(previous.Version.Incarnation, ref.Incarnation) {
				return errIncomplete
			}
			vip, _ := netip.AddrFromSlice(previous.Descriptor.Key.Vip)
			removed[vip] = true
			if retiringParents[vip] == nil {
				retiringParents[vip] = map[string]bool{}
			}
			retiringParents[vip][previous.Descriptor.Parent.Name] = true
			continue
		}
		linked[ref.Name] = ref
	}
	retain := map[string]bool{}
	for _, row := range snapshot.Services {
		if row.Module != name {
			continue
		}
		complete := true
		for _, member := range row.VirtualServices {
			complete = complete && linked[member] != nil
		}
		if removed[row.VIP] && !slices.ContainsFunc(row.VirtualServices, func(member string) bool {
			return retiringParents[row.VIP][snapshot.VirtualServices()[member].Descriptor.Parent.Name]
		}) {
			continue
		}
		if complete {
			delete(removed, row.VIP)
			for _, member := range row.VirtualServices {
				retain[member] = true
			}
		}
	}
	next := proto.CloneOf(module)
	if keep && module.GetMetadata() != desired.Metadata {
		next.Metadata = desired.MetadataPointer()
	}
	for vip := range removed {
		if !slices.ContainsFunc(next.ExcludedVips, func(v []byte) bool { return bytes.Equal(v, vip.AsSlice()) }) {
			next.ExcludedVips = append(next.ExcludedVips, vip.AsSlice())
		}
	}
	next.Confirmed.Members = nil
	for _, member := range desired.Order {
		if retain[member] {
			next.Confirmed.Members = append(next.Confirmed.Members, linked[member])
		}
	}
	if !proto.Equal(module, next) {
		if !current() {
			return errIncomplete
		}
		intent, err := confirmation(ctx, m.client, next, snapshot.VirtualServices(), desired.Order...)
		if err != nil || !current() {
			return errors.Join(err, errIncomplete)
		}
		if err := begin(); err != nil {
			return err
		}
		updated, err := m.client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{Config: intent, ExpectedToken: version.Token})
		end()
		if err != nil {
			return err
		}
		version = updated.GetAccepted()
		if version == nil || version.Validate() != nil || !bytes.Equal(version.Incarnation, owned) {
			return errIncomplete
		}
	}
	if keep && len(removed) == 0 && len(snapshot.VirtualServices()) == len(m.state.Virtual) {
		if len(next.ExcludedVips) == 0 {
			return nil
		}
		desiredVIP := make(map[string]bool, len(snapshot.Services))
		for _, row := range snapshot.Services {
			desiredVIP[string(row.VIP.AsSlice())] = true
		}
		var candidates [][]byte
		for _, vip := range next.ExcludedVips {
			if !desiredVIP[string(vip)] {
				candidates = append(candidates, vip)
			}
		}
		if len(candidates) == 0 {
			return nil
		}
		if !current() {
			return errIncomplete
		}
		next.Confirmed = nil
		if err := begin(); err != nil {
			return err
		}
		// Compaction preserves all bindings and only removes VIPs without a VS.
		// Keep mutations serialized, but allow renewals on the existing order.
		<-writer.Gate
		_, err := m.client.UpdateModuleConfig(ctx, &pb.UpdateModuleConfigRequest{
			Config: next, ExpectedToken: version.Token, CompactExcludedVips: candidates,
		})
		writer.Epoch.Add(1)
		<-writer.Mutations
		return err
	}
	if !keep {
		confirmed, err := confirmExclusion(ctx, m.client, next, version, current)
		if err != nil {
			return err
		}
		if err := begin(); err != nil {
			return err
		}
		defer end()
		return m.DeleteOwned(ctx, pb.Kind_KIND_MODULE_CONFIG, name, confirmed, current)
	}
	observed, err := m.client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: name})
	if err != nil {
		return err
	}
	page := observed.GetPage()
	if page.GetObject().GetName() != name || !bytes.Equal(page.Object.Incarnation, owned) || !bytes.Equal(page.AcceptedToken, version.Token) || len(page.TargetPublication) == 0 {
		return errIncomplete
	}
	target := ServingTarget{Module: page.Object, ModuleToken: version.Token, Publication: page.TargetPublication, bindings: len(next.GetConfirmed().GetMembers())}
	if page.Adoption == pb.Adoption_ADOPTION_NOT_APPLICABLE {
		err = target.ReadDetached(ctx, m.client, page)
	} else {
		_, _, err = target.ReadWorkers(ctx, m.client)
	}
	if err != nil {
		return err
	}
	actual, confirmed, err := acceptedModule(ctx, m.client, name)
	if err != nil {
		return err
	}
	if !proto.Equal(next, actual) || !proto.Equal(version, confirmed) || !current() {
		return errIncomplete
	}
	return nil
}

// An uncertain delete fences its group. Existing neighbours can still
// converge without issuing a create, delete or binding change.
func (m *process) reconcileUnaffected(ctx context.Context, snapshot *ServicesSnapshot, current func() bool) error {
	pending := m.state.DeletePending
	var failures error
	visited := 0
	for _, row := range snapshot.Services {
		if pending.Kind == pb.Kind_KIND_MODULE_CONFIG && pending.Name == row.Module ||
			pending.Kind == pb.Kind_KIND_VIRTUAL_SERVICE && slices.Contains(row.VirtualServices, pending.Name) {
			continue
		}
		for _, name := range row.VirtualServices {
			desired := snapshot.VirtualServices()[name]
			parent := desired.Descriptor.Parent.Name
			if m.state.Virtual[name] == nil ||
				pending.Kind == pb.Kind_KIND_SERVICE && pending.Name == parent {
				continue
			}
			visited++
			if visited <= m.progress.Unaffected {
				continue
			}
			if ctx.Err() != nil {
				return errors.Join(failures, ctx.Err())
			}
			if err := m.reconcileVirtual(ctx, desired, current); err != nil {
				failures = errors.Join(failures, fmt.Errorf("virtual service %q: %w", name, err))
				if ctx.Err() != nil {
					return failures
				}
			}
			m.progress.Unaffected = visited
		}
	}
	m.progress.Unaffected = 0
	return failures
}

func (m *process) removeObsolete(ctx context.Context, snapshot *ServicesSnapshot, current func() bool) error {
	for _, name := range slices.Sorted(maps.Keys(m.state.Virtual)) {
		if name <= m.progress.RetiredThrough || snapshot.VirtualServices()[name] != nil {
			continue
		}
		actual, err := m.readVirtual(ctx, name)
		if status.Code(err) == codes.NotFound {
			m.progress.RetiredThrough = name
			continue
		}
		if err != nil {
			return err
		}
		id := m.state.Virtual[name]
		if !bytes.Equal(id, actual.Version.Incarnation) || !current() {
			return errIncomplete
		}
		if !actual.Descriptor.Retiring {
			retired, err := m.client.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequest{Name: name, ExpectedToken: actual.Version.Token})
			if err != nil {
				return err
			}
			if !bytes.Equal(id, retired.GetAccepted().GetIncarnation()) {
				return errIncomplete
			}
		}
		m.progress.RetiredThrough = name
	}
	// Unlink incomplete groups before a failed create can stall an unrelated VIP.
	modules := slices.Sorted(maps.Keys(snapshot.Modules()))
	for _, name := range modules[m.progress.Module:] {
		if m.state.Modules[name] != nil {
			if err := m.applyModule(ctx, name, snapshot, current); err != nil {
				return fmt.Errorf("module %q: %w", name, err)
			}
		}
		m.progress.Module++
	}
	// An explicitly removed VS holds its global selector until deletion, even when unlinked.
	for _, name := range slices.Sorted(maps.Keys(m.state.Modules)) {
		if _, keep := snapshot.Modules()[name]; keep {
			continue
		}
		if err := m.applyModule(ctx, name, snapshot, current); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(m.state.Virtual)) {
		id := m.state.Virtual[name]
		if snapshot.VirtualServices()[name] != nil {
			continue
		}
		actual, err := m.readVirtual(ctx, name)
		if err == nil {
			if !bytes.Equal(id, actual.Version.Incarnation) || !current() {
				return errIncomplete
			}
			if !actual.Descriptor.Retiring {
				retired, err := m.client.RetireVirtualService(ctx, &pb.RetireVirtualServiceRequest{Name: name, ExpectedToken: actual.Version.Token})
				if err != nil {
					return err
				}
				if retired.GetAccepted() == nil || !bytes.Equal(id, retired.Accepted.Incarnation) {
					return errIncomplete
				}
				actual.Version = retired.Accepted
			}
			if err := m.DeleteOwned(ctx, pb.Kind_KIND_VIRTUAL_SERVICE, name, actual.Version, current); err != nil {
				return err
			}
			continue
		}
		if err != nil && status.Code(err) != codes.NotFound {
			return err
		}
		if err := m.remember(pb.Kind_KIND_VIRTUAL_SERVICE, name, nil); err != nil {
			return err
		}
	}
	return nil
}

// Resume at the first unfinished service. The checkpoint already records
// completed module creations and parent removals.
func (m *process) inventoryOnce(ctx context.Context, snapshot *ServicesSnapshot, current func() bool) error {
	names := slices.Sorted(maps.Keys(snapshot.VirtualServices()))
	for _, name := range names[m.progress.Virtual:] {
		if err := m.reconcileVirtual(ctx, snapshot.VirtualServices()[name], current); err != nil {
			return fmt.Errorf("virtual service %q: %w", name, err)
		}
		m.progress.Virtual++
	}
	for _, name := range slices.Sorted(maps.Keys(snapshot.Modules())) {
		if m.state.Modules[name] != nil {
			continue
		}
		if err := m.applyModule(ctx, name, snapshot, current); err != nil {
			return fmt.Errorf("module %q: %w", name, err)
		}
	}
	return nil
}

var ErrCheckpointBusy = errors.New("checkpoint busy")

func (m *process) Projection(ctx context.Context, snapshot *ServicesSnapshot, row VIPService) (BindingIdentity, QuorumPolicy, error) {
	// remember replaces maps rather than changing them in place.
	select {
	case m.checkpoint <- struct{}{}:
	default:
		return BindingIdentity{}, QuorumPolicy{}, ErrCheckpointBusy
	}
	owned, virtual, masks := m.state.Modules[row.Module], m.state.Virtual, m.state.ExplicitTCP
	pending := m.state.DeletePending
	<-m.checkpoint
	if pending != nil && (pending.Kind == pb.Kind_KIND_MODULE_CONFIG && pending.Name == row.Module ||
		pending.Kind == pb.Kind_KIND_VIRTUAL_SERVICE && slices.Contains(row.VirtualServices, pending.Name)) {
		return BindingIdentity{}, QuorumPolicy{}, errIncomplete
	}
	identity := BindingIdentity{Module: hex.EncodeToString(owned), Services: map[string]string{}, tokens: map[string][]byte{}}
	policy := m.config.Quorum
	module, version, err := acceptedModule(ctx, m.client, row.Module)
	if err != nil {
		return identity, policy, err
	}
	if !bytes.Equal(owned, version.Incarnation) || module.GetMetadata() != snapshot.Modules()[row.Module].Metadata {
		return identity, policy, errIncomplete
	}
	for _, ref := range module.Confirmed.Members {
		if !bytes.Equal(virtual[ref.Name], ref.Incarnation) {
			return identity, policy, errIncomplete
		}
		if snapshot.VirtualServices()[ref.Name] == nil {
			identity.MarkRetiring(ref.Name)
		}
	}
	identity.SetModuleToken(version.Token)
	// Only an exact permutation can coast on the existing lease.
	if members := module.Confirmed.Members; len(members) == len(row.BindingOrder) && !identity.HasRetiring() {
		remaining := make(map[string]bool, len(members))
		for idx, name := range row.BindingOrder {
			remaining[name] = true
			if name != members[idx].Name {
				identity.MarkReordering()
			}
		}
		for _, member := range members {
			if !remaining[member.Name] {
				return identity, policy, errIncomplete
			}
			delete(remaining, member.Name)
		}
	}
	policy.Weights = map[string]map[string]uint64{}
	policy.Dynamic = map[string]map[string]QuorumSource{}
	for _, name := range row.VirtualServices {
		actual, err := m.readVirtual(ctx, name)
		if err != nil {
			return identity, policy, err
		}
		desired := snapshot.VirtualServices()[name]
		want := proto.CloneOf(desired.Descriptor)
		if mask, ok := masks[name]; !ok || mask&^explicitTCP(want.SessionTimeouts) != 0 {
			return identity, policy, errIncomplete
		}
		want.Parent, err = m.parentRef(ctx, want.Parent.Name)
		if err != nil {
			return identity, policy, err
		}
		if !bytes.Equal(actual.Version.Incarnation, virtual[name]) || !actual.Matches(want) {
			return identity, policy, errIncomplete
		}
		service := hex.EncodeToString(actual.Version.Incarnation)
		identity.PinService(name, service, actual.Version.Token)
		policy.Weights[service] = map[string]uint64{}
		policy.Dynamic[service] = map[string]QuorumSource{}
		for idx, member := range want.Reals.GetMembers() {
			state := actual.States[endpointKey(member.Key)]
			goal := desired.Reals[idx]
			if state.ConfiguredWeight != member.GetInitialWeight() || *state.AdminEnabled != goal.Enabled {
				return identity, policy, errIncomplete
			}
			real := hex.EncodeToString(state.Real.Incarnation)
			if goal.Source != nil {
				policy.Dynamic[service][real] = *goal.Source
			} else {
				policy.Weights[service][real] = *goal.Weight
			}
		}
	}
	return identity, policy, nil
}
