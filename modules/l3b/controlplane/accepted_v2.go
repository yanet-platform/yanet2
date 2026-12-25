package l3b

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"maps"
	"math"
	"math/bits"
	"net/netip"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"unsafe"

	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/wlc"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

const acceptedType = objectshm.VirtualServiceObjectType

// Registry names are shorter than the external names. The full name in
// the export is authoritative; never return a record on a digest alone.
func acceptedKey(kind pb.Kind, name string) string {
	digest := sha256.Sum256([]byte(name))
	prefix := "vs-"
	if kind == pb.Kind_KIND_SERVICE {
		prefix = "group-"
	}
	return prefix + hex.EncodeToString(digest[:])
}

func newIdentity() []byte {
	identity := make([]byte, 32)
	rand.Read(identity)
	return identity
}

func servicePolicyToken(record *layout.L3bVirtualServiceObject) []byte {
	if record.PolicyToken == [32]byte{} {
		return nil
	}
	return bytes.Clone(record.PolicyToken[:])
}

// The writer charges candidates and pinned predecessors against one arena-sized budget.
func (m *ModulePublisher) storeExport(entity *layout.CpEntity, body []byte) error {
	limit := atomic.LoadUint64(&m.owner.Agent.MemoryLimit)
	size := uint64(len(body))
	if size > limit || m.exports.Bytes > limit-size {
		return status.Error(codes.ResourceExhausted, "retained export budget exceeded")
	}
	m.exports.Bytes += size
	m.exports.Bodies.Store(entity, body)
	return nil
}

func (m *ModulePublisher) dropExport(entity *layout.CpEntity) {
	if value, ok := m.exports.Bodies.LoadAndDelete(entity); ok {
		m.exports.Bytes -= uint64(len(value.([]byte)))
	}
}

// Store before publication so a reader can resolve the new generation
// during worker adoption. Reclaim only after the last native pin drains.
func (m *ModulePublisher) exportFor(entity *layout.CpEntity) []byte {
	value, _ := m.exports.Bodies.Load(entity)
	body, _ := value.([]byte)
	return body
}

func (m *ModulePublisher) pinnedExport(generation *zone.Generation, kind pb.Kind, name string) (*pb.SnapshotPage, error) {
	object := generation.LookupObject(acceptedType, acceptedKey(kind, name))
	if object == nil {
		return nil, status.Error(codes.NotFound, name)
	}
	record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(object))
	body := m.exportFor(&object.Entity)
	if len(body) == 0 || record.Incarnation == [32]byte{} || record.MutationToken == [32]byte{} {
		return nil, status.Error(codes.Unavailable, "incomplete accepted record")
	}
	encoding := uint32(1)
	if kind == pb.Kind_KIND_SERVICE {
		encoding = 2
	}
	return &pb.SnapshotPage{
		Accepted:        m.version(record.Incarnation[:], record.MutationToken[:]),
		EncodingVersion: encoding, TotalBytes: uint64(len(body)), Complete: true,
		Chunk: body,
	}, nil
}

func (m *ModulePublisher) acceptedService(generation *zone.Generation, name string) (*pb.SnapshotPage, *pb.ServiceState, error) {
	page, err := m.pinnedExport(generation, pb.Kind_KIND_SERVICE, name)
	if err != nil {
		return nil, nil, err
	}
	state, err := pb.DecodeServiceState(page.Chunk)
	if err != nil || name != state.GetName() {
		return nil, nil, status.Error(codes.Unavailable, "accepted export identity mismatch")
	}
	return page, state, nil
}

func (m *ModulePublisher) acceptedPage(generation *zone.Generation, kind pb.Kind, name string) (*pb.SnapshotPage, error) {
	if kind == pb.Kind_KIND_SERVICE {
		page, _, err := m.acceptedService(generation, name)
		return page, err
	}
	page, err := m.pinnedExport(generation, kind, name)
	if err != nil {
		return nil, err
	}
	if _, _, _, err := decodeVirtual(name, page.Chunk); err != nil {
		return nil, err
	}
	return page, nil
}

func decodeVirtual(name string, body []byte) (*pb.VirtualService, uint32, []pb.AcceptedRealState, error) {
	service, slots, states, err := pb.DecodeVirtualServiceExport(body)
	if err != nil || service.GetName() != name {
		return nil, 0, nil, status.Error(codes.Unavailable, "accepted export identity mismatch")
	}
	return service, slots, states, nil
}

func (m *ModulePublisher) readAccepted(ctx context.Context, kind pb.Kind, name string, cursor []byte) (*pb.SnapshotPage, error) {
	// The committed export precedes worker adoption and cannot establish readiness.
	generation, err := m.pinPublished(ctx, false)
	if err != nil {
		return nil, err
	}
	defer generation.ReleaseContext(ctx)
	cursor, err = m.openCursor(snapshotCursor, kind, cursor, positionSize)
	if err != nil {
		return nil, err
	}
	// The cursor binds the name and immutable version checked on page one.
	read := m.pinnedExport
	if len(cursor) == 0 {
		read = m.acceptedPage
	}
	page, err := read(generation, kind, name)
	if len(cursor) != 0 && status.Code(err) == codes.NotFound {
		return nil, status.Error(codes.Aborted, "object no longer exists")
	}
	if err != nil {
		return nil, err
	}
	var token []byte
	if kind == pb.Kind_KIND_SERVICE {
		record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(generation.LookupObject(acceptedType, acceptedKey(kind, name))))
		token = servicePolicyToken(record)
	}
	page, err = m.snapshot(kind, name, cursor, page, token)
	if err != nil {
		return nil, err
	}
	page.Chunk = bytes.Clone(page.Chunk)
	return page, nil
}

func (m *ModulePublisher) GetService(ctx context.Context, request *pb.GetServiceRequest) (*pb.GetServiceResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	page, err := m.readAccepted(ctx, pb.Kind_KIND_SERVICE, request.GetName(), request.GetCursor())
	if err != nil {
		return nil, err
	}
	return &pb.GetServiceResponse{Page: page}, nil
}

func (m *ModulePublisher) GetVirtualService(ctx context.Context, request *pb.GetVirtualServiceRequest) (*pb.GetVirtualServiceResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	page, err := m.readAccepted(ctx, pb.Kind_KIND_VIRTUAL_SERVICE, request.GetName(), request.GetCursor())
	if err != nil {
		return nil, err
	}
	return &pb.GetVirtualServiceResponse{Page: page}, nil
}

