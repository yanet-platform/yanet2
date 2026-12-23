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
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"golang.org/x/sync/semaphore"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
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
	mu             *semaphore.Weighted
	admissionWait  time.Duration
	policy         operationPolicy
	owner          *agent.Agent
	options        []cpconfig.UpdateOption
	stagedBytes    int
	staged         map[string]map[endpointKey]*pb.StageRealRequest
	permits        map[string]modulePermit
	permitOrigin   time.Time
	links          map[string]*moduleLinks
	owners         map[string]map[string]*pb.ObjectRef
	inventories    map[inventoryScope]*nameInventory
	views          map[string]*virtualView
	recoveryFailed atomic.Bool
	pendingGrowth  string
	cursorKey      []byte
	cursorSigner   ed25519.PrivateKey
	retired        []*layout.CpModule
	retiredObjects []*layout.CpObject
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
func NewModulePublisher(owner *agent.Agent, options ...cpconfig.UpdateOption) *ModulePublisher {
	return newPublisher(owner, nil, options).Recover()
}

// Only a pending publisher can bind an owner or recover its inventory.
type pendingPublisher struct{ *ModulePublisher }

func (m pendingPublisher) Recover() *ModulePublisher {
	if err := m.recoverInventories(); err != nil {
		m.recoveryFailed.Store(true)
	} else if err := m.FinishGrowth(); err != nil {
		m.recoveryFailed.Store(true)
	}
	return m.ModulePublisher
}

func newPublisher(owner *agent.Agent, health map[string]*healthStream, options []cpconfig.UpdateOption) pendingPublisher {
	defaults, _ := (PolicyConfig{}).Resolve()
	return pendingPublisher{&ModulePublisher{
		owner: owner, health: health, options: options,
		permits: map[string]modulePermit{}, permitOrigin: time.Now(),
		cleanupPages: map[*layout.CpObject]*pb.VsStatusPage{},
		selectors:    map[string]*wlc.Selector{}, adaptive: map[string]*adaptiveState{},
		cursorKey: newIdentity(), cursorSigner: ed25519.NewKeyFromSeed(newIdentity()), sessionDefault: uint32(layout.L3sIndexSize),
		mu: semaphore.NewWeighted(1), admissionWait: 100 * time.Millisecond, policy: defaults,
	}}
}

// Recovery failure takes precedence over request validation and lookup.
func (m *ModulePublisher) RecoveryError() error {
	if m.recoveryFailed.Load() {
		return status.Error(codes.Unavailable, "accepted inventory unavailable")
	}
	return nil
}

func (m *ModulePublisher) validateRequest(request interface{ Validate() error }) error {
	if err := m.RecoveryError(); err != nil {
		return err
	}
	if err := request.Validate(); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return nil
}

// Let an RPC survive a short maintenance pass without waiting indefinitely for a writer.
func (m *ModulePublisher) acquire(ctx context.Context) error {
	wait, cancel := context.WithTimeout(ctx, m.admissionWait)
	defer cancel()
	if err := m.mu.Acquire(wait, 1); err != nil {
		if ctx.Err() != nil {
			return status.FromContextError(ctx.Err()).Err()
		}
		return status.Error(codes.Unavailable, "module publisher busy")
	}
	return nil
}

