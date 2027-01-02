package l3b

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/identity"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/wlc"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

type modulePermit struct {
	Kind    pb.Kind
	Name    string
	Expires uint64
	Planned []byte
}

// ModulePublisher serializes L3B updates on one native attachment.
type ModulePublisher struct {

	// Publication takes writer then state. WLC releases state for status
	// reads and operational updates while workers switch generations.
	writer         *semaphore.Weighted
	state          *semaphore.Weighted
	publishingView *virtualView
	publishingWLC  *adaptiveState
	policy         operationPolicy
	owner          *agent.Agent
	options        []cpconfig.UpdateOption
	permits        map[string]modulePermit
	permitOrigin   time.Time
	inventories    map[inventoryScope]*nameInventory
	views          map[string]*virtualView
	unavailable    atomic.Bool
	cursorKey      []byte
	exports        PublisherExports
	retired        []*layout.CpModule
	retiredObjects []*layout.CpObject
	policies       map[*layout.CpObject]policyRevision
	cleanupPages   map[*layout.CpObject]*pb.VsStatusPageT
	selectors      map[string]*wlc.Selector
	adaptive       map[string]*adaptiveState
	serial         uint64
	sampling       bool
	growthAfter    string
}

// PublisherExports holds a standalone publisher's immutable snapshots.
//
// Inspect only between operations. The publisher owns all writes.
type PublisherExports struct {
	Bodies sync.Map // *layout.CpEntity to immutable []byte
	Bytes  uint64
}

// NewStandalonePublisher also returns the export inventory of this attachment.
func NewStandalonePublisher(owner *agent.Agent, options ...cpconfig.UpdateOption) (*ModulePublisher, *PublisherExports) {
	m := NewModulePublisher(owner, options...)
	return m, &m.exports
}

func hasRetainedL3B(generation *zone.Generation) bool {
	for _, entry := range generation.Modules() {
		if entry.Type == "l3b" || entry.Type == "set_mss" && entry.Agent == "l3b" {
			return true
		}
	}
	for _, entry := range generation.Objects() {
		if entry.Type == acceptedType || entry.Type == objectshm.SessionTableObjectType {
			return true
		}
	}
	return false
}

func newPublisher(owner *agent.Agent, policy operationPolicy, options []cpconfig.UpdateOption) *ModulePublisher {
	return &ModulePublisher{
		inventories: map[inventoryScope]*nameInventory{}, views: map[string]*virtualView{},
		owner: owner, policy: policy, options: options,
		permits: map[string]modulePermit{}, permitOrigin: time.Now(),
		policies:     map[*layout.CpObject]policyRevision{},
		cleanupPages: map[*layout.CpObject]*pb.VsStatusPageT{},
		selectors:    map[string]*wlc.Selector{}, adaptive: map[string]*adaptiveState{},
		cursorKey: identity.NewToken(),
		writer:    semaphore.NewWeighted(1), state: semaphore.NewWeighted(1),
	}
}

// NewModulePublisher starts a new permit domain on a matching native layout.
//
// A standalone publisher cannot reconstruct a previous writer's local indexes.
func NewModulePublisher(owner *agent.Agent, options ...cpconfig.UpdateOption) *ModulePublisher {
	defaults, _ := (PolicyConfig{}).Resolve()
	m := newPublisher(owner, defaults, options)
	if owner == nil {
		return m
	}
	generation, err := m.pinPublished(context.Background(), false)
	if err != nil {
		m.unavailable.Store(true)
		return m
	}
	defer generation.Release()
	m.unavailable.Store(hasRetainedL3B(generation) || objectshm.ReserveOwnership(owner) != nil)
	return m
}

// AvailabilityError takes precedence over request validation and lookup.
func (m *ModulePublisher) AvailabilityError() error {
	if m.unavailable.Load() {
		return status.Error(codes.Unavailable, "accepted inventory unavailable")
	}
	return nil
}

func (m *ModulePublisher) validateRequest(request interface{ Validate() error }) error {
	if err := m.AvailabilityError(); err != nil {
		return err
	}
	return xgrpc.ValidateRequest(request)
}

// Let an RPC survive a short maintenance pass without waiting indefinitely for a writer.
func (m *ModulePublisher) acquire(ctx context.Context) error {
	wait, cancel := context.WithTimeout(ctx, m.policy.AdmissionWait)
	defer cancel()
	if err := m.lock(wait); err != nil {
		return admissionError(ctx)
	}
	return nil
}