func (m *ModulePublisher) listAccepted(ctx context.Context, kind pb.Kind, parent *pb.ObjectRef, cursor []byte, limit uint32) (*pb.InventoryPage, error) {
	records, err := m.policy.Records(limit)
	if err != nil {
		return nil, err
	}
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	release := sync.OnceFunc(m.release)
	defer release()
	generation, err := m.pin(ctx, false)
	if err != nil {
		return nil, err
	}
	defer generation.ReleaseContext(ctx)
	cursor, err = m.openCursor(inventoryCursor, kind, cursor, positionSize)
	if err != nil {
		return nil, err
	}
	if parent != nil {
		page, err := m.acceptedPage(generation, pb.Kind_KIND_SERVICE, parent.GetName())
		if err != nil {
			if len(cursor) != 0 && status.Code(err) == codes.NotFound {
				return nil, status.Error(codes.Aborted, "parent no longer exists")
			}
			return nil, err
		}
		if !bytes.Equal(page.GetAccepted().GetIncarnation(), parent.GetIncarnation()) {
			return nil, status.Error(codes.Aborted, "stale service filter")
		}
	}
	return m.inventory(kind, parent, cursor, records, release)
}

func validSessionLayers(table *layout.L3bSessionTableObject, front *layout.Fwmap, workers uint64, slots uint32) bool {
	if table.WorkerCursors.IsNil() || workers == 0 || workers != uint64(table.WorkerCount) ||
		front == nil || front.IndexSize != slots {
		return false
	}
	valid := func(layer *layout.Fwmap) bool {
		return statemap.MatchesLayer(layer, statemap.Config{
			KeySize: uint16(unsafe.Sizeof(layout.L3sKey{})), ValueSize: uint16(unsafe.Sizeof(layout.L3sValue{})),
			WorkerCount: table.WorkerCount, IndexSize: layer.IndexSize, ExtraBucketCount: max(1, layer.IndexSize/16),
			PromoteValueFunction: layout.FwmapPromoteValueKeepOld,
		})
	}
	if !valid(front) {
		return false
	}
	// The pinned generation protects linked layers, not a detached allocation.
	back := front.Next.Load()
	return back == nil || back.IndexSize <= slots/2 && back.Next.Load() == nil && valid(back)
}

// Size the longest missing:<uint64> revision with a full policy token.
func protectiveSize(state *pb.ServiceState) int {
	return proto.Size(&pb.ServiceState{
		Name: state.Name, PolicyRef: state.PolicyRef, PolicyToken: make([]byte, 32),
		Policy: &pb.PolicyBinding{PolicyRef: state.PolicyRef, Revision: "missing:18446744073709551615", DenyAll: new(true)},
	})
}

// The descriptor is length-delimited; setting retiring can also grow its length prefix.
func retirementSize(vs *pb.VirtualService, size int) int {
	if vs.Retiring {
		return size
	}
	active := protowire.SizeBytes(proto.Size(vs))
	vs.Retiring = true
	retiring := protowire.SizeBytes(proto.Size(vs))
	vs.Retiring = false
	return size + retiring - active
}

func (m *ModulePublisher) deleteAccepted(ctx context.Context, kind pb.Kind, name string, token []byte) error {
	if err := m.acquire(ctx); err != nil {
		return err
	}
	defer m.release()
	pin := m.pin
	if kind == pb.Kind_KIND_VIRTUAL_SERVICE {
		// unbound reports incomplete worker removal as a deletion precondition.
		pin = m.pinPublished
	}
	generation, err := pin(ctx, true)
	if err != nil {
		return err
	}
	defer m.finishWrite(ctx, generation)
	var accepted *pb.AcceptedVersion
	var parent *pb.ObjectRef
	switch kind {
	case pb.Kind_KIND_MODULE_CONFIG:
		_, accepted, err = m.moduleSnapshot(ctx, generation, name)
	case pb.Kind_KIND_VIRTUAL_SERVICE:
		page, err := m.pinnedExport(generation, kind, name)
		if err != nil {
			return err
		}
		service, _, _, err := decodeVirtual(name, page.Chunk)
		if err != nil {
			return err
		}
		accepted, parent = page.Accepted, service.Parent
		if !service.Retiring && bytes.Equal(accepted.Token, token) {
			return status.Error(codes.FailedPrecondition, "retire virtual service first")
		}
	default:
		var page *pb.SnapshotPage
		page, err = m.acceptedPage(generation, kind, name)
		accepted = page.GetAccepted()
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(accepted.GetToken(), token) {
		return status.Error(codes.Aborted, "stale deletion token")
	}
	options := m.publicationOptions(ctx, generation, nil)
	if kind == pb.Kind_KIND_MODULE_CONFIG {
		for _, function := range generation.Functions() {
			for _, chain := range function.Chains {
				for _, module := range chain.Modules {
					if module.Type == "l3b" && module.Name == name {
						return status.Error(codes.FailedPrecondition, "module is referenced by a function")
					}
				}
			}
		}
		err = cpconfig.DeleteModule(m.owner.Instance, "l3b", name, options...)
		if err == nil {
			m.retireModule(generation.LookupModule("l3b", name))
		}
	} else {
		key := acceptedKey(kind, name)
		object := generation.LookupObject(acceptedType, key)
		if err := m.unbound(ctx, generation, kind, name); err != nil {
			return err
		}
		objects := []*layout.CpObject{object}
		if kind == pb.Kind_KIND_SERVICE {
			root := policyRoot(generation, key)
			if root == nil {
				return status.Error(codes.Unavailable, "missing policy root")
			}
			objects = append(objects, &root.CpObject)
			if index := m.inventories[inventoryScope{kind: pb.Kind_KIND_VIRTUAL_SERVICE, parent: string(accepted.Incarnation)}]; index != nil && len(index.Members) > 0 {
				return status.Error(codes.FailedPrecondition, "service still has members")
			}
		} else {
			table := generation.LookupObject(objectshm.SessionTableObjectType, key)
			record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(object))
			if table == nil || record.VirtualService.SessionTable.Get() != (*layout.L3bSessionTableObject)(unsafe.Pointer(table)) {
				return status.Error(codes.Unavailable, "inconsistent session table")
			}
			objects = append(objects, table)
		}
		err = cpconfig.DeleteObjectsIfCurrent(m.owner.Instance, objects, options...)
		if err == nil {
			if kind == pb.Kind_KIND_VIRTUAL_SERVICE {
				// Every version of the deleted incarnation shared this table.
				table := objects[1]
				if table.Entity.Agent.Get() == m.owner.Agent {
					m.cleanupPages[table] = &pb.VsStatusPage{
						Vs:     &pb.ObjectRef{Name: name, Incarnation: accepted.Incarnation},
						Parent: parent,
						VsState: &pb.VsRuntime{Cleanup: &pb.CleanupStatus{
							Availability: pb.Availability_AVAILABILITY_AVAILABLE,
							Provenance:   publicationID(m.owner.Instance.Dp.InstanceIdx, generation.Gen),
						}},
						End: &pb.PageEnd{Complete: true},
					}
				}
				delete(m.views, name)
				delete(m.selectors, name)
				delete(m.adaptive, name)
			}
			if kind == pb.Kind_KIND_SERVICE {
				delete(m.inventories, inventoryScope{kind: pb.Kind_KIND_VIRTUAL_SERVICE, parent: string(accepted.Incarnation)})
			}
			for _, removed := range objects {
				m.retireObject(removed)
			}
		}
	}
	if errors.Is(err, cpconfig.ErrObjectLinked) || errors.Is(err, cpconfig.ErrMissingModule) {
		return status.Error(codes.FailedPrecondition, err.Error())
	}
	if err != nil {
		return publicationError(err)
	}
	m.changeMembership(kind, parent, name, nil)
	return nil
}

