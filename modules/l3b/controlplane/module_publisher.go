package l3b

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"maps"
	"math"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"golang.org/x/sync/semaphore"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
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
	pb.UnimplementedL3BServiceServer
	// Publication takes writer then state. WLC releases state for status
	// reads and health admission while workers switch generations.
	writer         *semaphore.Weighted
	state          *semaphore.Weighted
	publishingView *virtualView
	publishingWLC  *adaptiveState
	admissionWait  time.Duration
	policy         operationPolicy
	owner          *agent.Agent
	options        []cpconfig.UpdateOption
	permits        map[string]modulePermit
	permitOrigin   time.Time
	inventories    map[inventoryScope]*nameInventory
	views          map[string]*virtualView
	unavailable    atomic.Bool
	cursorKey      []byte
	cursorSigner   ed25519.PrivateKey
	retired        []*layout.CpModule
	retiredObjects []retiredObject
	cleanupPages   map[*layout.CpObject]*pb.VsStatusPage
	health         map[string]*healthStream
	selectors      map[string]*wlc.Selector
	adaptive       map[string]*adaptiveState
	serial         uint64
	sampling       bool
	sessionDefault uint32
	sessionCeiling uint32
}

// NewModulePublisher starts a new permit domain on a matching native layout.
//
// A standalone publisher cannot reconstruct a previous writer's local indexes.
func NewModulePublisher(owner *agent.Agent, options ...cpconfig.UpdateOption) *ModulePublisher {
	m := newPublisher(owner, nil, options)
	if owner == nil {
		return m
	}
	generation, err := m.pinPublished(context.Background(), false)
	if err != nil {
		m.unavailable.Store(true)
		return m
	}
	defer generation.Release()
	for _, entry := range generation.Modules() {
		if entry.Type == "l3b" {
			m.unavailable.Store(true)
			return m
		}
	}
	for _, entry := range generation.Objects() {
		if entry.Type == acceptedType || entry.Type == objectshm.SessionTableObjectType {
			m.unavailable.Store(true)
			break
		}
	}
	return m
}

func newPublisher(owner *agent.Agent, health map[string]*healthStream, options []cpconfig.UpdateOption) *ModulePublisher {
	defaults, _ := (PolicyConfig{}).Resolve()
	m := &ModulePublisher{
		inventories: map[inventoryScope]*nameInventory{}, views: map[string]*virtualView{},
		owner: owner, health: health, options: options,
		permits: map[string]modulePermit{}, permitOrigin: time.Now(),
		cleanupPages: map[*layout.CpObject]*pb.VsStatusPage{},
		selectors:    map[string]*wlc.Selector{}, adaptive: map[string]*adaptiveState{},
		cursorKey: newIdentity(), cursorSigner: ed25519.NewKeyFromSeed(newIdentity()), sessionDefault: uint32(layout.L3sIndexSize),
		writer: semaphore.NewWeighted(1), state: semaphore.NewWeighted(1), admissionWait: 100 * time.Millisecond, policy: defaults,
	}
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
	if err := request.Validate(); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return nil
}