// NewHealthPublisher binds the attachment to its trusted observation sources.
func NewHealthPublisher(owner *agent.Agent, assignments []HealthAssignment, options ...cpconfig.UpdateOption) (*ModulePublisher, error) {
	health, err := configureHealth(assignments)
	if err != nil {
		return nil, err
	}
	return newPublisher(owner, health, options).Recover(), nil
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

func (m *ModulePublisher) pinCurrent() (*zone.Generation, error) {
	return m.pin(false)
}

func (m *ModulePublisher) pinPublished(writing bool) (*zone.Generation, error) {
	if err := m.RecoveryError(); err != nil {
		return nil, err
	}
	if descriptor, supervised := os.LookupEnv("YANET_L3B_DATAPLANE_PIDFD"); supervised {
		if descriptor != "3" || unix.PidfdSendSignal(3, 0, nil, 0) != nil {
			return nil, status.Error(codes.Unavailable, "dataplane process unavailable")
		}
		if events, err := unix.Poll([]unix.PollFd{{Fd: 3, Events: unix.POLLIN}}, 0); err != nil || events != 0 {
			return nil, status.Error(codes.Unavailable, "dataplane process unavailable")
		}
	}
	return pinOwner(m.owner, writing)
}

// Keep the allocator alive through candidate cleanup on supersession.
func pinOwner(owner *agent.Agent, writing bool) (*zone.Generation, error) {
	generation, err := owner.Instance.Pin()
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	control := owner.Instance.Cp
	shm.LockSpin(&control.AgentLock.Locked)
	current := agent.IsCurrent(control, owner)
	if current && writing {
		atomic.AddUint64(&owner.Agent.LoadedEntityCount, 1)
	}
	shm.UnlockSpin(&control.AgentLock.Locked)
	if !current {
		generation.Release()
		return nil, status.Error(codes.Unavailable, cpconfig.ErrSupersededOwner.Error())
	}
	return generation, nil
}

func (m *ModulePublisher) pin(writing bool) (*zone.Generation, error) {
	generation, err := m.pinPublished(writing)
	if err != nil {
		return nil, err
	}
	if workerAdoption(m.owner.Instance.Dp, generation.Gen, nil) != pb.Adoption_ADOPTION_ADOPTED {
		generation.Release()
		if writing {
			cpconfig.DestroyReleased(m.owner.Agent)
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
	if object != nil && object.Entity.Agent.Get() == m.owner.Agent {
		m.retiredObjects = append(m.retiredObjects, object)
	}
}

func (m *ModulePublisher) finishWrite(generation *zone.Generation) {
	generation.Release()
	defer cpconfig.DestroyReleased(m.owner.Agent)
	m.retired = slices.DeleteFunc(m.retired, func(module *layout.CpModule) bool {
		return l3bshm.Free(module) == nil
	})
	m.retiredObjects = slices.DeleteFunc(m.retiredObjects, func(object *layout.CpObject) bool {
		if objectshm.FreeRetired(object) != nil {
			return false
		}
		delete(m.cleanupPages, object)
		return true
	})
}

func (m *ModulePublisher) exists(kind pb.Kind, name string) (bool, error) {
	generation, err := m.pinCurrent()
	if err != nil {
		return false, err
	}
	defer generation.Release()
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
func (m *ModulePublisher) resolveCreation(kind pb.Kind, name string, planned []byte) (*pb.PrepareCreateResponse, error) {
	generation, err := m.pinPublished(false)
	if err != nil {
		return nil, err
	}
	defer generation.Release()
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
	if err := cpconfig.CheckModuleNames("l3b", name); kind == pb.Kind_KIND_MODULE_CONFIG && err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	defer m.mu.Release(1)
	if request.ResolveIncarnation != nil {
		return m.resolveCreation(kind, name, request.ResolveIncarnation)
	}
	exists, err := m.exists(kind, name)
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
	if err := cpconfig.CheckModuleNames("l3b", name); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	defer m.mu.Release(1)
	generation, err := m.pin(true)
	if err != nil {
		return nil, err
	}
	defer m.finishWrite(generation)
	if err := m.checkCreate(generation, pb.Kind_KIND_MODULE_CONFIG, name, request.GetPermit()); err != nil {
		return nil, err
	}
	if err := m.policy.CheckModuleSize(config); err != nil {
		return nil, err
	}
	incarnations, rules, err := m.resolveBindings(generation, config.GetBindings())
	if err != nil {
		return nil, err
	}
	if err := CheckModuleBindings(config.GetBindings(), incarnations); err != nil {
		return nil, err
	}
	planned := m.permits[string(request.Permit)].Planned
	accepted, err := m.publishModule(ctx, generation, config, planned, rules, request.GetPermit(), 0)
	if err != nil {
		return nil, err
	}
	m.changeMembership(pb.Kind_KIND_MODULE_CONFIG, nil, name, accepted.Incarnation)
	return &pb.CreateModuleConfigResponse{Accepted: accepted}, nil
}

func (m *ModulePublisher) resolveBindings(generation *zone.Generation, bindings *pb.BindingList) (map[string][]byte, []l3bshm.DestinationFilterRule, error) {
	incarnations := map[string][]byte{}
	rules := make([]l3bshm.DestinationFilterRule, len(bindings.GetMembers()))
	for idx, target := range bindings.GetMembers() {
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
		service, _, _, err := pb.DecodeRetainedVirtualService(page.GetChunk())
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

func (m *ModulePublisher) publishModule(ctx context.Context, generation *zone.Generation, config *pb.ModuleConfig, incarnation []byte, rules []l3bshm.DestinationFilterRule, grant []byte, deadline uint64) (*pb.AcceptedVersion, error) {
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	name := config.GetName()
	links, err := m.resolveLinks(config, incarnation, false)
	if err != nil {
		return nil, err
	}
	module, err := l3bshm.NewConfig(m.owner, name, rules)
	if err != nil {
		return nil, status.Error(codes.ResourceExhausted, err.Error())
	}
	record := (*layout.ModuleConfig)(unsafe.Pointer(module))
	copy(record.Incarnation[:], incarnation)
	// A removed VIP can later occupy its old counter slot. Carry only live bindings.
	type echoKey struct {
		family  byte
		address [16]byte
	}
	prior := map[echoKey]uint64{}
	previous := (*layout.ModuleConfig)(unsafe.Pointer(generation.LookupModule("l3b", name)))
	if previous != nil {
		for _, group := range unsafe.Slice(previous.EchoGroups.Get(), previous.EchoGroupCount) {
			if validCounterEpoch(generation.Gen, group.BindingEpoch) {
				prior[echoKey{group.Family, group.Address}] = group.BindingEpoch
			}
		}
	}
	groups := unsafe.Slice(record.EchoGroups.Get(), record.EchoGroupCount)
	for idx := range groups {
		group := &groups[idx]
		group.BindingEpoch = prior[echoKey{group.Family, group.Address}]
		if group.BindingEpoch == 0 && generation.Gen.CounterEpochsExhausted == 0 {
			group.BindingEpoch = generation.Gen.Gen + 1
		}
	}
	rand.Read(record.MutationToken[:])
	copy(record.Metadata[:], config.GetMetadata())
	accepted := m.version(record.Incarnation[:], record.MutationToken[:])
	options := m.publicationOptions(ctx, generation, grant)
	if deadline != 0 {
		options = append(options, cpconfig.WithInstallCheck(func() error { return admissionFresh(deadline) }))
	}
	if err := cpconfig.UpdateModules(m.owner.Instance, []*layout.CpModule{module}, options...); err != nil {
		if cleanup := l3bshm.Free(module); cleanup != nil {
			return nil, status.Errorf(codes.Unavailable, "publish: %v; release: %v", err, cleanup)
		}
		return nil, publicationError(err)
	}
	m.retireModule(generation.LookupModule("l3b", name))
	m.replaceLinks(name, links)
	maps.DeleteFunc(m.permits, func(key string, permit modulePermit) bool {
		return permit.Kind == pb.Kind_KIND_MODULE_CONFIG && permit.Name == name
	})
	return accepted, nil
}

// Module links are unique and ordered. Native publication refuses removal
// of a linked object, so the pinned links identify their original targets.
func (m *ModulePublisher) moduleSnapshot(generation *zone.Generation, name string) (*pb.ModuleConfig, *pb.AcceptedVersion, error) {
	config, record, err := retainedModule(generation, name)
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

func retainedModule(generation *zone.Generation, name string) (*pb.ModuleConfig, *layout.ModuleConfig, error) {
	record, err := moduleRecord(generation, name)
	if err != nil {
		return nil, nil, err
	}
	module := &record.CpModule
	config := &pb.ModuleConfig{Name: name, Bindings: &pb.BindingList{}, Metadata: new(shm.String(record.Metadata[:]))}
	links := unsafe.Slice(module.Objects.Get(), module.ObjectCount)
	for idx := range links {
		key := shm.String(links[idx].Name[:])
		object := generation.LookupObject(acceptedType, key)
		if object == nil || shm.String(links[idx].Type[:]) != acceptedType {
			return nil, nil, status.Error(codes.Unavailable, "invalid module link")
		}
		linked := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(object))
		if linked.AcceptedExport.Get() == nil || linked.Incarnation == [32]byte{} {
			return nil, nil, status.Error(codes.Unavailable, "incomplete linked service")
		}
		service, _, _, err := pb.DecodeRetainedVirtualService(unsafe.Slice(linked.AcceptedExport.Get(), linked.ExportSize))
		if err != nil || acceptedKey(pb.Kind_KIND_VIRTUAL_SERVICE, service.GetName()) != key {
			return nil, nil, status.Error(codes.Unavailable, "inconsistent module link")
		}
		config.Bindings.Members = append(config.Bindings.Members, &pb.ObjectRef{Name: service.GetName(), Incarnation: bytes.Clone(linked.Incarnation[:])})
	}
	return config, record, nil
}

// GetModuleConfig reads the bindings and the module from a single generation.
func (m *ModulePublisher) GetModuleConfig(ctx context.Context, request *pb.GetModuleConfigRequest) (*pb.GetModuleConfigResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	generation, err := m.pinPublished(false)
	if err != nil {
		return nil, err
	}
	defer generation.Release()
	cursor, err := m.openCursor(snapshotCursor, pb.Kind_KIND_MODULE_CONFIG, request.GetCursor(), positionSize)
	if err != nil {
		return nil, err
	}
	config, accepted, err := m.moduleSnapshot(generation, request.GetName())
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
	page, err := m.snapshot(pb.Kind_KIND_MODULE_CONFIG, request.GetName(), cursor, &pb.SnapshotPage{Accepted: accepted, EncodingVersion: 1, TotalBytes: uint64(len(body)), Chunk: body})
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
	if err := cpconfig.CheckModuleNames("l3b", config.GetName()); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	defer m.mu.Release(1)
	generation, err := m.pin(true)
	if err != nil {
		return nil, err
	}
	defer m.finishWrite(generation)
	current, accepted, err := m.moduleSnapshot(generation, config.GetName())
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(accepted.GetToken(), request.GetExpectedToken()) {
		return nil, status.Error(codes.Aborted, "stale module token")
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
	incarnations, rules, err := m.resolveBindings(generation, config.GetBindings())
	if err != nil {
		return nil, err
	}
	base := ModuleUpdateBase{Token: accepted.GetToken(), Config: current}
	changed, err := base.Changed(request, incarnations)
	if err != nil {
		return nil, err
	}
	if changed {
		accepted, err = m.publishModule(ctx, generation, config, accepted.GetIncarnation(), rules, nil, request.GetAdmitBeforeMs())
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
	page, _, err := m.listAccepted(ctx, pb.Kind_KIND_MODULE_CONFIG, &pb.ListScope{Module: request.GetModule()}, request)
	if err != nil {
		return nil, err
	}
	return &pb.ListModuleConfigsResponse{Page: page}, nil
}

func (m operationPolicy) CheckModuleSize(config *pb.ModuleConfig) error {
	if len(config.GetBindings().GetMembers()) > m.MaxBindings {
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

func (m operationPolicy) CheckRetainedPolicy(generation *zone.Generation) error {
	if generation.Gen == nil {
		return nil
	}
	for _, entry := range generation.Objects() {
		if entry.Type != acceptedType {
			continue
		}
		record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(generation.LookupObject(entry.Type, entry.Name)))
		if record == nil || record.AcceptedExport.IsNil() || record.ExportSize == 0 || record.ExportSize > uint64(m.ExportBytes) {
			return status.Errorf(codes.FailedPrecondition, "retained object %q incompatible with export budget", entry.Name)
		}
	}
	for _, entry := range generation.Modules() {
		if entry.Type != "l3b" {
			continue
		}
		config, _, err := retainedModule(generation, entry.Name)
		if err != nil {
			return err
		}
		if err := m.CheckModuleSize(config); err != nil {
			return err
		}
	}
	return nil
}

func (m *ModulePublisher) snapshot(kind pb.Kind, name string, cursor []byte, page *pb.SnapshotPage) (*pb.SnapshotPage, error) {
	revision := m.objectRevision(name, page.Accepted, page.EncodingVersion)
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

type nameInventory struct {
	Members  []*pb.ObjectRef
	Revision []byte
	Versions []byte
}

// Rebuild the owner's derived name indexes once, before serving any RPC.
func (m *ModulePublisher) recoverInventories() error {
	generation, err := m.pinPublished(false)
	if err != nil {
		return err
	}
	defer generation.Release()
	return m.IndexGeneration(generation)
}

const (
	growthRequested uint32 = 1
	growthArming    uint32 = 2
)

// The assigner can observe the published generation before the head store.
// The fixed worker roster was validated before taking the publication locks.
func switchGrowthHead(config *layout.DpConfig, table *layout.L3bSessionTableObject, front *layout.Fwmap) {
	workers := unsafe.Slice(config.Workers.Get(), config.WorkerCount)
	for idx := range workers {
		atomic.StoreUint32(&workers[idx].Get().GrowthFence, growthArming)
	}
	table.Table.Head.Store(front)
	for idx := range workers {
		atomic.StoreUint32(&workers[idx].Get().GrowthFence, growthRequested)
	}
}

// Reacquire all borrowed pointers after the read-only attachment check.
func (m *ModulePublisher) FinishGrowth() error {
	key := m.pendingGrowth
	if key == "" {
		return nil
	}
	generation, err := m.pinPublished(true)
	if err != nil {
		return err
	}
	defer m.finishWrite(generation)
	if err := m.IndexGeneration(generation); err != nil {
		return err
	}
	if m.pendingGrowth != key {
		return status.Error(codes.Unavailable, "pending session growth changed")
	}
	record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(generation.LookupObject(acceptedType, key)))
	table := record.VirtualService.SessionTable.Get()
	front := record.GrowthFront.Get()
	back := front.Next.Load()
	control := m.owner.Instance.Cp
	changed := status.Error(codes.Unavailable, "session growth lost authority")
	config := m.owner.Instance.Dp
	if config.WorkerCount == 0 || uint64(front.WorkerCount) != config.WorkerCount || config.Workers.IsNil() {
		return changed
	}
	workers := unsafe.Slice(config.Workers.Get(), config.WorkerCount)
	for idx := range workers {
		worker := workers[idx].Get()
		if worker == nil || atomic.LoadUint64(&worker.Idx) != uint64(idx) {
			return changed
		}
	}
	shm.LockSpin(&control.AgentLock.Locked)
	defer shm.UnlockSpin(&control.AgentLock.Locked)
	if !agent.IsCurrent(control, m.owner) {
		return changed
	}
	shm.LockSpin(&control.GenLock.Locked)
	defer shm.UnlockSpin(&control.GenLock.Locked)
	if control.CpConfigGen.Load() != generation.Gen || back == nil || front.Next.Load() != back ||
		table.Table.Head.Load() != back || back.Next.Load() != nil || table.Table.Stale.Load() != nil {
		return changed
	}
	switchGrowthHead(config, table, front)
	m.pendingGrowth = ""
	return nil
}

func (m *ModulePublisher) IndexGeneration(generation *zone.Generation) error {
	if !cpconfig.CheckModulePositions(generation, "l3b") {
		return status.Error(codes.Unavailable, "inconsistent L3B module position index")
	}
	m.pendingGrowth = ""
	m.inventories = map[inventoryScope]*nameInventory{}
	m.links = map[string]*moduleLinks{}
	m.owners = map[string]map[string]*pb.ObjectRef{}
	m.views = map[string]*virtualView{}
	for _, entry := range generation.Objects() {
		switch entry.Type {
		case acceptedType:
			if !strings.HasPrefix(entry.Name, "group-") && !strings.HasPrefix(entry.Name, "vs-") {
				return status.Error(codes.Unavailable, "unknown accepted object")
			}
		case objectshm.SessionTableObjectType:
			if !strings.HasPrefix(entry.Name, "vs-") || generation.LookupObject(acceptedType, entry.Name) == nil {
				return status.Error(codes.Unavailable, "orphan session table")
			}
		}
	}
	for _, entry := range generation.Modules() {
		if entry.Type != "l3b" {
			continue
		}
		record, err := moduleRecord(generation, entry.Name)
		if err != nil {
			return err
		}
		m.addRecovered(pb.Kind_KIND_MODULE_CONFIG, nil, entry.Name, record.Incarnation[:])
	}
	for _, kind := range []pb.Kind{pb.Kind_KIND_SERVICE, pb.Kind_KIND_VIRTUAL_SERVICE} {
		if err := m.recoverMembers(generation, kind); err != nil {
			return err
		}
	}
	if modules := m.inventories[inventoryScope{kind: pb.Kind_KIND_MODULE_CONFIG}]; modules != nil {
		for _, module := range modules.Members {
			config, _, err := retainedModule(generation, module.Name)
			if err != nil {
				return err
			}
			links, err := m.resolveLinks(config, module.Incarnation, true)
			if err != nil {
				return err
			}
			m.replaceLinks(module.Name, links)
		}
	}
	for _, index := range m.inventories {
		slices.SortFunc(index.Members, compareMembers)
		index.Revision = newIdentity()
	}
	return nil
}

func (m *ModulePublisher) addRecovered(kind pb.Kind, parent *pb.ObjectRef, name string, incarnation []byte) {
	member := &pb.ObjectRef{Name: name, Incarnation: bytes.Clone(incarnation)}
	for _, scope := range membershipScopes(kind, parent) {
		if m.inventories[scope] == nil {
			m.inventories[scope] = &nameInventory{}
		}
		index := m.inventories[scope]
		index.Members = append(index.Members, member)
	}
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
	if kind == pb.Kind_KIND_VIRTUAL_SERVICE {
		m.touchVirtual(parent, name)
	}
	for _, scope := range membershipScopes(kind, parent) {
		index := m.inventories[scope]
		if index == nil {
			index = &nameInventory{}
			m.inventories[scope] = index
		}
		position, found := slices.BinarySearchFunc(index.Members, name, func(member *pb.ObjectRef, target string) int { return strings.Compare(member.Name, target) })
		if found != (incarnation == nil) {
			m.recoveryFailed.Store(true)
			return
		}
		if found {
			index.Members = slices.Delete(index.Members, position, position+1)
		} else {
			index.Members = slices.Insert(index.Members, position, &pb.ObjectRef{Name: name, Incarnation: bytes.Clone(incarnation)})
		}
		if len(index.Members) == 0 {
			delete(m.inventories, scope)
		} else {
			index.Revision = newIdentity()
		}
	}
}

// A legacy link names a VS. Only its pinned parent participates in ownership.
type moduleLinks struct {
	Module    *pb.ObjectRef
	Services  []*pb.ObjectRef
	Virtual   []*pb.ObjectRef
	ByService map[string]*nameInventory
	Metadata  string
	Revision  []byte
	Versions  []byte
}

func compareMembers(left, right *pb.ObjectRef) int { return strings.Compare(left.Name, right.Name) }

func (m *ModulePublisher) resolveLinks(config *pb.ModuleConfig, incarnation []byte, recovering bool) (*moduleLinks, error) {
	links := &moduleLinks{ByService: map[string]*nameInventory{}, Metadata: config.GetMetadata(), Revision: newIdentity()}
	for _, target := range config.GetBindings().GetMembers() {
		view := m.views[target.Name]
		if view == nil || !bytes.Equal(view.incarnation[:], target.Incarnation) {
			return nil, status.Error(codes.Unavailable, "stale virtual service link")
		}
		parent := view.parent
		key := string(parent.Incarnation)
		if _, seen := links.ByService[key]; !seen {
			links.ByService[key] = &nameInventory{Revision: newIdentity()}
			owners := m.owners[key]
			if !recovering && len(owners) > 0 && !bytes.Equal(owners[config.Name].GetIncarnation(), incarnation) {
				return nil, status.Errorf(codes.FailedPrecondition, "service %q already has an owner", parent.Name)
			}
			links.Services = append(links.Services, parent)
		}
		links.Virtual = append(links.Virtual, proto.CloneOf(target))
	}
	slices.SortFunc(links.Virtual, compareMembers)
	slices.SortFunc(links.Services, compareMembers)
	for _, target := range links.Virtual {
		key := string(m.views[target.Name].parent.Incarnation)
		group := links.ByService[key]
		group.Members = append(group.Members, target)
	}
	links.Module = &pb.ObjectRef{Name: config.Name, Incarnation: bytes.Clone(incarnation)}
	return links, nil
}

func sameMember(a, b *pb.ObjectRef) bool { return proto.Equal(a, b) }

func (m *ModulePublisher) replaceLinks(name string, links *moduleLinks) {
	previous := m.links[name]
	revision := newIdentity()
	changed := false
	mark := func(key string) {
		changed = true
		if index := m.inventories[inventoryScope{kind: pb.Kind_KIND_VIRTUAL_SERVICE, parent: key}]; index != nil {
			index.Revision = revision
		}
	}
	if previous != nil {
		for key, before := range previous.ByService {
			if links != nil {
				// Preserve per-Service positions when a module only edits a sibling.
				if after := links.ByService[key]; after != nil && slices.EqualFunc(before.Members, after.Members, sameMember) {
					links.ByService[key] = before
					continue
				}
			}
			mark(key)
			delete(m.owners[key], name)
			if len(m.owners[key]) == 0 {
				delete(m.owners, key)
			}
		}
		delete(m.links, name)
	}
	if links != nil {
		m.links[name] = links
		for key := range links.ByService {
			if previous == nil || previous.ByService[key] == nil {
				mark(key)
			}
			if m.owners[key] == nil {
				m.owners[key] = map[string]*pb.ObjectRef{}
			}
			m.owners[key][name] = links.Module
		}
		if !changed && previous != nil {
			links.Revision, links.Versions = previous.Revision, previous.Versions
		}
	}
	if modules := m.inventories[inventoryScope{kind: pb.Kind_KIND_MODULE_CONFIG}]; modules != nil {
		modules.Versions = revision
	}
	if changed {
		for _, kind := range []pb.Kind{pb.Kind_KIND_SERVICE, pb.Kind_KIND_VIRTUAL_SERVICE} {
			if index := m.inventories[inventoryScope{kind: kind}]; index != nil {
				index.Revision = revision
			}
		}
	}
}

// Legacy identity-only pages survive metadata updates. Projected pages and
// real offsets also depend on the accepted revisions inside their scope.
func (m *ModulePublisher) touchVirtual(parent *pb.ObjectRef, name string) {
	revision := newIdentity()
	for _, scope := range membershipScopes(pb.Kind_KIND_VIRTUAL_SERVICE, parent) {
		if index := m.inventories[scope]; index != nil {
			index.Versions = revision
		}
	}
	if services := m.inventories[inventoryScope{kind: pb.Kind_KIND_SERVICE}]; services != nil {
		services.Versions = revision
	}
	key := string(parent.Incarnation)
	for owner := range m.owners[key] {
		links := m.links[owner]
		if _, bound := slices.BinarySearchFunc(links.Virtual, name, func(ref *pb.ObjectRef, name string) int { return strings.Compare(ref.Name, name) }); bound {
			links.ByService[key].Versions = revision
			links.Versions = revision
			m.inventories[inventoryScope{kind: pb.Kind_KIND_MODULE_CONFIG}].Versions = revision
		}
	}
}