// DeleteService refuses removal while any live child still names this incarnation.
func (m *ModulePublisher) DeleteService(ctx context.Context, request *pb.DeleteServiceRequest) (*pb.DeleteServiceResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	if err := m.deleteAccepted(ctx, pb.Kind_KIND_SERVICE, request.GetName(), request.GetExpectedToken()); err != nil {
		return nil, err
	}
	return &pb.DeleteServiceResponse{}, nil
}

// DeleteVirtualService removes the service and its table in one publication.
func (m *ModulePublisher) DeleteVirtualService(ctx context.Context, request *pb.DeleteVirtualServiceRequest) (*pb.DeleteVirtualServiceResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	if err := m.deleteAccepted(ctx, pb.Kind_KIND_VIRTUAL_SERVICE, request.GetName(), request.GetExpectedToken()); err != nil {
		return nil, err
	}
	return &pb.DeleteVirtualServiceResponse{}, nil
}

// DeleteModuleConfig checks detached functions as well as running chains.
func (m *ModulePublisher) DeleteModuleConfig(ctx context.Context, request *pb.DeleteModuleConfigRequest) (*pb.DeleteModuleConfigResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	if err := m.deleteAccepted(ctx, pb.Kind_KIND_MODULE_CONFIG, request.GetName(), request.GetExpectedToken()); err != nil {
		return nil, err
	}
	return &pb.DeleteModuleConfigResponse{}, nil
}

// ListServices returns one page of the service namespace.
func (m *ModulePublisher) ListServices(ctx context.Context, request *pb.ListServicesRequest) (*pb.ListServicesResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	page, err := m.listAccepted(ctx, pb.Kind_KIND_SERVICE, nil, request.GetCursor(), request.GetLimit())
	if err != nil {
		return nil, err
	}
	return &pb.ListServicesResponse{Page: page}, nil
}

// ListVirtualServices includes unlinked services and checks the parent incarnation.
func (m *ModulePublisher) ListVirtualServices(ctx context.Context, request *pb.ListVirtualServicesRequest) (*pb.ListVirtualServicesResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	page, err := m.listAccepted(ctx, pb.Kind_KIND_VIRTUAL_SERVICE, request.GetParent(), request.GetCursor(), request.GetLimit())
	if err != nil {
		return nil, err
	}
	return &pb.ListVirtualServicesResponse{Page: page}, nil
}

func (m *ModulePublisher) checkCreate(generation *zone.Generation, kind pb.Kind, name string, grant []byte) error {
	if kind == pb.Kind_KIND_MODULE_CONFIG && generation.LookupModule("l3b", name) != nil ||
		kind != pb.Kind_KIND_MODULE_CONFIG && generation.LookupObject(acceptedType, acceptedKey(kind, name)) != nil {
		return status.Error(codes.AlreadyExists, name)
	}
	permit, ok := m.permits[string(grant)]
	if !ok || permit.Kind != kind || permit.Name != name {
		return status.Error(codes.Aborted, "invalid create permit")
	}
	return m.checkExpiry(permit.Expires)
}

func publicationError(err error) error {
	if errors.Is(err, shmalloc.ErrNoMemory) {
		return status.Error(codes.ResourceExhausted, err.Error())
	}
	if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
		return status.FromContextError(err).Err()
	}
	if status.Code(err) == codes.Aborted {
		return err
	}
	return status.Error(codes.Unavailable, err.Error())
}

func (m *ModulePublisher) publicationOptions(ctx context.Context, generation *zone.Generation, grant []byte) []cpconfig.UpdateOption {
	check := cpconfig.WithGenerationCheck(func(old, next *layout.CpConfigGen) error {
		if old != generation.Gen {
			return status.Error(codes.Unavailable, "generation changed during preparation")
		}
		return ctx.Err()
	})
	// The writer owns the permit through the final generation-locked check.
	install := cpconfig.WithInstallCheck(func() error {
		if grant != nil {
			if err := m.checkExpiry(m.permits[string(grant)].Expires); err != nil {
				return err
			}
		}
		return ctx.Err()
	})
	return append(slices.Clip(m.options), check, cpconfig.WithLockContext(ctx), install)
}