// Let an RPC survive a short maintenance pass without waiting indefinitely for a writer.
func (m *ModulePublisher) acquire(ctx context.Context) error {
	return m.admit(ctx, m.lock)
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

func (m *ModulePublisher) admit(ctx context.Context, lock func(context.Context) error) error {
	wait, cancel := context.WithTimeout(ctx, m.admissionWait)
	defer cancel()
	if err := lock(wait); err != nil {
		if ctx.Err() != nil {
			return status.FromContextError(ctx.Err()).Err()
		}
		return status.Error(codes.Unavailable, "module publisher busy")
	}
	return nil
}

// NewHealthPublisher binds the attachment to its trusted observation sources.
//
// A standalone publisher cannot reconstruct a previous writer's local indexes.
func NewHealthPublisher(owner *agent.Agent, assignments []HealthAssignment, options ...cpconfig.UpdateOption) (*ModulePublisher, error) {
	health, err := configureHealth(assignments)
	if err != nil {
		return nil, err
	}
	return newPublisher(owner, health, options), nil
}

// Bind client tokens to this owner without rewriting the accepted objects.
func (m *ModulePublisher) version(incarnation, revision []byte) *pb.AcceptedVersion {
	mac := hmac.New(sha256.New, m.cursorKey)
	mac.Write([]byte("mutation:"))
	mac.Write(incarnation)
	mac.Write(revision)
	return &pb.AcceptedVersion{Incarnation: bytes.Clone(incarnation), Token: mac.Sum(nil)}
}

// Publication precedes worker adoption. Check both the context and its
// acknowledgement while the generation still owns the expected contexts.
func workerAdoption(config *layout.DpConfig, generation *layout.CpConfigGen, observe func(int, *layout.DpWorker, pb.Adoption)) pb.Adoption {
	count := config.WorkerCount
	if count == 0 || generation == nil || generation.ConfigGenEctxCount != count ||
		config.Workers.Get() == nil || generation.ConfigGenEctxs.Get() == nil {
		return pb.Adoption_ADOPTION_UNAVAILABLE
	}
	workers := unsafe.Slice(config.Workers.Get(), count)
	roots := unsafe.Slice(generation.ConfigGenEctxs.Get(), count)
	seen := map[*layout.ConfigGenEctx]bool{}
	result := pb.Adoption_ADOPTION_ADOPTED
	for idx := range workers {
		worker, expected := workers[idx].Get(), roots[idx].Get()
		if worker == nil || atomic.LoadUint64(&worker.Idx) != uint64(idx) || expected == nil || seen[expected] || expected.CpConfigGen.Get() != generation {
			return pb.Adoption_ADOPTION_UNAVAILABLE
		}
		seen[expected] = true
		state := pb.Adoption_ADOPTION_ADOPTED
		if !workerAdopted(config, worker, expected, generation) {
			state = pb.Adoption_ADOPTION_PENDING
			result = state
		}
		if observe != nil {
			observe(idx, worker, state)
		}
	}
	return result
}

// External rounds install the context synchronously.
func workerAdopted(config *layout.DpConfig, worker *layout.DpWorker, expected *layout.ConfigGenEctx, generation *layout.CpConfigGen) bool {
	return worker.ConfigGenEctx.Load() == expected &&
		(config.ExternalWorkerRounds || atomic.LoadUint64(&worker.Gen) == generation.Gen)
}

func (m *ModulePublisher) pinPublished(ctx context.Context, writing bool) (*zone.Generation, error) {
	if err := m.AvailabilityError(); err != nil {
		return nil, err
	}
	return pinOwner(ctx, m.owner, writing)
}

// Keep the allocator alive through candidate cleanup on supersession.
func pinOwner(ctx context.Context, owner *agent.Agent, writing bool) (*zone.Generation, error) {
	instance := owner.Instance
	if !instance.DataplaneAlive() {
		return nil, status.Error(codes.Unavailable, "dataplane process unavailable")
	}
	generation, err := instance.PinContext(ctx)
	if err != nil {
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	control := instance.Cp
	if !instance.LockContext(ctx, &control.AgentLock.Locked) {
		generation.ReleaseContext(ctx)
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Error(codes.Unavailable, "dataplane process unavailable")
	}
	current := agent.IsCurrent(control, owner)
	if current && writing {
		atomic.AddUint64(&owner.Agent.LoadedEntityCount, 1)
	}
	shm.UnlockSpin(&control.AgentLock.Locked)
	if !current {
		generation.ReleaseContext(ctx)
		return nil, status.Error(codes.Unavailable, cpconfig.ErrSupersededOwner.Error())
	}
	return generation, nil
}

func (m *ModulePublisher) pin(ctx context.Context, writing bool) (*zone.Generation, error) {
	generation, err := m.pinPublished(ctx, writing)
	if err != nil {
		return nil, err
	}
	if workerAdoption(m.owner.Instance.Dp, generation.Gen, nil) != pb.Adoption_ADOPTION_ADOPTED {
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

type retiredObject struct {
	Object    *layout.CpObject
	RootOwner *layout.Agent
	Epoch     uint32
}

func (m *ModulePublisher) retireObject(object *layout.CpObject) {
	if object == nil || object.Entity.Agent.Get() != m.owner.Agent {
		return
	}
	item := retiredObject{Object: object}
	if bytes.HasPrefix(object.Name[:], []byte("group-")) {
		// The pinned generation still owns the root, even after takeover.
		record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(object))
		root := record.PolicyRoot.Get()
		item.RootOwner = root.CpObject.Entity.Agent.Get()
		item.Epoch = atomic.LoadUint32(&root.PolicyReaders) >> 30
	}
	m.retiredObjects = append(m.retiredObjects, item)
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

func (m *ModulePublisher) finishWrite(ctx context.Context, generation *zone.Generation) {
	generation.ReleaseContext(ctx)
	defer cpconfig.DestroyReleasedContext(ctx, m.owner.Instance, m.owner.Agent)
	if ctx.Err() != nil {
		return
	}
	m.retired = slices.DeleteFunc(m.retired, func(module *layout.CpModule) bool {
		return l3bshm.FreeContext(ctx, m.owner.Instance, module) == nil
	})
	retained := map[*layout.L3bVirtualServiceObject]bool{}
	m.retiredObjects = slices.DeleteFunc(m.retiredObjects, func(item retiredObject) bool {
		object := item.Object
		var root *layout.L3bVirtualServiceObject
		if item.RootOwner != nil {
			record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(object))
			if item.RootOwner == m.owner.Agent {
				root = record.PolicyRoot.Get()
			}
			if !m.unlinkPolicy(ctx, record, item) {
				retained[root] = true
				return false
			}
		}
		if bytes.HasPrefix(object.Name[:], []byte("root-")) && retained[(*layout.L3bVirtualServiceObject)(unsafe.Pointer(object))] {
			return false
		}
		if objectshm.FreeRetired(ctx, m.owner.Instance, object) != nil {
			retained[root] = true
			return false
		}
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
	if kind != pb.Kind_KIND_MODULE_CONFIG {
		return generation.LookupObject(acceptedType, acceptedKey(kind, name)) != nil, nil
	}
	return generation.LookupModule("l3b", name) != nil, nil
}

// Permits live only in this publisher's monotonic clock domain.
func (m *ModulePublisher) permitMillis() (uint64, error) {
	elapsed := time.Since(m.permitOrigin)
	if elapsed < 0 || elapsed == math.MaxInt64 {
		return 0, status.Error(codes.Unavailable, "permit clock unavailable")
	}
	return uint64(elapsed.Milliseconds()), nil
}

func (m *ModulePublisher) checkExpiry(expires uint64) error {
	now, err := m.permitMillis()
	if err != nil {
		return err
	}
	if now >= expires {
		return status.Error(codes.Aborted, "expired create permit")
	}
	return nil
}

// Resolution shares writer ordering with creation. A queued create loses its
// grant; an already accepted create is visible in the pinned generation.
func (m *ModulePublisher) resolveCreation(ctx context.Context, kind pb.Kind, name string, planned []byte) (*pb.PrepareCreateResponse, error) {
	generation, err := m.pinPublished(ctx, false)
	if err != nil {
		return nil, err
	}
	defer generation.ReleaseContext(ctx)
	response := &pb.PrepareCreateResponse{ResolvedIncarnation: bytes.Clone(planned)}
	if kind == pb.Kind_KIND_MODULE_CONFIG {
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

func (m *ModulePublisher) PrepareCreate(ctx context.Context, request *pb.PrepareCreateRequest) (*pb.PrepareCreateResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	name := request.GetName()
	kind := request.GetKind()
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
	now, err := m.permitMillis()
	if err != nil {
		return nil, err
	}
	lifetime := m.policy.PermitLifetimeMs
	if now > math.MaxUint64-uint64(lifetime) {
		return nil, status.Error(codes.Unavailable, "permit expiry overflow")
	}
	if len(m.permits) >= 16384 {
		maps.DeleteFunc(m.permits, func(key string, permit modulePermit) bool { return now >= permit.Expires })
	}
	if len(m.permits) >= 16384 {
		return nil, status.Error(codes.ResourceExhausted, "permit registry full")
	}
	grant, planned := newIdentity(), newIdentity()
	m.permits[string(grant)] = modulePermit{Kind: kind, Name: name, Expires: now + uint64(lifetime), Planned: planned}
	return &pb.PrepareCreateResponse{Permit: grant, ValidForMs: lifetime, PlannedIncarnation: bytes.Clone(planned)}, nil
}

func (m *ModulePublisher) CreateModuleConfig(ctx context.Context, request *pb.CreateModuleConfigRequest) (*pb.CreateModuleConfigResponse, error) {
	config := request.GetConfig()
	name := config.GetName()
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	generation, err := m.beginWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer m.release()
	defer m.finishWrite(ctx, generation)
	if err := m.checkCreate(generation, pb.Kind_KIND_MODULE_CONFIG, name, request.GetPermit()); err != nil {
		return nil, err
	}
	if err := m.policy.CheckModuleSize(config); err != nil {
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
	accepted, err := m.publishModule(ctx, generation, config, planned, rules, request.GetPermit(), 0, false)
	if err != nil {
		return nil, err
	}
	m.changeMembership(pb.Kind_KIND_MODULE_CONFIG, nil, name, accepted.Incarnation)
	return &pb.CreateModuleConfigResponse{Accepted: accepted}, nil
}

func (m *ModulePublisher) resolveBindings(ctx context.Context, generation *zone.Generation, bindings *pb.BindingList) (map[string][]byte, []l3bshm.DestinationFilterRule, error) {
	incarnations := map[string][]byte{}
	rules := make([]l3bshm.DestinationFilterRule, len(bindings.GetMembers()))
	for idx, target := range bindings.GetMembers() {
		if err := ctx.Err(); err != nil {
			return nil, nil, status.FromContextError(err).Err()
		}
		name := target.GetName()
		page, err := m.acceptedPage(generation, pb.Kind_KIND_VIRTUAL_SERVICE, name)
		if status.Code(err) == codes.NotFound {
			break
		}
		if err != nil {
			return nil, nil, err
		}
		incarnations[name] = page.GetAccepted().GetIncarnation()
		if !bytes.Equal(incarnations[name], target.GetIncarnation()) {
			break
		}
		service, _, _, err := pb.DecodeVirtualServiceExport(page.GetChunk())
		if err != nil || service.Validate() != nil {
			return nil, nil, status.Error(codes.Unavailable, "invalid linked service")
		}
		key := service.GetKey()
		rule := &rules[idx]
		rule.VirtualService = acceptedKey(pb.Kind_KIND_VIRTUAL_SERVICE, name)
		address, _ := netip.AddrFromSlice(key.GetVip())
		rule.VIP, rule.Port = address, key.Port
		switch key.GetProtocol() {
		case pb.Transport_TRANSPORT_TCP:
			rule.Protocol = 6
		case pb.Transport_TRANSPORT_UDP:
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
		if key.Protocol == nil || key.GetProtocol() == pb.Transport_TRANSPORT_TCP {
			rule.ProtoRanges = append(rule.ProtoRanges, filter.ProtoRanges{{From: 6 << 8, To: 6<<8 | 255}}...)
		}
		if key.Protocol == nil || key.GetProtocol() == pb.Transport_TRANSPORT_UDP {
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

func (m *ModulePublisher) publishModule(ctx context.Context, generation *zone.Generation, config *pb.ModuleConfig, incarnation []byte, rules []l3bshm.DestinationFilterRule, grant []byte, deadline uint64, compact bool) (*pb.AcceptedVersion, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	name := config.GetName()
	module, err := l3bshm.NewConfigContext(ctx, m.owner, name, rules)
	if err != nil {
		return nil, publicationError(err)
	}
	record := (*layout.ModuleConfig)(unsafe.Pointer(module))
	body, err := proto.Marshal(config)
	if err != nil {
		m.retireModule(module)
		return nil, publicationError(err)
	}
	data, ok := shmalloc.AllocArray[byte](&module.Entity.MemoryContext, uint64(len(body)))
	if !ok {
		m.retireModule(module)
		return nil, status.Error(codes.ResourceExhausted, "cannot retain module export")
	}
	copy(data, body)
	record.AcceptedExport.Set(&data[0])
	record.ExportSize = uint64(len(data))
	copy(record.Incarnation[:], incarnation)
	// A removed VIP can later occupy its old counter slot. Carry only live bindings.
	type echoKey struct {
		family  byte
		address [16]byte
	}
	prior := map[echoKey]uint64{}
	previous := (*layout.ModuleConfig)(unsafe.Pointer(generation.LookupModule("l3b", name)))
	if previous != nil {
		record.AdmissionRequired = previous.AdmissionRequired
		for _, group := range unsafe.Slice(previous.EchoGroups.Get(), previous.EchoGroupCount) {
			prior[echoKey{group.Family, group.Address}] = group.BindingEpoch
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
		epoch, present := prior[echoKey{group.Family, group.Address}]
		if !present && record.AdmissionRequired != 0 && deadline == 0 {
			m.retireModule(module)
			return nil, status.Error(codes.FailedPrecondition, "new VIP requires admission")
		}
		if validCounterEpoch(generation.Gen, epoch) {
			group.BindingEpoch = epoch
		}
		if group.BindingEpoch == 0 && generation.Gen.CounterEpochsExhausted == 0 {
			group.BindingEpoch = generation.Gen.Gen + 1
		}
	}
	// Unlinking the last child must not turn a later update into a first publication.
	if len(config.Services.Items()) != 0 || len(config.ExcludedVips) != 0 {
		record.AdmissionRequired = 1
	}
	rand.Read(record.MutationToken[:])
	copy(record.Metadata[:], config.GetMetadata())
	accepted := m.version(record.Incarnation[:], record.MutationToken[:])
	options := m.publicationOptions(ctx, generation, grant)
	if deadline != 0 {
		options = append(options, cpconfig.WithInstallCheck(func() error { return admissionFresh(deadline) }))
	}
	if err := cpconfig.UpdateModules(m.owner.Instance, []*layout.CpModule{module}, options...); err != nil {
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
		return permit.Kind == pb.Kind_KIND_MODULE_CONFIG && permit.Name == name
	})
	return accepted, nil
}

// Module links are unique and ordered. Native publication refuses removal
// of a linked object, so the pinned links identify their original targets.
func (m *ModulePublisher) moduleSnapshot(ctx context.Context, generation *zone.Generation, name string) (*pb.ModuleConfig, *pb.AcceptedVersion, error) {
	config, record, err := retainedModule(ctx, generation, name)
	if err != nil {
		return nil, nil, err
	}
	return config, m.version(record.Incarnation[:], record.MutationToken[:]), nil
}

func moduleRecord(generation *zone.Generation, name string) (*layout.ModuleConfig, error) {
	module := generation.LookupModule("l3b", name)
	// The native registry truncates lookup keys to the size of the stored field.
	if module == nil || !shm.Equal(module.Name[:], name) {
		return nil, status.Error(codes.NotFound, name)
	}
	record := (*layout.ModuleConfig)(unsafe.Pointer(module))
	if record.Incarnation == [32]byte{} || record.MutationToken == [32]byte{} || uint64(record.DestinationFilterRuleCount) != module.ObjectCount || (module.ObjectCount != 0 && module.Objects.Get() == nil) {
		return nil, status.Error(codes.Unavailable, "inconsistent accepted module")
	}
	if record.EchoGroupCount > record.DestinationFilterRuleCount || (module.ObjectCount != 0 && (record.EchoGroupCount == 0 || record.EchoGroups.IsNil() || record.Bindings.IsNil())) {
		return nil, status.Error(codes.Unavailable, "missing module bindings")
	}
	return record, nil
}

func retainedModule(ctx context.Context, generation *zone.Generation, name string) (*pb.ModuleConfig, *layout.ModuleConfig, error) {
	record, err := moduleRecord(generation, name)
	if err != nil {
		return nil, nil, err
	}
	module := &record.CpModule
	config := new(pb.ModuleConfig)
	if record.AcceptedExport.IsNil() || proto.Unmarshal(unsafe.Slice(record.AcceptedExport.Get(), record.ExportSize), config) != nil || config.Name != name || config.Validate() != nil || config.Confirmed == nil || uint64(len(config.Confirmed.Members)) != module.ObjectCount {
		return nil, nil, status.Error(codes.Unavailable, "invalid confirmed module export")
	}
	parents := make(map[string]*pb.ObjectRef, len(config.Services.Items()))
	for _, binding := range config.Services.Items() {
		if err := ctx.Err(); err != nil {
			return nil, nil, status.FromContextError(err).Err()
		}
		parents[binding.Service.Name] = binding.Service
		parent := generation.LookupObject(acceptedType, acceptedKey(pb.Kind_KIND_SERVICE, binding.Service.Name))
		if parent == nil || !bytes.Equal((*layout.L3bVirtualServiceObject)(unsafe.Pointer(parent)).Incarnation[:], binding.Service.Incarnation) {
			return nil, nil, status.Error(codes.Unavailable, "inconsistent module parent")
		}
	}
	excluded := make(map[string]bool, len(config.ExcludedVips))
	for _, vip := range config.ExcludedVips {
		excluded[string(vip)] = true
	}
	links := unsafe.Slice(module.Objects.Get(), module.ObjectCount)
	for idx := range links {
		if err := ctx.Err(); err != nil {
			return nil, nil, status.FromContextError(err).Err()
		}
		key := shm.String(links[idx].Name[:])
		object := generation.LookupObject(acceptedType, key)
		if object == nil || shm.String(links[idx].Type[:]) != acceptedType {
			return nil, nil, status.Error(codes.Unavailable, "invalid module link")
		}
		linked := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(object))
		if linked.AcceptedExport.Get() == nil || linked.Incarnation == [32]byte{} {
			return nil, nil, status.Error(codes.Unavailable, "incomplete linked service")
		}
		service, _, _, err := pb.DecodeVirtualServiceExport(unsafe.Slice(linked.AcceptedExport.Get(), linked.ExportSize))
		if err != nil || acceptedKey(pb.Kind_KIND_VIRTUAL_SERVICE, service.GetName()) != key {
			return nil, nil, status.Error(codes.Unavailable, "inconsistent module link")
		}
		ref := config.Confirmed.Members[idx]
		if ref.Name != service.Name || !bytes.Equal(ref.Incarnation, linked.Incarnation[:]) ||
			service.Parent == nil || !proto.Equal(parents[service.Parent.Name], service.Parent) ||
			service.Key == nil || excluded[string(service.Key.Vip)] {
			return nil, nil, status.Error(codes.Unavailable, "invalid confirmed link")
		}
	}
	return config, record, nil
}

// GetModuleConfig reads the bindings and the module from a single generation.
func (m *ModulePublisher) GetModuleConfig(ctx context.Context, request *pb.GetModuleConfigRequest) (*pb.GetModuleConfigResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	generation, err := m.pinPublished(ctx, false)
	if err != nil {
		return nil, err
	}
	defer generation.ReleaseContext(ctx)
	cursor, err := m.openCursor(snapshotCursor, pb.Kind_KIND_MODULE_CONFIG, request.GetCursor(), positionSize)
	if err != nil {
		return nil, err
	}
	config, accepted, err := m.moduleSnapshot(ctx, generation, request.GetName())
	if len(request.GetCursor()) != 0 && status.Code(err) == codes.NotFound {
		return nil, status.Error(codes.Aborted, "module no longer exists")
	}
	if err != nil {
		return nil, err
	}
	body, err := pb.EncodeModuleConfigExport(config)
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	page, err := m.snapshot(pb.Kind_KIND_MODULE_CONFIG, request.GetName(), cursor, &pb.SnapshotPage{Accepted: accepted, EncodingVersion: 2, TotalBytes: uint64(len(body)), Chunk: body}, nil)
	if err != nil {
		return nil, err
	}
	return &pb.GetModuleConfigResponse{Page: page}, nil
}

func (m *ModulePublisher) UpdateModuleConfig(ctx context.Context, request *pb.UpdateModuleConfigRequest) (*pb.UpdateModuleConfigResponse, error) {
	config := request.GetConfig()
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	generation, err := m.beginWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer m.release()
	defer m.finishWrite(ctx, generation)
	current, accepted, err := m.moduleSnapshot(ctx, generation, config.GetName())
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(accepted.GetToken(), request.GetExpectedToken()) {
		return nil, status.Error(codes.Aborted, "stale module token")
	}
	if request.AdmitBeforeMs == nil && len(current.ExcludedVips) != 0 {
		excluded := make(map[string]bool, len(config.ExcludedVips))
		for _, vip := range config.ExcludedVips {
			excluded[string(vip)] = true
		}
		for _, vip := range current.ExcludedVips {
			if !excluded[string(vip)] {
				return nil, status.Error(codes.FailedPrecondition, "VIP readmission requires a publication and deadline")
			}
		}
	}
	if request.AdmitBeforeMs != nil {
		if !bytes.Equal(request.ExpectedPublication, publicationID(m.owner.Instance.Dp.InstanceIdx, generation.Gen)) {
			return nil, status.Error(codes.Aborted, "stale admission publication")
		}
		if err := admissionFresh(request.GetAdmitBeforeMs()); err != nil {
			return nil, err
		}
	}
	if err := m.policy.CheckModuleSize(config); err != nil {
		return nil, err
	}
	compact := len(request.CompactExcludedVips) != 0
	if compact {
		config, err = compactExclusions(ctx, generation, current, request)
	} else {
		var prior *pb.BindingList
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
	changed := !proto.Equal(config, current)
	err = checkConfirmed(config.Confirmed, incarnations)
	if err != nil {
		return nil, err
	}
	if changed {
		accepted, err = m.publishModule(ctx, generation, config, accepted.GetIncarnation(), rules, nil, request.GetAdmitBeforeMs(), compact)
		if err != nil {
			return nil, err
		}
	}
	return &pb.UpdateModuleConfigResponse{Accepted: accepted}, nil
}

// ListModuleConfigs reports modules in exact public name order.
func (m *ModulePublisher) ListModuleConfigs(ctx context.Context, request *pb.ListModuleConfigsRequest) (*pb.ListModuleConfigsResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	page, err := m.listAccepted(ctx, pb.Kind_KIND_MODULE_CONFIG, nil, request.GetCursor(), request.GetLimit())
	if err != nil {
		return nil, err
	}
	return &pb.ListModuleConfigsResponse{Page: page}, nil
}

func (m operationPolicy) CheckModuleSize(config *pb.ModuleConfig) error {
	if max(len(config.GetServices().Items()), len(config.GetConfirmed().GetMembers())) > m.MaxBindings {
		return status.Error(codes.ResourceExhausted, "module binding budget exceeded")
	}
	// Readback reconstructs even an empty metadata field from shared memory.
	canonical := proto.CloneOf(config)
	canonical.Metadata = new(config.GetMetadata())
	body, err := pb.EncodeModuleConfigExport(canonical)
	if err != nil {
		return publicationError(err)
	}
	if len(body) > m.ExportBytes {
		return status.Error(codes.ResourceExhausted, "module export budget exceeded")
	}
	return nil
}

func (m *ModulePublisher) snapshot(kind pb.Kind, name string, cursor []byte, page *pb.SnapshotPage, policyToken []byte) (*pb.SnapshotPage, error) {
	revision := m.objectRevision(name, page.Accepted, page.EncodingVersion)
	if kind == pb.Kind_KIND_SERVICE {
		digest := sha256.Sum256(append(revision, policyToken...))
		revision = digest[:]
	}
	start, err := cursorPosition(cursor, revision, len(page.Chunk))
	if err != nil {
		return nil, err
	}
	end := min(start+m.policy.ResponseBytes-256, len(page.Chunk))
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

func (m inventoryScope) IsGlobal() bool { return m.parent == "" }

type nameInventory struct {
	Retiring map[string]bool
	Members  []*pb.ObjectRef
	Revision []byte
}

func membershipScopes(kind pb.Kind, parent *pb.ObjectRef) []inventoryScope {
	scopes := []inventoryScope{{kind: kind}}
	if parent != nil {
		scopes = append(scopes, inventoryScope{kind: kind, parent: string(parent.Incarnation)})
	}
	return scopes
}

// The writer holds the same admission permit as list readers until the
// successful publication and its index change are both visible.
func (m *ModulePublisher) changeMembership(kind pb.Kind, parent *pb.ObjectRef, name string, incarnation []byte) {
	for _, scope := range membershipScopes(kind, parent) {
		index := m.inventories[scope]
		if index == nil {
			index = &nameInventory{}
			m.inventories[scope] = index
		}
		position, found := slices.BinarySearchFunc(index.Members, name, func(member *pb.ObjectRef, target string) int { return strings.Compare(member.Name, target) })
		if found != (incarnation == nil) {
			m.unavailable.Store(true)
			return
		}
		if found {
			delete(index.Retiring, name)
			index.Members = slices.Delete(index.Members, position, position+1)
		} else {
			index.Members = slices.Insert(index.Members, position, &pb.ObjectRef{Name: name, Incarnation: bytes.Clone(incarnation)})
		}
		if len(index.Members) == 0 && scope.IsGlobal() && kind != pb.Kind_KIND_VIRTUAL_SERVICE {
			delete(m.inventories, scope)
		} else {
			index.Revision = newIdentity()
		}
	}
}

func (m *ModulePublisher) inventory(kind pb.Kind, parent *pb.ObjectRef, cursor []byte, limit int) (*pb.InventoryPage, error) {
	var members []*pb.ObjectRef
	var revision []byte
	index := m.inventories[inventoryScope{kind: kind, parent: string(parent.GetIncarnation())}]
	if kind == pb.Kind_KIND_VIRTUAL_SERVICE {
		index = m.membership(parent)
	}
	if index != nil {
		members, revision = index.Members, index.Revision
	}
	start, err := cursorPosition(cursor, revision, len(members))
	if err != nil {
		return nil, err
	}
	end := start
	remaining := m.policy.ResponseBytes - cursorOverhead - positionSize - 52
	for end < len(members) && end-start < min(limit, m.policy.ScanSteps) {
		remaining -= proto.Size(members[end]) + 6
		if index.Retiring[members[end].Name] {
			remaining -= len(members[end].Name) + 4
		}
		if remaining < 0 {
			break
		}
		end++
	}
	page := &pb.InventoryPage{Complete: end == len(members)}
	if kind == pb.Kind_KIND_VIRTUAL_SERVICE {
		page.MembershipRevision = bytes.Clone(revision)
	}
	for _, member := range members[start:end] {
		if index.Retiring[member.Name] {
			page.Retiring = append(page.Retiring, member.Name)
		}
		page.Members = append(page.Members, proto.CloneOf(member))
	}
	if !page.Complete {
		page.NextCursor = m.positionCursor(inventoryCursor, kind, revision, end)
	}
	return page, nil
}