func (m *ModulePublisher) lock(ctx context.Context) error {
	if err := m.writer.Acquire(ctx, 1); err != nil {
		return err
	}
	if err := m.state.Acquire(ctx, 1); err != nil {
		m.writer.Release(1)
		return err
	}
	return nil
}

func (m *ModulePublisher) tryAcquire() bool {
	if !m.writer.TryAcquire(1) {
		return false
	}
	if !m.state.TryAcquire(1) {
		m.writer.Release(1)
		return false
	}
	return true
}

func (m *ModulePublisher) release() {
	m.state.Release(1)
	m.writer.Release(1)
}

// Report internal contention as Unavailable unless the caller canceled or timed out.
func admissionError(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	return status.Error(codes.Unavailable, "module publisher busy")
}

// Bind client tokens to this owner without rewriting the accepted objects.
func (m *ModulePublisher) version(incarnation, revision []byte) *pb.AcceptedVersionT {
	mac := hmac.New(sha256.New, m.cursorKey)
	mac.Write([]byte("mutation:"))
	mac.Write(incarnation)
	mac.Write(revision)
	return &pb.AcceptedVersionT{Incarnation: bytes.Clone(incarnation), Token: mac.Sum(nil)}
}

func (m *ModulePublisher) pinPublished(ctx context.Context, writing bool) (*zone.Generation, error) {
	if err := m.AvailabilityError(); err != nil {
		return nil, err
	}
	return pinOwner(ctx, m.owner, writing)
}