func (m *ModulePublisher) groupRecord(key string) (*layout.L3bVirtualServiceObject, error) {
	memory := &m.owner.Agent.MemoryContext
	record := (*layout.L3bVirtualServiceObject)(shmalloc.ContextAlloc(memory, unsafe.Sizeof(layout.L3bVirtualServiceObject{})))
	if record == nil {
		return nil, status.Error(codes.ResourceExhausted, "accepted record allocation failed")
	}
	*record = layout.L3bVirtualServiceObject{}
	if err := cpconfig.InitObject(&record.CpObject, m.owner, acceptedType, key); err != nil {
		shmalloc.ContextFree(memory, unsafe.Pointer(record), unsafe.Sizeof(*record))
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	return record, nil
}

func workingConfig(service *pb.VirtualService, view *virtualView) (objectshm.VirtualServiceConfig, error) {
	config := objectshm.VirtualServiceConfig{HashMask: math.MaxUint32, IndexMask: math.MaxUint32}
	timeouts := service.GetSessionTimeouts()
	if timeouts == nil {
		timeouts = &pb.SessionTimeouts{}
	}
	config.SessionTimeouts = objectshm.SessionTimeouts{
		TCP: durationMillis(timeouts.TcpEstablished, timeouts.Tcp), TCPSyn: durationMillis(timeouts.TcpSyn, timeouts.Tcp),
		TCPFin: durationMillis(timeouts.TcpTimeWait, timeouts.Tcp), UDP: durationMillis(timeouts.Udp), Other: durationMillis(timeouts.Other),
		Resolved: true,
	}
	if service.GetScheduler() == pb.Scheduler_SCHEDULER_WRR {
		config.SchedulerFlags = objectshm.SchedulerCounter
	}
	ports := filter.PortRanges{{From: 0, To: math.MaxUint16}}
	if service.GetKey().Port != nil {
		port := uint16(service.GetKey().GetPort())
		ports = filter.PortRanges{{From: port, To: port}}
	} else {
		config.Flags = objectshm.PureL3
	}
	if service.GetOps() {
		config.Flags |= objectshm.UDPOps
	}
	if service.GetEncapsulation() == pb.Encapsulation_ENCAPSULATION_GRE {
		config.Flags |= objectshm.GRE
	}
	source6, start := pb.IPv6Source(service.GetSourceBaseIpv6(), service.GetSourceTemplateIpv6())
	// Client admission belongs to the preceding ACL. This stage only
	// constrains the service port for the selected address family.
	rule := objectshm.SourceFilterRule{PortRanges: ports}
	if len(service.GetKey().GetVip()) == 4 {
		rule.Net4s = []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	} else {
		rule.Net6s = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
	}
	config.SourceFilterRules = []objectshm.SourceFilterRule{rule}
	for idx, member := range service.GetReals().GetMembers() {
		address, ok := netip.AddrFromSlice(member.GetKey().GetDestinationAddress())
		if !ok {
			return config, status.Error(codes.Unavailable, "invalid accepted destination")
		}
		family, source := objectshm.IPv4, service.GetSourceBaseIpv4()
		if address.Is6() {
			family, source = objectshm.IPv6, source6[:]
		} else if service.SourceOverrideIpv4 != nil {
			source = service.GetSourceOverrideIpv4()
		}
		base, ok := netip.AddrFromSlice(source)
		if !ok {
			return config, status.Error(codes.Unavailable, "invalid accepted source")
		}
		network, err := xnetip.NetworkFromAddr(base)
		if err != nil {
			return config, status.Error(codes.Unavailable, err.Error())
		}
		state := view.OrderedState(idx)
		real := objectshm.RealServer{
			Type: family, DestinationAddress: address, SourceNet: network,
			Incarnation: [32]byte(state.Real.GetIncarnation()),
		}
		if address.Is6() {
			real.SourceOffset = uint8(start)
		}
		if member.GetKey().Port != nil {
			real.Port = new(uint16(member.GetKey().GetPort()))
		}
		config.RealServers = append(config.RealServers, real)
	}
	return config, nil
}

type recordCandidate struct {
	Options   []cpconfig.UpdateOption
	Objects   []*layout.CpObject
	KeepToken bool
	View      *virtualView
	Selector  *wlc.Selector
	Adaptive  *adaptiveState
	Sampling  bool
}

type virtualUpdate struct {
	Domain      string
	Grant       []byte
	Observation *healthStream
	Sample      *adaptiveState
	Attempt     *sampleContext
}

func (m *ModulePublisher) checkExport(ctx context.Context, body []byte) error {
	if len(body) > m.policy.ExportBytes {
		return status.Error(codes.ResourceExhausted, "accepted export budget exceeded")
	}
	if err := ctx.Err(); err != nil {
		return status.FromContextError(err).Err()
	}
	return nil
}

func (m *ModulePublisher) publishService(ctx context.Context, generation *zone.Generation, name string, incarnation, body, grant []byte) (_ *pb.AcceptedVersion, err error) {
	if err := m.checkExport(ctx, body); err != nil {
		return nil, err
	}
	key := acceptedKey(pb.Kind_KIND_SERVICE, name)
	candidate := recordCandidate{Options: m.publicationOptions(ctx, generation, grant)}
	record, err := m.groupRecord(key)
	if err != nil {
		return nil, err
	}
	defer func() {
		if err != nil {
			objectshm.FreePolicy(record)
			cpconfig.FiniObject(&record.CpObject)
			shmalloc.ContextFree(&m.owner.Agent.MemoryContext, unsafe.Pointer(record), unsafe.Sizeof(*record))
		}
	}()
	state, decodeErr := pb.DecodeServiceState(body)
	if decodeErr != nil {
		return nil, publicationError(decodeErr)
	}
	if protectiveSize(state) > m.policy.ExportBytes {
		return nil, status.Error(codes.ResourceExhausted, "export budget cannot accommodate protective denial")
	}
	root := policyRoot(generation, key)
	if grant != nil {
		if root != nil {
			return nil, status.Error(codes.Unavailable, "unexpected policy root")
		}
		root, err = m.groupRecord(strings.Replace(key, "group-", "root-", 1))
		if err != nil {
			return nil, err
		}
		defer func() {
			if err != nil {
				cpconfig.FiniObject(&root.CpObject)
				shmalloc.ContextFree(&m.owner.Agent.MemoryContext, unsafe.Pointer(root), unsafe.Sizeof(*root))
			}
		}()
		candidate.Objects = append(candidate.Objects, &root.CpObject)
	}
	if root == nil {
		return nil, status.Error(codes.Unavailable, "missing policy root")
	}
	record.PolicyRoot.Set(root)
	var revision policyRevision
	policyWrite := state.Policy != nil
	if policyWrite {
		revision, err = m.checkRevision(ctx, state.Policy)
		if err != nil {
			return nil, err
		}
	}
	if err = m.buildPolicy(record, key, state.Policy); err != nil {
		return nil, err
	}
	copy(record.PolicyToken[:], state.PolicyToken)
	candidate.Options = append(candidate.Options, cpconfig.WithInstall(func() {
		root.CurrentPolicy.Store(record)
	}))
	candidate.KeepToken = policyWrite
	accepted, err := m.installRecord(generation, pb.Kind_KIND_SERVICE, name, incarnation, body, record, candidate)
	if err == nil && policyWrite {
		m.policies[&record.CpObject] = revision
	}
	return accepted, err
}

func (m *ModulePublisher) publishVirtual(ctx context.Context, generation *zone.Generation, name string, incarnation, body []byte, update virtualUpdate) (_ *pb.AcceptedVersion, err error) {
	if err := m.checkExport(ctx, body); err != nil {
		return nil, err
	}
	key := acceptedKey(pb.Kind_KIND_VIRTUAL_SERVICE, name)
	attempt := update.Attempt
	candidate := recordCandidate{Options: m.publicationOptions(ctx, generation, update.Grant)}
	if attempt != nil {
		candidate.Options = append(candidate.Options, cpconfig.WithInstallCheck(attempt.CheckLocked),
			cpconfig.WithInstallReservation(attempt.ReserveOwner, attempt.ReleaseOwner))
	}
	service, slots, states, decodeErr := pb.DecodeVirtualServiceExport(body)
	if decodeErr != nil || service.GetName() != name || service.Validate() != nil {
		return nil, status.Error(codes.Unavailable, "invalid working descriptor")
	}
	if retirementSize(service, len(body)) > m.policy.ExportBytes {
		return nil, status.Error(codes.ResourceExhausted, "export budget cannot accommodate retirement")
	}
	if err := checkSelectorBudget(generation, key, service); err != nil {
		return nil, err
	}
	cells, buildErr := selectorCapacity(service)
	if buildErr != nil {
		return nil, buildErr
	}
	stream := update.Observation
	if stream == nil {
		stream = m.health[name]
	}
	if stream != nil && update.Domain == "" {
		m.state.Release(1)
		domain, err := dataplaneClockDomain()
		_ = m.state.Acquire(context.Background(), 1)
		if err != nil {
			return nil, err
		}
		update.Domain = domain
	}
	view, buildErr := m.projectVirtual(service, slots, states, incarnation, stream, update.Domain)
	if buildErr != nil {
		return nil, buildErr
	}
	config, buildErr := workingConfig(service, view)
	if buildErr != nil {
		return nil, buildErr
	}
	config.RingCapacity = cells
	var adaptive *adaptiveState
	input, until := view.InputWindow()
	if service.GetScheduler() == pb.Scheduler_SCHEDULER_WLC {
		if update.Sample != nil && !update.Sample.HasInput(input) {
			return nil, status.Error(codes.Aborted, "sample inputs changed")
		}
		adaptive = update.Sample
		if adaptive == nil {
			prior := m.adaptive[name]
			if prior != nil && prior.HasInput(input) {
				if err := prior.CheckDeadline(); err == nil {
					adaptive = prior
					candidate.Options = append(candidate.Options, cpconfig.WithInstallCheck(prior.CheckDeadline))
				} else if !errors.Is(err, errIncomplete) {
					return nil, publicationError(err)
				}
			}
			if adaptive == nil {
				adaptive = &adaptiveState{input: input, inputPublication: nextPublicationID(m.owner.Instance.Dp.InstanceIdx, generation.Gen)}
			}
		}
	}
	identities, weights := view.SelectorWeights(&config, adaptive)
	if adaptive != nil {
		adaptive = adaptive.WithDeadline(until)
		candidate.Options = append(candidate.Options, cpconfig.WithInstallCheck(adaptive.CheckDeadline))
	}
	rollback := func(object *layout.CpObject, label string) {
		if err == nil {
			return
		}
		if update.Sample != nil {
			// recompute drains this queue without holding state across ConfigLock.
			m.retireObject(object)
			return
		}
		if release := objectshm.FreeRetired(ctx, m.owner.Instance, object); release != nil {
			m.retireObject(object)
			if ctx.Err() == nil {
				err = status.Errorf(codes.Unavailable, "%v; release %s: %v", err, label, release)
			}
		}
	}
	var working *objectshm.VirtualService
	if generation.LookupObject(acceptedType, key) == nil {
		workers := m.owner.Instance.Dp.WorkerCount
		if workers == 0 || workers > math.MaxUint16 || generation.LookupObject(objectshm.SessionTableObjectType, key) != nil {
			return nil, status.Error(codes.Unavailable, "inconsistent table or worker count")
		}
		table, tableErr := objectshm.NewSessionTable(m.owner, key, uint16(workers), slots, max(1, slots/16))
		if tableErr != nil {
			return nil, status.Error(codes.ResourceExhausted, tableErr.Error())
		}
		defer rollback(table.Object(), "table")
		candidate.Objects = append(candidate.Objects, table.Object())
		working, buildErr = objectshm.NewVirtualService(m.owner, key, config, table)
	} else {
		working, buildErr = objectshm.NewReplacement(m.owner, generation, key, config)
	}
	if buildErr != nil {
		return nil, status.Error(codes.ResourceExhausted, buildErr.Error())
	}
	defer rollback(working.Object(), "service")
	record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(working.Object()))
	for idx, real := range config.RealServers {
		if real.EligibleUntilMs != 0 {
			if err := working.SetRealServerState(uint32(idx), true); err != nil {
				return nil, publicationError(err)
			}
		}
	}
	root := policyRoot(generation, acceptedKey(pb.Kind_KIND_SERVICE, service.Parent.Name))
	if root == nil {
		return nil, status.Error(codes.Unavailable, "missing parent policy")
	}
	record.PolicyRoot.Set(root)
	table := record.VirtualService.SessionTable.Get()
	layer := table.Table.Head.Load()
	if layer == nil || layer.IndexSize > slots {
		return nil, status.Error(codes.Unavailable, "session table capacity mismatch")
	}
	if adaptive != nil {
		capacity := uint64(slots)
		if layer.IndexSize < slots {
			capacity += uint64(layer.IndexSize)
		} else if back := layer.Next.Load(); back != nil {
			capacity += uint64(back.IndexSize)
		}
		if err := working.ReserveSamples(capacity); err != nil {
			return nil, status.Error(codes.ResourceExhausted, err.Error())
		}
	}
	if layer.IndexSize < slots {
		if update.Observation != nil || update.Grant != nil {
			return nil, status.Error(codes.Unavailable, "inconsistent session capacity")
		}
		if layer.Next.Load() != nil || !objectshm.Settled(table) || table.Table.Stale.Load() != nil {
			return nil, status.Error(codes.FailedPrecondition, "previous session layer retained")
		}
		memory := &table.CpObject.Entity.MemoryContext
		front, buildErr := statemap.NewLayer(memory, statemap.Config{
			KeySize: layer.KeySize, ValueSize: layer.ValueSize, WorkerCount: layer.WorkerCount,
			IndexSize: slots, ExtraBucketCount: max(1, slots/16), PromoteValueFunction: layout.FwmapPromoteValueKeepOld,
		})
		if buildErr != nil {
			return nil, status.Error(codes.ResourceExhausted, buildErr.Error())
		}
		defer func() {
			if err != nil {
				statemap.FreeLayer(memory, front)
			}
		}()
		front.Next.Set(layer)
		candidate.Options = append(candidate.Options, cpconfig.WithPublished(func() {
			// Worker adoption follows this store, so the old writers drain before reclamation.
			table.Table.Head.Store(front)
		}))
	}
	// Only the unpublished candidate owns these cells, including on failure.
	ring := &record.VirtualService.RealRing
	storage := unsafe.Slice(ring.ServerIndexes.Get(), ring.Capacity)

	previous := m.selectors[name]
	if attempt != nil {
		// Health may supersede this sample while its private ring is built.
		m.release()
	} else if update.Sample != nil {
		m.state.Release(1)
	}
	indexes, selector, buildErr := configureSelector(previous, service, identities, weights, storage)
	if update.Sample != nil && attempt == nil {
		_ = m.state.Acquire(context.Background(), 1)
	}
	if attempt != nil {
		_ = m.lock(context.Background())
		if m.adaptive[name] != attempt.Prior() || m.selectors[name] != previous || m.health[name] != stream {
			return nil, errIncomplete
		}
		if err := attempt.Check(ctx); err != nil {
			return nil, err
		}
	}
	if buildErr != nil {
		return nil, buildErr
	}
	if len(indexes) != 0 {
		if err := working.InitRing(indexes); err != nil {
			return nil, publicationError(err)
		}
	}
	if adaptive != nil {
		adaptive.CaptureRing(ring)
	}
	candidate.View, candidate.Selector, candidate.Adaptive = view, selector, adaptive
	candidate.Sampling = update.Sample != nil
	candidate.KeepToken = update.Observation != nil || candidate.Sampling
	return m.installRecord(generation, pb.Kind_KIND_VIRTUAL_SERVICE, name, incarnation, body, record, candidate)
}

// Keep the predecessor pinned through installation. A concurrent change
// invalidates the candidate before its generation becomes visible.
func (m *ModulePublisher) installRecord(generation *zone.Generation, kind pb.Kind, name string, incarnation, body []byte, record *layout.L3bVirtualServiceObject, candidate recordCandidate) (*pb.AcceptedVersion, error) {
	key := acceptedKey(kind, name)
	view, selector, adaptive := candidate.View, candidate.Selector, candidate.Adaptive
	copy(record.Incarnation[:], incarnation)
	if !candidate.KeepToken {
		rand.Read(record.MutationToken[:])
	} else {
		previous := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(generation.LookupObject(acceptedType, key)))
		record.MutationToken = previous.MutationToken
	}
	accepted := m.version(incarnation, record.MutationToken[:])
	if view != nil {
		view.Bind(record)
		view.Export = body
	}
	if selector != nil {
		adaptive.Bind(selector, nextPublicationID(m.owner.Instance.Dp.InstanceIdx, generation.Gen), record)
	}
	candidate.Objects = append(candidate.Objects, &record.CpObject)
	if err := m.storeExport(&record.CpObject.Entity, body); err != nil {
		return nil, err
	}
	err := func() error {
		if candidate.Sampling {
			m.publishingView, m.publishingWLC = view, adaptive
			m.state.Release(1)
			defer func() {
				_ = m.state.Acquire(context.Background(), 1)
				m.publishingView, m.publishingWLC = nil, nil
			}()
		}
		return cpconfig.UpdateObjects(m.owner.Instance, candidate.Objects, candidate.Options...)
	}()
	if err != nil {
		m.dropExport(&record.CpObject.Entity)
		return nil, publicationError(err)
	}
	m.retireObject(generation.LookupObject(acceptedType, key))
	if view != nil {
		m.views[name] = view
	}
	if selector != nil {
		m.selectors[name] = selector
		m.adaptive[name] = adaptive
	} else if kind == pb.Kind_KIND_VIRTUAL_SERVICE {
		delete(m.selectors, name)
		delete(m.adaptive, name)
	}
	maps.DeleteFunc(m.permits, func(key string, permit modulePermit) bool { return permit.Kind == kind && permit.Name == name })
	return accepted, nil
}