// Keep the allocator alive through candidate cleanup on supersession.
func pinOwner(ctx context.Context, owner *agent.Agent, writing bool) (*zone.Generation, error) {
	generation, err := cpconfig.PinOwner(ctx, owner, writing)
	if err != nil {
		if err != cpconfig.ErrSupersededOwner && ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	return generation, nil
}

func (m *ModulePublisher) pin(ctx context.Context, writing bool) (*zone.Generation, error) {
	generation, err := m.pinPublished(ctx, writing)
	if err != nil {
		return nil, err
	}
	if zone.WorkerAdoption(m.owner.Instance.Dp, generation.Gen, nil) != zone.WorkersAdopted {
		generation.ReleaseContext(ctx)
		if writing {
			cpconfig.DestroyReleasedContext(ctx, m.owner.Instance, m.owner.Agent)
		}
		return nil, status.Error(codes.Unavailable, "workers have not adopted the published generation")
	}
	return generation, nil
}

// Only retain allocations from this attachment. The native sweep owns
// superseded agents and releases their arenas once their readers drain.
func (m *ModulePublisher) retireModule(module *layout.CpModule) {
	if module != nil && module.Entity.Agent.Get() == m.owner.Agent {
		m.retired = append(m.retired, module)
	}
}

func (m *ModulePublisher) retireObject(object *layout.CpObject) {
	if object == nil || object.Entity.Agent.Get() != m.owner.Agent {
		return
	}
	m.retiredObjects = append(m.retiredObjects, object)
}

// Installation holds the generation lock. Never wait in reverse lock order.
func (m *ModulePublisher) reserveOwner(failure error) cpconfig.UpdateOption {
	control := m.owner.Instance.Cp
	var held bool
	return cpconfig.WithInstallReservation(func() error {
		held = atomic.CompareAndSwapUint32(&control.AgentLock.Locked, 0, 1)
		if !held || !agent.IsCurrent(control, m.owner.Agent) {
			return failure
		}
		return nil
	}, func() {
		if held {
			shm.UnlockSpin(&control.AgentLock.Locked)
		}
	})
}

func (m *ModulePublisher) beginWrite(ctx context.Context) (*zone.Generation, error) {
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	generation, err := m.pin(ctx, true)
	if err != nil {
		m.release()
		return nil, err
	}
	return generation, nil
}

// Check both arenas before each resize or reclamation.
// Once admitted, native allocation and destruction require allocator progress.
func (m *ModulePublisher) beginMaintenance(ctx context.Context) (*zone.Generation, error) {
	wait, cancel := context.WithTimeout(ctx, m.policy.AdmissionWait)
	defer cancel()
	if err := m.acquire(wait); err != nil {
		return nil, err
	}
	generation, err := m.pinMaintenance(wait, true)
	if err != nil {
		m.release()
		return nil, err
	}
	return generation, nil
}

// Dropping the last generation reference can itself free CP storage.
// Only the writer's owner hold makes the agent arena safe to inspect.
func (m *ModulePublisher) pinMaintenance(ctx context.Context, writing bool) (*zone.Generation, error) {
	if err := m.AvailabilityError(); err != nil {
		return nil, err
	}
	instance := m.owner.Instance
	lock := &instance.Cp.BlockAllocator.Lock.Locked
	if !instance.LockContext(ctx, lock) {
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	shm.UnlockSpin(lock)
	generation, err := m.pin(ctx, writing)
	if err != nil || !writing {
		return generation, err
	}
	lock = &m.owner.Agent.BlockAllocator.Lock.Locked
	if !instance.LockContext(ctx, lock) {
		generation.ReleaseContext(ctx)
		cpconfig.DestroyReleasedContext(ctx, instance, m.owner.Agent)
		return nil, status.FromContextError(ctx.Err()).Err()
	}
	shm.UnlockSpin(lock)
	return generation, nil
}

// A slow scan or publication may exhaust the original admission timeout.
func (m *ModulePublisher) finishMaintenance(ctx context.Context, generation *zone.Generation) {
	cleanup, cancel := context.WithTimeout(ctx, m.policy.AdmissionWait)
	defer cancel()
	m.finishWrite(cleanup, generation)
}

func (m *ModulePublisher) finishWrite(ctx context.Context, generation *zone.Generation) {
	generation.ReleaseContext(ctx)
	defer cpconfig.DestroyReleasedContext(ctx, m.owner.Instance, m.owner.Agent)
	if ctx.Err() != nil {
		return
	}
	m.reclaim(cpconfig.Retired(ctx, m.owner.Instance, m.owner.Agent, m.retired, m.retiredObjects))
}

func (m *ModulePublisher) reclaim(batch cpconfig.Retirement) {
	m.retired = slices.DeleteFunc(m.retired, func(module *layout.CpModule) bool {
		if !l3bshm.FreeBatch(batch, module) {
			return false
		}
		m.dropExport(&module.Entity)
		return true
	})
	m.retiredObjects = slices.DeleteFunc(m.retiredObjects, func(object *layout.CpObject) bool {
		if !objectshm.FreeBatch(batch, object) {
			return false
		}
		delete(m.policies, object)
		m.dropExport(&object.Entity)
		delete(m.cleanupPages, object)
		return true
	})
}

func (m *ModulePublisher) exists(ctx context.Context, kind pb.Kind, name string) (bool, error) {
	generation, err := m.pin(ctx, false)
	if err != nil {
		return false, err
	}
	defer generation.ReleaseContext(ctx)
	if kind != pb.KindModuleConfig {
		return generation.LookupObject(acceptedType, acceptedKey(kind, name)) != nil, nil
	}
	return generation.LookupModule("l3b", name) != nil, nil
}

// Permits live only in this publisher's monotonic clock domain.
func (m *ModulePublisher) permitMillis() uint64 {
	return uint64(time.Since(m.permitOrigin).Milliseconds())
}

func (m *ModulePublisher) checkExpiry(expires uint64) error {
	if m.permitMillis() >= expires {
		return status.Error(codes.Aborted, "expired create permit")
	}
	return nil
}

// Resolution shares writer ordering with creation. A queued create loses its
// grant; an already accepted create is visible in the pinned generation.
func (m *ModulePublisher) resolveCreation(ctx context.Context, kind pb.Kind, name string, planned []byte) (*pb.PrepareCreateResponseT, error) {
	generation, err := m.pinPublished(ctx, false)
	if err != nil {
		return nil, err
	}
	defer generation.ReleaseContext(ctx)
	response := &pb.PrepareCreateResponseT{ResolvedIncarnation: bytes.Clone(planned)}
	if kind == pb.KindModuleConfig {
		record, err := moduleRecord(generation, name)
		if err == nil {
			response.CurrentIncarnation = bytes.Clone(record.Incarnation[:])
		} else if status.Code(err) != codes.NotFound {
			return nil, err
		}
	} else {
		page, err := m.acceptedPage(generation, kind, name)
		if err == nil {
			response.CurrentIncarnation = page.Accepted.Incarnation
		} else if status.Code(err) != codes.NotFound {
			return nil, err
		}
	}
	for key, permit := range m.permits {
		if !bytes.Equal(permit.Planned, planned) {
			continue
		}
		if permit.Kind != kind || permit.Name != name {
			return nil, status.Error(codes.Aborted, "planned creation belongs to a different target")
		}
		delete(m.permits, key)
		break
	}
	return response, nil
}

func (m *ModulePublisher) PrepareCreate(ctx context.Context, request *pb.PrepareCreateRequestT) (*pb.PrepareCreateResponseT, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	name := request.Name
	kind := pb.Value(request.Kind)
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	defer m.release()
	if request.ResolveIncarnation != nil {
		return m.resolveCreation(ctx, kind, name, request.ResolveIncarnation)
	}
	exists, err := m.exists(ctx, kind, name)
	if err != nil {
		return nil, err
	}
	if exists {
		return nil, status.Error(codes.AlreadyExists, name)
	}
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	now := m.permitMillis()
	lifetime := m.policy.PermitLifetimeMs
	if len(m.permits) >= 16384 {
		maps.DeleteFunc(m.permits, func(key string, permit modulePermit) bool { return now >= permit.Expires })
	}
	if len(m.permits) >= 16384 {
		return nil, status.Error(codes.ResourceExhausted, "permit registry full")
	}
	grant, planned := identity.NewToken(), identity.NewToken()
	// Elapsed milliseconds fit in 44 bits, so adding a uint32 lifetime fits in uint64.
	m.permits[string(grant)] = modulePermit{Kind: kind, Name: name, Expires: now + uint64(lifetime), Planned: planned}
	return &pb.PrepareCreateResponseT{Permit: grant, ValidForMs: lifetime, PlannedIncarnation: bytes.Clone(planned)}, nil
}

func (m *ModulePublisher) CreateModuleConfig(ctx context.Context, request *pb.CreateModuleConfigRequestT) (*pb.CreateModuleConfigResponseT, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	config := request.Config
	name := config.Name
	generation, err := m.beginWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer m.release()
	defer m.finishWrite(ctx, generation)
	if err := m.checkCreate(generation, pb.KindModuleConfig, name, request.Permit); err != nil {
		return nil, err
	}
	if err := m.checkModuleSize(config); err != nil {
		return nil, err
	}
	config, err = m.confirmMembership(ctx, generation, config, nil)
	if err != nil {
		return nil, err
	}
	incarnations, rules, err := m.resolveBindings(ctx, generation, config.Confirmed)
	if err != nil {
		return nil, err
	}
	if err := checkConfirmed(config.Confirmed, incarnations); err != nil {
		return nil, err
	}
	planned := m.permits[string(request.Permit)].Planned
	accepted, err := m.publishModule(ctx, generation, config, planned, rules, request.Permit, 0, false)
	if err != nil {
		return nil, err
	}
	m.changeMembership(pb.KindModuleConfig, nil, name, accepted.Incarnation, nil)
	return &pb.CreateModuleConfigResponseT{Accepted: accepted}, nil
}

func (m *ModulePublisher) resolveBindings(ctx context.Context, generation *zone.Generation, bindings *pb.BindingListT) (map[string][]byte, []l3bshm.DestinationFilterRule, error) {
	incarnations := map[string][]byte{}
	rules := make([]l3bshm.DestinationFilterRule, len(bindings.Members))
	for idx, target := range bindings.Members {
		if err := ctx.Err(); err != nil {
			return nil, nil, status.FromContextError(err).Err()
		}
		name := target.Name
		page, err := m.pinnedExport(generation, pb.KindVirtualService, name)
		if status.Code(err) == codes.NotFound {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		incarnations[name] = page.Accepted.Incarnation
		if !bytes.Equal(incarnations[name], target.Incarnation) {
			break
		}
		service, _, _, err := decodeVirtual(name, page.Chunk)
		if err != nil || service.Validate() != nil {
			return nil, nil, status.Error(codes.Unavailable, "invalid linked service")
		}
		key := service.Key
		rule := &rules[idx]
		rule.VirtualService = acceptedKey(pb.KindVirtualService, name)
		address, _ := netip.AddrFromSlice(key.Vip)
		rule.VIP, rule.Port = address, key.Port
		switch pb.Value(key.Protocol) {
		case pb.TransportTcp:
			rule.Protocol = 6
		case pb.TransportUdp:
			rule.Protocol = 17
		}
		if address.Is4() {
			network, err := xnetip.ContiguousFromCIDR4(address, 32)
			if err != nil {
				return nil, nil, status.Error(codes.Unavailable, err.Error())
			}
			rule.Net4s = []xnetip.Contiguous[xnetip.Network4]{network}
			rule.ProtoRanges = filter.ProtoRanges{filter.NewProtoRange(1, filter.ExactSubtype(8))}
		} else {
			network, err := xnetip.ContiguousFromCIDR6(address, 128)
			if err != nil {
				return nil, nil, status.Error(codes.Unavailable, err.Error())
			}
			rule.Net6s = []xnetip.BiContiguous{xnetip.BiContiguousFromContiguous(network)}
			rule.ProtoRanges = filter.ProtoRanges{filter.NewProtoRange(58, filter.ExactSubtype(128))}
		}
		if key.Protocol == nil || pb.Value(key.Protocol) == pb.TransportTcp {
			rule.ProtoRanges = append(rule.ProtoRanges, filter.ProtoRanges{{From: 6 << 8, To: 6<<8 | 255}}...)
		}
		if key.Protocol == nil || pb.Value(key.Protocol) == pb.TransportUdp {
			rule.ProtoRanges = append(rule.ProtoRanges, filter.ProtoRanges{{From: 17 << 8, To: 17<<8 | 255}}...)
		}
	}
	return incarnations, rules, nil
}

func admissionFresh(deadline uint64) error {
	now, err := objectshm.MonotonicMillis()
	if err != nil || now >= deadline {
		return status.Error(codes.Aborted, "expired admission")
	}
	return nil
}

func (m *ModulePublisher) publishModule(ctx context.Context, generation *zone.Generation, config *pb.ModuleConfigT, incarnation []byte, rules []l3bshm.DestinationFilterRule, grant []byte, deadline uint64, compact bool) (*pb.AcceptedVersionT, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	name := config.Name
	module, err := l3bshm.NewConfigContext(ctx, m.owner, name, rules)
	if err != nil {
		return nil, publicationError(err)
	}
	record := (*layout.ModuleConfig)(unsafe.Pointer(module))
	m.state.Release(1)
	body, err := pb.EncodeModuleConfigExport(config)
	_ = m.state.Acquire(context.Background(), 1)
	if err != nil {
		m.retireModule(module)
		return nil, publicationError(err)
	}
	copy(record.Incarnation[:], incarnation)
	// A removed VIP can later occupy its old counter slot. Carry only live bindings.
	type echoKey struct {
		family  byte
		address [16]byte
	}
	prior := map[echoKey]bool{}
	previous := (*layout.ModuleConfig)(unsafe.Pointer(generation.LookupModule("l3b", name)))
	if previous != nil {
		record.AdmissionRequired = previous.AdmissionRequired
		for _, group := range unsafe.Slice(previous.EchoGroups.Get(), previous.EchoGroupCount) {
			prior[echoKey{group.Family, group.Address}] = true
		}
	}
	// Once individual addresses are forgotten, a managed module must
	// admit every new VIP, including one recreated after a restart.
	if compact {
		record.AdmissionRequired = 1
	}
	groups := unsafe.Slice(record.EchoGroups.Get(), record.EchoGroupCount)
	for idx := range groups {
		group := &groups[idx]
		present := prior[echoKey{group.Family, group.Address}]
		if !present && record.AdmissionRequired != 0 && deadline == 0 {
			m.retireModule(module)
			return nil, status.Error(codes.FailedPrecondition, "new VIP requires admission")
		}

	}
	// Unlinking the last child must not turn a later update into a first publication.
	if len(config.Services.Members) != 0 || len(config.ExcludedVips) != 0 {
		record.AdmissionRequired = 1
	}
	rand.Read(record.MutationToken[:])
	accepted := m.version(record.Incarnation[:], record.MutationToken[:])
	options := m.publicationOptions(ctx, generation, grant)
	if deadline != 0 {
		options = append(options, cpconfig.WithInstallCheck(func() error { return admissionFresh(deadline) }))
	}
	if err := m.storeExport(&module.Entity, body); err != nil {
		m.retireModule(module)
		return nil, err
	}
	if err := objectshm.PublishLinked(ctx, m.owner, generation, module, options...); err != nil {
		m.dropExport(&module.Entity)
		if cleanup := l3bshm.FreeContext(ctx, m.owner.Instance, module); cleanup != nil {
			m.retireModule(module)
			if ctx.Err() != nil {
				return nil, publicationError(err)
			}
			return nil, status.Errorf(codes.Unavailable, "publish: %v; release: %v", err, cleanup)
		}
		return nil, publicationError(err)
	}
	m.retireModule(generation.LookupModule("l3b", name))
	maps.DeleteFunc(m.permits, func(key string, permit modulePermit) bool {
		return permit.Kind == pb.KindModuleConfig && permit.Name == name
	})
	return accepted, nil
}

// Module links are unique and ordered. Native publication refuses removal
// of a linked object, so the pinned links identify their original targets.
func (m *ModulePublisher) moduleSnapshot(ctx context.Context, generation *zone.Generation, name string) (*pb.ModuleConfigT, *pb.AcceptedVersionT, error) {
	config, record, err := m.retainedModule(ctx, generation, name)
	if err != nil {
		return nil, nil, err
	}
	return config, m.version(record.Incarnation[:], record.MutationToken[:]), nil
}

func moduleRecord(generation *zone.Generation, name string) (*layout.ModuleConfig, error) {
	module := generation.LookupModule("l3b", name)
	if module == nil {
		return nil, status.Error(codes.NotFound, name)
	}
	record := (*layout.ModuleConfig)(unsafe.Pointer(module))
	if record.Incarnation == [32]byte{} || record.MutationToken == [32]byte{} || uint64(record.DestinationFilterRuleCount)+1 != module.ObjectCount || (module.ObjectCount != 0 && module.Objects.Get() == nil) {
		return nil, status.Error(codes.Unavailable, "inconsistent accepted module")
	}
	if record.EchoGroupCount > record.DestinationFilterRuleCount || (record.DestinationFilterRuleCount != 0 && (record.EchoGroupCount == 0 || record.EchoGroups.IsNil() || record.Bindings.IsNil())) {
		return nil, status.Error(codes.Unavailable, "missing module bindings")
	}
	return record, nil
}

func (m *ModulePublisher) retainedModule(ctx context.Context, generation *zone.Generation, name string) (*pb.ModuleConfigT, *layout.ModuleConfig, error) {
	record, err := moduleRecord(generation, name)
	if err != nil {
		return nil, nil, err
	}
	module := &record.CpModule
	view, err := pb.DecodeModuleConfigExport(m.exportFor(&module.Entity))
	config := view.UnPack()
	if err != nil || config == nil || config.Name != name || config.Validate() != nil || config.Confirmed == nil || uint64(len(config.Confirmed.Members))+1 != module.ObjectCount {
		return nil, nil, status.Error(codes.Unavailable, "invalid confirmed module export")
	}
	parents := make(map[string]*pb.ObjectRefT, len(config.Services.Members))
	for _, binding := range config.Services.Members {
		if err := ctx.Err(); err != nil {
			return nil, nil, status.FromContextError(err).Err()
		}
		parents[binding.Service.Name] = binding.Service
		parent := generation.LookupObject(acceptedType, acceptedKey(pb.KindService, binding.Service.Name))
		if parent == nil || !bytes.Equal((*layout.L3bVirtualServiceObject)(unsafe.Pointer(parent)).Incarnation[:], binding.Service.Incarnation) {
			return nil, nil, status.Error(codes.Unavailable, "inconsistent module parent")
		}
	}
	excluded := make(map[string]bool, len(config.ExcludedVips))
	for _, vip := range config.ExcludedVips {
		excluded[string(vip.Address)] = true
	}
	links := unsafe.Slice(module.Objects.Get(), module.ObjectCount)
	last := &links[len(links)-1]
	if !shm.Equal(last.Type[:], objectshm.OwnershipType) || !shm.Equal(last.Name[:], objectshm.OwnershipName) || generation.LookupObject(objectshm.OwnershipType, objectshm.OwnershipName) == nil {
		return nil, nil, status.Error(codes.Unavailable, "invalid ownership link")
	}
	for idx := range links[:len(links)-1] {
		if err := ctx.Err(); err != nil {
			return nil, nil, status.FromContextError(err).Err()
		}
		key := shm.String(links[idx].Name[:])
		object := generation.LookupObject(acceptedType, key)
		if object == nil || shm.String(links[idx].Type[:]) != acceptedType {
			return nil, nil, status.Error(codes.Unavailable, "invalid module link")
		}
		linked := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(object))
		if linked.Incarnation == [32]byte{} {
			return nil, nil, status.Error(codes.Unavailable, "incomplete linked service")
		}
		service, _, _, err := pb.DecodeVirtualState(m.exportFor(&object.Entity))
		if err != nil || acceptedKey(pb.KindVirtualService, service.Name) != key {
			return nil, nil, status.Error(codes.Unavailable, "inconsistent module link")
		}
		ref := config.Confirmed.Members[idx]
		if ref.Name != service.Name || !bytes.Equal(ref.Incarnation, linked.Incarnation[:]) ||
			service.Parent == nil || !pb.Equal(parents[service.Parent.Name], service.Parent) ||
			service.Key == nil || excluded[string(service.Key.Vip)] {
			return nil, nil, status.Error(codes.Unavailable, "invalid confirmed link")
		}
	}
	return config, record, nil
}

// GetModuleConfig reads the bindings and the module from a single generation.
func (m *ModulePublisher) GetModuleConfig(ctx context.Context, request *pb.GetModuleConfigRequestT) (*pb.GetModuleConfigResponseT, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	generation, err := m.pinPublished(ctx, false)
	if err != nil {
		return nil, err
	}
	defer generation.ReleaseContext(ctx)
	cursor, err := m.openCursor(snapshotCursor, pb.KindModuleConfig, request.Cursor, positionSize)
	if err != nil {
		return nil, err
	}
	config, accepted, err := m.moduleSnapshot(ctx, generation, request.Name)
	if len(request.Cursor) != 0 && status.Code(err) == codes.NotFound {
		return nil, status.Error(codes.Aborted, "module no longer exists")
	}
	if err != nil {
		return nil, err
	}
	body, err := pb.EncodeModuleConfigExport(config)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	page, err := m.snapshot(pb.KindModuleConfig, request.Name, cursor, &pb.SnapshotPageT{Accepted: accepted, EncodingVersion: 2, TotalBytes: uint64(len(body)), Chunk: body}, nil)
	if err != nil {
		return nil, err
	}
	return &pb.GetModuleConfigResponseT{Page: page}, nil
}

func (m *ModulePublisher) UpdateModuleConfig(ctx context.Context, request *pb.UpdateModuleConfigRequestT) (*pb.UpdateModuleConfigResponseT, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	config := request.Config
	generation, err := m.beginWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer m.release()
	defer m.finishWrite(ctx, generation)
	current, accepted, err := m.moduleSnapshot(ctx, generation, config.Name)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(accepted.Token, request.ExpectedToken) {
		return nil, status.Error(codes.Aborted, "stale module token")
	}
	if request.AdmitBeforeMs == nil && len(current.ExcludedVips) != 0 {
		excluded := make(map[string]bool, len(config.ExcludedVips))
		for _, vip := range config.ExcludedVips {
			excluded[string(vip.Address)] = true
		}
		for _, vip := range current.ExcludedVips {
			if !excluded[string(vip.Address)] {
				return nil, status.Error(codes.FailedPrecondition, "VIP readmission requires a publication and deadline")
			}
		}
	}
	if request.AdmitBeforeMs != nil {
		if !bytes.Equal(request.ExpectedPublication, publicationID(m.owner.Instance.Dp.InstanceIdx, generation.Gen)) {
			return nil, status.Error(codes.Aborted, "stale admission publication")
		}
		if err := admissionFresh(pb.Value(request.AdmitBeforeMs)); err != nil {
			return nil, err
		}
	}
	if err := m.checkModuleSize(config); err != nil {
		return nil, err
	}
	compact := len(request.CompactExcludedVips) != 0
	if compact {
		config, err = m.compactExclusions(ctx, generation, current, request)
	} else {
		var prior *pb.BindingListT
		if request.ExcludeOnly || request.AdmitBeforeMs == nil && len(current.Confirmed.Members) != 0 {
			prior = current.Confirmed
		}
		config, err = m.confirmMembership(ctx, generation, config, prior)
	}
	if err != nil {
		return nil, err
	}
	incarnations, rules, err := m.resolveBindings(ctx, generation, config.Confirmed)
	if err != nil {
		return nil, err
	}
	changed := !pb.Equal(config, current)
	err = checkConfirmed(config.Confirmed, incarnations)
	if err != nil {
		return nil, err
	}
	if changed {
		accepted, err = m.publishModule(ctx, generation, config, accepted.Incarnation, rules, nil, pb.Value(request.AdmitBeforeMs), compact)
		if err != nil {
			return nil, err
		}
	}
	return &pb.UpdateModuleConfigResponseT{Accepted: accepted}, nil
}

// ListModuleConfigs reports modules in exact public name order.
func (m *ModulePublisher) ListModuleConfigs(ctx context.Context, request *pb.ListModuleConfigsRequestT) (*pb.ListModuleConfigsResponseT, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	page, err := m.listAccepted(ctx, pb.KindModuleConfig, nil, request.Cursor, request.Limit)
	if err != nil {
		return nil, err
	}
	return &pb.ListModuleConfigsResponseT{Page: page}, nil
}

func (m *ModulePublisher) checkModuleSize(config *pb.ModuleConfigT) error {
	if confirmed := config.Confirmed; len(config.Services.Members) > m.policy.MaxBindings || confirmed != nil && len(confirmed.Members) > m.policy.MaxBindings {
		return status.Error(codes.ResourceExhausted, "module binding budget exceeded")
	}
	body, err := pb.EncodeModuleConfigExport(config)
	if err != nil {
		return publicationError(err)
	}
	if len(body) > m.policy.ExportBytes {
		return status.Error(codes.ResourceExhausted, "module export budget exceeded")
	}
	return nil
}

func (m *ModulePublisher) snapshot(kind pb.Kind, name string, cursor []byte, page *pb.SnapshotPageT, policyToken []byte) (*pb.SnapshotPageT, error) {
	revision := m.objectRevision(name, page.Accepted, page.EncodingVersion)
	if kind == pb.KindService {
		digest := sha256.Sum256(append(revision, policyToken...))
		revision = digest[:]
	}
	start, err := cursorPosition(cursor, revision, len(page.Chunk))
	if err != nil {
		return nil, err
	}
	end := min(start+m.policy.ResponseBytes-320, len(page.Chunk))
	page.Offset = uint64(start)
	page.Complete = end == len(page.Chunk)
	if !page.Complete {
		page.NextCursor = m.positionCursor(snapshotCursor, kind, revision, end)
	}
	page.Chunk = page.Chunk[start:end]
	return page, nil
}

type inventoryScope struct {
	kind   pb.Kind
	parent string
}

type nameInventory struct {
	Members  []*pb.ObjectSummaryT
	Revision []byte
}

func membershipScopes(kind pb.Kind, parent *pb.ObjectRefT) []inventoryScope {
	scopes := []inventoryScope{{kind: kind}}
	if parent != nil {
		scopes = append(scopes, inventoryScope{kind: kind, parent: string(parent.Incarnation)})
	}
	return scopes
}

// The writer holds the same admission permit as list readers until the
// successful publication and its index change are both visible.
func (m *ModulePublisher) changeMembership(kind pb.Kind, parent *pb.ObjectRefT, name string, incarnation []byte, key *pb.VsKeyT) {
	for _, scope := range membershipScopes(kind, parent) {
		index := m.inventories[scope]
		if index == nil {
			index = &nameInventory{}
			m.inventories[scope] = index
		}
		position, found := slices.BinarySearchFunc(index.Members, name, func(member *pb.ObjectSummaryT, target string) int { return strings.Compare(member.Ref.Name, target) })
		if found != (incarnation == nil) {
			m.unavailable.Store(true)
			return
		}
		if found {

			index.Members = slices.Delete(index.Members, position, position+1)
		} else {
			index.Members = slices.Insert(index.Members, position, &pb.ObjectSummaryT{Ref: &pb.ObjectRefT{Name: name, Incarnation: bytes.Clone(incarnation)}, Parent: pb.Clone(parent, pb.GetRootAsObjectRef), Key: pb.Clone(key, pb.GetRootAsVsKey)})
		}
		index.Revision = identity.NewToken()
	}
}

func (m *ModulePublisher) inventory(g *zone.Generation, kind pb.Kind, parent *pb.ObjectRefT, cursor []byte, limit int, release func()) (*pb.InventoryPageT, error) {
	index := m.inventoryIndex(kind, parent)
	members, revision := index.Members, index.Revision
	start, err := cursorPosition(cursor, revision, len(members))
	if err != nil {
		return nil, err
	}
	total := len(members)
	members = slices.Clone(members[start : start+min(total-start, limit, m.policy.ScanSteps)])
	release()
	page := &pb.InventoryPageT{MembershipRevision: bytes.Clone(revision)}
	remaining := m.policy.ResponseBytes - cursorOverhead - positionSize - 52
	for _, member := range members {
		row := pb.Clone(member, pb.GetRootAsObjectSummary)
		var accepted *pb.AcceptedVersionT
		if kind == pb.KindModuleConfig {
			record, err := moduleRecord(g, row.Ref.Name)
			if err != nil {
				return nil, err
			}
			accepted = m.version(record.Incarnation[:], record.MutationToken[:])
		} else {
			snapshot, err := m.pinnedExport(g, kind, row.Ref.Name)
			if err != nil {
				return nil, err
			}
			accepted = snapshot.Accepted
		}
		if !bytes.Equal(accepted.Incarnation, row.Ref.Incarnation) {
			return nil, status.Error(codes.Unavailable, "inconsistent inventory")
		}
		row.Token = accepted.Token
		remaining -= statusField(pb.Size(row))
		if remaining < 0 {
			if len(page.Members) == 0 {
				return nil, status.Error(codes.ResourceExhausted, "inventory row exceeds response budget")
			}
			break
		}
		page.Members = append(page.Members, row)
	}
	end := start + len(page.Members)
	page.Complete = end == total
	if !page.Complete {
		page.NextCursor = m.positionCursor(inventoryCursor, kind, revision, end)
	}
	return page, nil
}