func (m *ModulePublisher) CreateService(ctx context.Context, request *pb.CreateServiceRequest) (*pb.CreateServiceResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	generation, err := m.beginWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer m.release()
	defer m.finishWrite(ctx, generation)
	name := request.GetName()
	if err := m.checkCreate(generation, pb.Kind_KIND_SERVICE, name, request.GetPermit()); err != nil {
		return nil, err
	}
	body, err := pb.EncodeServiceExport(&pb.ServiceState{Name: name, PolicyRef: request.PolicyRef})
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	planned := m.permits[string(request.Permit)].Planned
	accepted, err := m.publishService(ctx, generation, name, planned, body, request.GetPermit())
	if err != nil {
		return nil, err
	}
	m.changeMembership(pb.Kind_KIND_SERVICE, nil, name, accepted.Incarnation)
	return &pb.CreateServiceResponse{Accepted: accepted}, nil
}

func (m *ModulePublisher) virtualSelectors(ctx context.Context, generation *zone.Generation) ([]*pb.VsKey, error) {
	selectors := []*pb.VsKey{}
	for _, entry := range generation.Objects() {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		if entry.Type != acceptedType || !strings.HasPrefix(entry.Name, "vs-") {
			continue
		}
		object := generation.LookupObject(acceptedType, entry.Name)
		if object == nil {
			return nil, status.Error(codes.Unavailable, "incomplete selector inventory")
		}
		current, _, _, err := pb.DecodeVirtualServiceExport(m.exportFor(&object.Entity))
		if err != nil || current.GetKey().Validate() != nil || acceptedKey(pb.Kind_KIND_VIRTUAL_SERVICE, current.GetName()) != entry.Name {
			return nil, status.Error(codes.Unavailable, "invalid selector inventory")
		}
		selectors = append(selectors, current.GetKey())
	}
	return selectors, nil
}

func (m *ModulePublisher) CreateVirtualService(ctx context.Context, request *pb.CreateVirtualServiceRequest) (*pb.CreateVirtualServiceResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	generation, err := m.beginWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer m.release()
	defer m.finishWrite(ctx, generation)
	name := request.GetVs().GetName()
	if err := m.checkCreate(generation, pb.Kind_KIND_VIRTUAL_SERVICE, name, request.GetPermit()); err != nil {
		return nil, err
	}
	if _, err := selectorCapacity(request.GetVs()); err != nil {
		return nil, err
	}
	service := proto.CloneOf(request.GetVs())
	service.NormalizeMetadata()
	resolveSourceDefaults(service)
	m.policy.InheritTCP(service)
	parentName := service.GetParent().GetName()
	parent, err := m.acceptedPage(generation, pb.Kind_KIND_SERVICE, parentName)
	if err != nil && status.Code(err) != codes.NotFound {
		return nil, err
	}
	var resolved *pb.ObjectRef
	if parent != nil {
		resolved = &pb.ObjectRef{Name: parentName, Incarnation: parent.GetAccepted().GetIncarnation()}
	}
	selectors, err := m.virtualSelectors(ctx, generation)
	if err != nil {
		return nil, err
	}
	if err := checkVirtualServiceCreate(request.Vs, resolved, selectors); err != nil {
		return nil, err
	}
	slots := request.GetInitialSessionSlots()
	if slots == 0 {
		slots = m.policy.SessionDefault
	}
	if service.MaxSessionSlots == nil {
		if m.policy.SessionCeiling == 0 {
			return nil, status.Error(codes.InvalidArgument, "max_session_slots or deployment ceiling required")
		}
		service.MaxSessionSlots = new(m.policy.SessionCeiling)
	}
	if slots > statemap.MaxIndexSize {
		return nil, status.Error(codes.InvalidArgument, "session capacity exceeds native limit")
	}
	slots = max(16, uint32(1)<<bits.Len32(slots-1))
	if ceiling := service.GetMaxSessionSlots(); ceiling != 0 && slots > ceiling {
		return nil, status.Error(codes.InvalidArgument, "initial capacity exceeds ceiling")
	}
	reals, err := ReconcileRealStates(service, nil)
	if err != nil {
		return nil, err
	}
	body, err := pb.EncodeVirtualServiceExport(service, slots, reals)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	planned := m.permits[string(request.Permit)].Planned
	accepted, err := m.publishVirtual(ctx, generation, name, planned, body, virtualUpdate{Grant: request.GetPermit()})
	if err != nil {
		return nil, err
	}
	m.changeMembership(pb.Kind_KIND_VIRTUAL_SERVICE, resolved, name, accepted.Incarnation)
	return &pb.CreateVirtualServiceResponse{Accepted: accepted}, nil
}

// ResizeVirtualServiceSessions orders capacity changes with VS replacement.
func (m *ModulePublisher) ResizeVirtualServiceSessions(ctx context.Context, request *pb.ResizeVirtualServiceSessionsRequest) (*pb.ResizeVirtualServiceSessionsResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	accepted, err := m.updateVirtual(ctx, request.GetName(), func(base RealUpdateBase) ([]byte, error) {
		if !bytes.Equal(base.Token, request.GetExpectedToken()) {
			return nil, status.Error(codes.Aborted, "stale session resize token")
		}
		service, slots, states, err := decodeVirtual(request.GetName(), base.Export)
		if err != nil {
			return nil, err
		}
		target := request.GetNewSlots()
		if target < slots {
			return nil, status.Error(codes.FailedPrecondition, "cannot shrink session table")
		}
		if target == slots {
			return nil, nil
		}
		capacity := uint32(1) << bits.Len32(target-1)
		if capacity > service.GetMaxSessionSlots() {
			return nil, status.Error(codes.FailedPrecondition, "session capacity exceeds ceiling")
		}
		return pb.EncodeVirtualServiceExport(service, capacity, states)
	})
	if err != nil {
		return nil, err
	}
	return &pb.ResizeVirtualServiceSessionsResponse{Accepted: accepted}, nil
}

// Freeze inherited overrides at acceptance. Absent stored classes always
// denote the fixed 60 s fallback, independent of the next owner's policy.
func (m operationPolicy) InheritTCP(service *pb.VirtualService) {
	if service.GetSessionTimeouts() != nil && service.SessionTimeouts.Tcp != nil {
		return
	}
	if m.Syn == 60000 && m.Established == 60000 && m.TimeWait == 60000 {
		return
	}
	if service.SessionTimeouts == nil {
		service.SessionTimeouts = &pb.SessionTimeouts{}
	}
	timeouts := service.SessionTimeouts
	if timeouts.TcpSyn == nil {
		timeouts.TcpSyn = new(m.Syn)
	}
	if timeouts.TcpEstablished == nil {
		timeouts.TcpEstablished = new(m.Established)
	}
	if timeouts.TcpTimeWait == nil {
		timeouts.TcpTimeWait = new(m.TimeWait)
	}
}

func resolveSourceDefaults(service *pb.VirtualService) {
	if service.SourceBaseIpv4 == nil {
		service.SourceBaseIpv4 = make([]byte, 4)
	}
	if service.SourceBaseIpv6 == nil {
		service.SourceBaseIpv6 = make([]byte, 16)
	}
	if template := service.GetSourceTemplateIpv6(); template != nil && template.PrefixLength == nil {
		template.PrefixLength = new(uint32(128))
	}
}

// Compare resolved defaults without changing the export or TCP inheritance.
func normalizeForComparison(service *pb.VirtualService) {
	service.Ops = new(service.GetOps())
	service.WlcPower = new(service.GetWlcPower())
	if service.Encapsulation == nil {
		service.Encapsulation = pb.Encapsulation_ENCAPSULATION_IPIP.Enum()
	}
	if service.SessionTimeouts == nil {
		service.SessionTimeouts = &pb.SessionTimeouts{}
	}
	timeouts := service.SessionTimeouts
	timeouts.TcpSyn = new(durationMillis(timeouts.TcpSyn, timeouts.Tcp))
	timeouts.TcpEstablished = new(durationMillis(timeouts.TcpEstablished, timeouts.Tcp))
	timeouts.TcpTimeWait = new(durationMillis(timeouts.TcpTimeWait, timeouts.Tcp))
	timeouts.Tcp = nil
	if service.SessionTimeouts.Udp == nil {
		service.SessionTimeouts.Udp = new(uint32(60000))
	}
	if service.SessionTimeouts.Other == nil {
		service.SessionTimeouts.Other = new(uint32(60000))
	}
}

func (m *ModulePublisher) replaceVirtualService(base RealUpdateBase, request *pb.UpdateVirtualServiceRequest) ([]byte, error) {
	current, slots, states, err := pb.DecodeVirtualServiceExport(base.Export)
	if err != nil {
		return nil, status.Error(codes.Unavailable, "invalid accepted service")
	}
	if err := checkVirtualServiceReplacement(request, current, base.Token); err != nil {
		return nil, err
	}
	if current.GetRetiring() {
		return nil, status.Error(codes.FailedPrecondition, "virtual service retiring")
	}
	if _, err := selectorCapacity(request.GetVs()); err != nil {
		return nil, err
	}
	next := proto.CloneOf(request.GetVs())
	next.NormalizeMetadata()
	resolveSourceDefaults(next)
	m.policy.InheritTCP(next)
	if next.GetMaxSessionSlots() < slots {
		return nil, status.Error(codes.FailedPrecondition, "ceiling below current capacity")
	}
	previous := map[endpointKey]*pb.Real{}
	for _, member := range current.GetReals().GetMembers() {
		previous[endpoint(member.GetKey())] = member
	}
	if len(previous) != len(states) {
		return nil, status.Error(codes.Unavailable, "inconsistent real membership")
	}
	for _, state := range states {
		key := state.Real.GetKey()
		if key == nil || previous[endpoint(key)] == nil {
			return nil, status.Error(codes.Unavailable, "unexpected accepted real")
		}
	}
	updated, err := ReconcileRealStates(next, states)
	if err != nil {
		return nil, err
	}
	for _, member := range next.GetReals().GetMembers() {
		if survivor := previous[endpoint(member.GetKey())]; survivor != nil {
			member.InitialWeight = survivor.InitialWeight
		}
	}
	comparison := proto.CloneOf(next)
	normalizeForComparison(current)
	normalizeForComparison(comparison)
	if proto.Equal(comparison, current) {
		return nil, nil
	}
	body, err := pb.EncodeVirtualServiceExport(next, slots, updated)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return body, nil
}

// UpdateVirtualService keeps the table and the identities of surviving reals.
func (m *ModulePublisher) UpdateVirtualService(ctx context.Context, request *pb.UpdateVirtualServiceRequest) (*pb.UpdateVirtualServiceResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	accepted, err := m.updateVirtual(ctx, request.GetVs().GetName(), func(base RealUpdateBase) ([]byte, error) { return m.replaceVirtualService(base, request) })
	if err != nil {
		return nil, err
	}
	return &pb.UpdateVirtualServiceResponse{Accepted: accepted}, nil
}

func (m *ModulePublisher) updateVirtual(ctx context.Context, name string, apply func(RealUpdateBase) ([]byte, error)) (*pb.AcceptedVersion, error) {
	generation, err := m.beginWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer m.release()
	defer m.finishWrite(ctx, generation)
	page, err := m.pinnedExport(generation, pb.Kind_KIND_VIRTUAL_SERVICE, name)
	if err != nil {
		return nil, err
	}
	candidate, err := apply(RealUpdateBase{Token: page.GetAccepted().GetToken(), Export: page.GetChunk()})
	if err != nil {
		return nil, err
	}
	if candidate == nil {
		return page.GetAccepted(), nil
	}
	return m.publishVirtual(ctx, generation, name, page.GetAccepted().GetIncarnation(), candidate, virtualUpdate{})
}

func (m *ModulePublisher) UpdateRealServerState(ctx context.Context, request *pb.UpdateRealServerStateRequest) (*pb.UpdateRealServerStateResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	accepted, err := m.updateVirtual(ctx, request.GetName(), func(base RealUpdateBase) ([]byte, error) {
		return applyRealUpdate(base, request.Name, request.ExpectedToken, request.Targets, nil)
	})
	if err != nil {
		return nil, err
	}
	return &pb.UpdateRealServerStateResponse{Accepted: accepted}, nil
}

func (m *ModulePublisher) UpdateRealServerWeight(ctx context.Context, request *pb.UpdateRealServerWeightRequest) (*pb.UpdateRealServerWeightResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	accepted, err := m.updateVirtual(ctx, request.GetName(), func(base RealUpdateBase) ([]byte, error) {
		return applyRealUpdate(base, request.Name, request.ExpectedToken, nil, request.Targets)
	})
	if err != nil {
		return nil, err
	}
	return &pb.UpdateRealServerWeightResponse{Accepted: accepted}, nil
}

func (m adaptiveState) WithDeadline(until uint64) *adaptiveState {
	m.until = until
	return &m
}

func (m *sampleContext) Prior() *adaptiveState { return m.prior }

func (m *adaptiveState) CaptureRing(ring *layout.RealRing) {
	m.ringVersion, m.ringCount, m.ringCapacity = ring.Sequence, ring.Count, ring.Capacity
	m.indexes = ring.ServerIndexes.Get()
}

func (m *adaptiveState) Bind(selector *wlc.Selector, publication []byte, record *layout.L3bVirtualServiceObject) {
	if m.record != record {
		m.Pending, m.FailedTicket = nil, 0
	}
	m.selector, m.publication, m.record = selector, publication, record
}
