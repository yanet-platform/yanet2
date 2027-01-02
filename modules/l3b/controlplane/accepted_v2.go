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

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/identity"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/wlc"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

const acceptedType = objectshm.VirtualServiceObjectType

// Registry names are shorter than the external names. The full name in
// the export is authoritative; never return a record on a digest alone.
func acceptedKey(kind pb.Kind, name string) string {
	digest := sha256.Sum256([]byte(name))
	prefix := "vs-"
	if kind == pb.KindService {
		prefix = "group-"
	}
	return prefix + hex.EncodeToString(digest[:])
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

func (m *ModulePublisher) pinnedExport(generation *zone.Generation, kind pb.Kind, name string) (*pb.SnapshotPageT, error) {
	object := generation.LookupObject(acceptedType, acceptedKey(kind, name))
	if object == nil {
		return nil, status.Error(codes.NotFound, name)
	}
	record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(object))
	body := m.exportFor(&object.Entity)
	if len(body) == 0 || record.Incarnation == [32]byte{} || record.MutationToken == [32]byte{} {
		return nil, status.Error(codes.Unavailable, "incomplete accepted record")
	}
	return &pb.SnapshotPageT{
		Accepted:        m.version(record.Incarnation[:], record.MutationToken[:]),
		EncodingVersion: pb.SnapshotEncodingVersion, TotalBytes: uint64(len(body)), Complete: true,
		Chunk: body,
	}, nil
}

func (m *ModulePublisher) acceptedService(generation *zone.Generation, name string) (*pb.SnapshotPageT, *pb.ServiceExportT, error) {
	page, err := m.pinnedExport(generation, pb.KindService, name)
	if err != nil {
		return nil, nil, err
	}
	state, err := pb.DecodeServiceState(page.Chunk)
	if err != nil || name != state.Name {
		return nil, nil, status.Error(codes.Unavailable, "accepted export identity mismatch")
	}
	return page, state, nil
}

func (m *ModulePublisher) acceptedPage(generation *zone.Generation, kind pb.Kind, name string) (*pb.SnapshotPageT, error) {
	if kind == pb.KindService {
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

func decodeVirtual(name string, body []byte) (*pb.VirtualServiceT, uint32, []pb.AcceptedRealT, error) {
	service, slots, states, err := pb.DecodeVirtualState(body)
	if err != nil || service.Name != name {
		return nil, 0, nil, status.Error(codes.Unavailable, "accepted export identity mismatch")
	}
	return service, slots, states, nil
}

func (m *ModulePublisher) readAccepted(ctx context.Context, kind pb.Kind, name string, cursor []byte) (*pb.SnapshotPageT, error) {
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
	if kind == pb.KindService {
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

func (m *ModulePublisher) GetService(ctx context.Context, request *pb.GetServiceRequestT) (*pb.GetServiceResponseT, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	page, err := m.readAccepted(ctx, pb.KindService, request.Name, request.Cursor)
	if err != nil {
		return nil, err
	}
	return &pb.GetServiceResponseT{Page: page}, nil
}

func (m *ModulePublisher) GetVirtualService(ctx context.Context, request *pb.GetVirtualServiceRequestT) (*pb.GetVirtualServiceResponseT, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	page, err := m.readAccepted(ctx, pb.KindVirtualService, request.Name, request.Cursor)
	if err != nil {
		return nil, err
	}
	return &pb.GetVirtualServiceResponseT{Page: page}, nil
}

func (m *ModulePublisher) listAccepted(ctx context.Context, kind pb.Kind, parent *pb.ObjectRefT, cursor []byte, limit uint32) (*pb.InventoryPageT, error) {
	records, err := m.policy.Records(limit)
	if err != nil {
		return nil, err
	}
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	release := sync.OnceFunc(m.release)
	defer release()
	pin := m.pin
	if kind == pb.KindService {
		pin = m.pinPublished
	}
	generation, err := pin(ctx, false)
	if err != nil {
		return nil, err
	}
	defer generation.ReleaseContext(ctx)
	cursor, err = m.openCursor(inventoryCursor, kind, cursor, positionSize)
	if err != nil {
		return nil, err
	}
	if parent != nil {
		page, err := m.acceptedPage(generation, pb.KindService, parent.Name)
		if err != nil {
			if len(cursor) != 0 && status.Code(err) == codes.NotFound {
				return nil, status.Error(codes.Aborted, "parent no longer exists")
			}
			return nil, err
		}
		if !bytes.Equal(page.Accepted.Incarnation, parent.Incarnation) {
			return nil, status.Error(codes.Aborted, "stale service filter")
		}
	}
	return m.inventory(generation, kind, parent, cursor, records, release)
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
func protectiveSize(state *pb.ServiceExportT) int {
	encoded, _ := pb.EncodeServiceState(&pb.ServiceExportT{
		Name: state.Name, PolicyRef: state.PolicyRef, PolicyToken: make([]byte, 32),
		Policy: &pb.PolicyBindingT{PolicyRef: state.PolicyRef, Revision: "missing:18446744073709551615", DenyAll: new(true)},
	})
	return len(encoded)
}

func retirementSize(vs *pb.VirtualServiceT, slots uint32, states []pb.AcceptedRealT, size int) int {
	if vs.Retiring {
		return size
	}
	retired := *vs
	retired.Retiring = true
	body, _ := pb.EncodeVirtualState(&retired, slots, states)
	return len(body)
}

func (m *ModulePublisher) deleteAccepted(ctx context.Context, kind pb.Kind, name string, token []byte) error {
	if err := m.acquire(ctx); err != nil {
		return err
	}
	defer m.release()
	pin := m.pin
	if kind == pb.KindVirtualService {
		// unbound reports incomplete worker removal as a deletion precondition.
		pin = m.pinPublished
	}
	generation, err := pin(ctx, true)
	if err != nil {
		return err
	}
	defer m.finishWrite(ctx, generation)
	var accepted *pb.AcceptedVersionT
	var parent *pb.ObjectRefT
	switch kind {
	case pb.KindModuleConfig:
		_, accepted, err = m.moduleSnapshot(ctx, generation, name)
	case pb.KindVirtualService:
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
		var page *pb.SnapshotPageT
		page, err = m.acceptedPage(generation, kind, name)
		if err == nil {
			accepted = page.Accepted
		}
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(accepted.Token, token) {
		return status.Error(codes.Aborted, "stale deletion token")
	}
	options := m.publicationOptions(ctx, generation, nil)
	if kind == pb.KindModuleConfig {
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
		if kind == pb.KindService {
			root := policyRoot(generation, key)
			if root == nil {
				return status.Error(codes.Unavailable, "missing policy root")
			}
			objects = append(objects, &root.CpObject)
			if index := m.inventories[inventoryScope{kind: pb.KindVirtualService, parent: string(accepted.Incarnation)}]; index != nil && len(index.Members) > 0 {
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
			if kind == pb.KindVirtualService {
				// Every version of the deleted incarnation shared this table.
				table := objects[1]
				if table.Entity.Agent.Get() == m.owner.Agent {
					m.cleanupPages[table] = &pb.VsStatusPageT{
						Vs:     &pb.ObjectRefT{Name: name, Incarnation: accepted.Incarnation},
						Parent: parent,
						VsState: &pb.VsRuntimeT{Cleanup: &pb.CleanupStatusT{
							Availability: pb.AvailabilityAvailable,
							Provenance:   publicationID(m.owner.Instance.Dp.InstanceIdx, generation.Gen),
						}},
						End: &pb.PageEndT{Complete: true},
					}
				}
				delete(m.views, name)
				delete(m.selectors, name)
				delete(m.adaptive, name)
			}
			if kind == pb.KindService {
				delete(m.inventories, inventoryScope{kind: pb.KindVirtualService, parent: string(accepted.Incarnation)})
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
	m.changeMembership(kind, parent, name, nil, nil)
	return nil
}

// DeleteService refuses removal while any live child still names this incarnation.
func (m *ModulePublisher) DeleteService(ctx context.Context, request *pb.DeleteServiceRequestT) (*pb.DeleteServiceResponseT, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	if err := m.deleteAccepted(ctx, pb.KindService, request.Name, request.ExpectedToken); err != nil {
		return nil, err
	}
	return &pb.DeleteServiceResponseT{}, nil
}

// DeleteVirtualService removes the service and its table in one publication.
func (m *ModulePublisher) DeleteVirtualService(ctx context.Context, request *pb.DeleteVirtualServiceRequestT) (*pb.DeleteVirtualServiceResponseT, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	if err := m.deleteAccepted(ctx, pb.KindVirtualService, request.Name, request.ExpectedToken); err != nil {
		return nil, err
	}
	return &pb.DeleteVirtualServiceResponseT{}, nil
}

// DeleteModuleConfig checks detached functions as well as running chains.
func (m *ModulePublisher) DeleteModuleConfig(ctx context.Context, request *pb.DeleteModuleConfigRequestT) (*pb.DeleteModuleConfigResponseT, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	if err := m.deleteAccepted(ctx, pb.KindModuleConfig, request.Name, request.ExpectedToken); err != nil {
		return nil, err
	}
	return &pb.DeleteModuleConfigResponseT{}, nil
}

// ListServices returns one page of the service namespace.
func (m *ModulePublisher) ListServices(ctx context.Context, request *pb.ListServicesRequestT) (*pb.ListServicesResponseT, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	page, err := m.listAccepted(ctx, pb.KindService, nil, request.Cursor, request.Limit)
	if err != nil {
		return nil, err
	}
	return &pb.ListServicesResponseT{Page: page}, nil
}

// ListVirtualServices includes unlinked services and checks the parent incarnation.
func (m *ModulePublisher) ListVirtualServices(ctx context.Context, request *pb.ListVirtualServicesRequestT) (*pb.ListVirtualServicesResponseT, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	page, err := m.listAccepted(ctx, pb.KindVirtualService, request.Parent, request.Cursor, request.Limit)
	if err != nil {
		return nil, err
	}
	return &pb.ListVirtualServicesResponseT{Page: page}, nil
}

func (m *ModulePublisher) checkCreate(generation *zone.Generation, kind pb.Kind, name string, grant []byte) error {
	if kind == pb.KindModuleConfig && generation.LookupModule("l3b", name) != nil ||
		kind != pb.KindModuleConfig && generation.LookupObject(acceptedType, acceptedKey(kind, name)) != nil {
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

func workingConfig(service *pb.VirtualServiceT, view *virtualView) (objectshm.VirtualServiceConfig, error) {
	config := objectshm.VirtualServiceConfig{HashMask: math.MaxUint32, IndexMask: math.MaxUint32}
	timeouts := service.SessionTimeouts
	if timeouts == nil {
		timeouts = &pb.SessionTimeoutsT{}
	}
	config.SessionTimeouts = objectshm.SessionTimeouts{
		TCP: durationMillis(timeouts.TcpEstablished, timeouts.Tcp), TCPSyn: durationMillis(timeouts.TcpSyn, timeouts.Tcp),
		TCPFin: durationMillis(timeouts.TcpTimeWait, timeouts.Tcp), UDP: durationMillis(timeouts.Udp), Other: durationMillis(timeouts.Other),
		Resolved: true,
	}
	if pb.Value(service.Scheduler) == pb.SchedulerWrr {
		config.SchedulerFlags = objectshm.SchedulerCounter
	}
	ports := filter.PortRanges{{From: 0, To: math.MaxUint16}}
	if service.Key.Port != nil {
		port := uint16(pb.Value(service.Key.Port))
		ports = filter.PortRanges{{From: port, To: port}}
	} else {
		config.Flags = objectshm.PureL3
	}
	if pb.Value(service.Ops) {
		config.Flags |= objectshm.UDPOps
	}
	if pb.Value(service.Encapsulation) == pb.EncapsulationGre {
		config.Flags |= objectshm.GRE
	}
	source6, start := pb.IPv6Source(service.SourceBaseIpv6, service.SourceTemplateIpv6)
	// Client admission belongs to the preceding ACL. This stage only
	// constrains the service port for the selected address family.
	rule := objectshm.SourceFilterRule{PortRanges: ports}
	if len(service.Key.Vip) == 4 {
		rule.Net4s = []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}
	} else {
		rule.Net6s = []xnetip.BiContiguous{filter.UnspecifiedIPv6}
	}
	config.SourceFilterRules = []objectshm.SourceFilterRule{rule}
	for idx, member := range service.Reals.Members {
		address, ok := netip.AddrFromSlice(member.Key.DestinationAddress)
		if !ok {
			return config, status.Error(codes.Unavailable, "invalid accepted destination")
		}
		family, source := objectshm.IPv4, service.SourceBaseIpv4
		if address.Is6() {
			family, source = objectshm.IPv6, source6[:]
		} else if service.SourceOverrideIpv4 != nil {
			source = service.SourceOverrideIpv4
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
			Incarnation: [32]byte(state.Real.Incarnation),
		}
		if address.Is6() {
			real.SourceOffset = uint8(start)
		}
		if member.Key.Port != nil {
			real.Port = new(uint16(pb.Value(member.Key.Port)))
		}
		config.RealServers = append(config.RealServers, real)
	}
	return config, nil
}

type recordCandidate struct {
	Options    []cpconfig.UpdateOption
	Objects    []*layout.CpObject
	KeepToken  bool
	View       *virtualView
	Selector   *wlc.Selector
	Adaptive   *adaptiveState
	AllowReads bool
}

type virtualUpdate struct {
	Automatic bool
	Inputs    map[string]realInput
	Grant     []byte
	Sample    *adaptiveState
	Attempt   *sampleContext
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

func (m *ModulePublisher) publishService(ctx context.Context, generation *zone.Generation, name string, incarnation, body, grant []byte) (_ *pb.AcceptedVersionT, err error) {
	if err := m.checkExport(ctx, body); err != nil {
		return nil, err
	}
	key := acceptedKey(pb.KindService, name)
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
	revision := policyRevision{Ref: state.PolicyRef, Kind: pb.PolicyKindUnbound}
	if policy := state.Policy; policy != nil {
		revision.Digest, err = policy.Digest()
		if err != nil {
			return nil, publicationError(err)
		}
		revision.Revision = policy.Revision
		switch {
		case policy.Protective():
			revision.Kind = pb.PolicyKindProtective
		case pb.Value(policy.DenyAll):
			revision.Kind = pb.PolicyKindDenyAll
		default:
			revision.Kind = pb.PolicyKindRules
		}
	}
	if err = m.buildPolicy(record, key, state.Policy); err != nil {
		return nil, err
	}
	copy(record.PolicyToken[:], state.PolicyToken)
	candidate.Options = append(candidate.Options, cpconfig.WithInstall(func() {
		root.CurrentPolicy.Store(record)
	}))
	candidate.KeepToken = state.Policy != nil
	accepted, err := m.installRecord(generation, pb.KindService, name, incarnation, body, record, candidate)
	if err == nil {
		m.policies[&record.CpObject] = revision
	}
	return accepted, err
}

func (m *ModulePublisher) publishVirtual(ctx context.Context, generation *zone.Generation, name string, incarnation, body []byte, update virtualUpdate) (_ *pb.AcceptedVersionT, err error) {
	if err := m.checkExport(ctx, body); err != nil {
		return nil, err
	}
	key := acceptedKey(pb.KindVirtualService, name)
	attempt := update.Attempt
	candidate := recordCandidate{Options: m.publicationOptions(ctx, generation, update.Grant)}
	if update.Automatic {
		candidate.Options = append(candidate.Options, cpconfig.WithLockTimeout(m.policy.AdmissionWait))
	}
	if attempt != nil {
		candidate.Options = append(candidate.Options, cpconfig.WithInstallCheck(attempt.CheckLocked), m.reserveOwner(errIncomplete))
	}
	service, slots, states, decodeErr := pb.DecodeVirtualState(body)
	if decodeErr != nil || service.Name != name || service.Validate() != nil {
		return nil, status.Error(codes.Unavailable, "invalid working descriptor")
	}
	if retirementSize(service, slots, states, len(body)) > m.policy.ExportBytes {
		return nil, status.Error(codes.ResourceExhausted, "export budget cannot accommodate retirement")
	}
	if err := checkSelectorBudget(generation, key, service); err != nil {
		return nil, err
	}
	cells, buildErr := selectorCapacity(service)
	if buildErr != nil {
		return nil, buildErr
	}
	now, buildErr := objectshm.WorkerMillis(m.owner.Instance)
	if buildErr != nil {
		return nil, publicationError(buildErr)
	}
	view, buildErr := m.projectVirtual(service, slots, states, update.Inputs, now)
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
	if pb.Value(service.Scheduler) == pb.SchedulerWlc {
		if update.Sample != nil && !update.Sample.HasInput(input) {
			return nil, status.Error(codes.Aborted, "sample inputs changed")
		}
		adaptive = update.Sample
		if adaptive == nil {
			prior := m.adaptive[name]
			if prior != nil && prior.HasInput(input) {
				checkPrior := func() error { return prior.CheckDeadline(m.owner.Instance) }
				if err := checkPrior(); err == nil {
					adaptive = prior
					candidate.Options = append(candidate.Options, cpconfig.WithInstallCheck(checkPrior))
				} else if !errors.Is(err, errIncomplete) {
					return nil, publicationError(err)
				}
			}
			if adaptive == nil {
				adaptive = &adaptiveState{input: input, inputPublication: nextPublicationID(m.owner.Instance.Dp.InstanceIdx, generation.Gen)}
			}
		}
	}
	identities, weights := view.SelectorWeights(&config, adaptive, now)
	if adaptive != nil {
		adaptive = adaptive.WithDeadline(until)
		candidate.Options = append(candidate.Options, cpconfig.WithInstallCheck(func() error {
			return adaptive.CheckDeadline(m.owner.Instance)
		}))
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
	if update.Automatic {
		defer func() {
			if err != nil && !working.DiscardUnpublished() {
				m.retireObject(working.Object())
			}
		}()
	} else {
		defer rollback(working.Object(), "service")
	}
	record := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(working.Object()))
	for idx, real := range config.RealServers {
		if real.EligibleUntilMs != 0 {
			if err := working.SetRealServerState(uint32(idx), true); err != nil {
				return nil, publicationError(err)
			}
		}
	}
	root := policyRoot(generation, acceptedKey(pb.KindService, service.Parent.Name))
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
		if update.Inputs != nil || update.Grant != nil {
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
		candidate.Options = append(candidate.Options, m.reserveOwner(status.Error(codes.Unavailable, "cannot confirm growth owner")))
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
		// Operational updates may supersede this sample while its private ring is built.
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
		if m.adaptive[name] != attempt.Prior() || m.selectors[name] != previous {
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
	candidate.AllowReads = update.Sample != nil || update.Automatic
	candidate.KeepToken = update.Inputs != nil || update.Sample != nil
	return m.installRecord(generation, pb.KindVirtualService, name, incarnation, body, record, candidate)
}

// Keep the predecessor pinned through installation. A concurrent change
// invalidates the candidate before its generation becomes visible.
func (m *ModulePublisher) installRecord(generation *zone.Generation, kind pb.Kind, name string, incarnation, body []byte, record *layout.L3bVirtualServiceObject, candidate recordCandidate) (*pb.AcceptedVersionT, error) {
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
		if candidate.AllowReads {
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
	} else if kind == pb.KindVirtualService {
		delete(m.selectors, name)
		delete(m.adaptive, name)
	}
	maps.DeleteFunc(m.permits, func(key string, permit modulePermit) bool { return permit.Kind == kind && permit.Name == name })
	return accepted, nil
}

func (m *ModulePublisher) CreateService(ctx context.Context, request *pb.CreateServiceRequestT) (*pb.CreateServiceResponseT, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	generation, err := m.beginWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer m.release()
	defer m.finishWrite(ctx, generation)
	name := request.Name
	if err := m.checkCreate(generation, pb.KindService, name, request.Permit); err != nil {
		return nil, err
	}
	body, err := pb.EncodeServiceState(&pb.ServiceExportT{Name: name, PolicyRef: request.PolicyRef})
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	planned := m.permits[string(request.Permit)].Planned
	accepted, err := m.publishService(ctx, generation, name, planned, body, request.Permit)
	if err != nil {
		return nil, err
	}
	m.changeMembership(pb.KindService, nil, name, accepted.Incarnation, nil)
	return &pb.CreateServiceResponseT{Accepted: accepted}, nil
}

func (m *ModulePublisher) virtualSelectors(ctx context.Context, generation *zone.Generation) ([]*pb.VsKeyT, error) {
	selectors := []*pb.VsKeyT{}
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
		current, _, _, err := pb.DecodeVirtualState(m.exportFor(&object.Entity))
		if err != nil || current.Key.Validate() != nil || acceptedKey(pb.KindVirtualService, current.Name) != entry.Name {
			return nil, status.Error(codes.Unavailable, "invalid selector inventory")
		}
		selectors = append(selectors, current.Key)
	}
	return selectors, nil
}

func (m *ModulePublisher) CreateVirtualService(ctx context.Context, request *pb.CreateVirtualServiceRequestT) (*pb.CreateVirtualServiceResponseT, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	generation, err := m.beginWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer m.release()
	defer m.finishWrite(ctx, generation)
	name := request.Vs.Name
	if err := m.checkCreate(generation, pb.KindVirtualService, name, request.Permit); err != nil {
		return nil, err
	}
	if _, err := selectorCapacity(request.Vs); err != nil {
		return nil, err
	}
	service := pb.Clone(request.Vs, pb.GetRootAsVirtualService)

	resolveSourceDefaults(service)
	m.policy.InheritTCP(service)
	parentName := service.Parent.Name
	parent, err := m.acceptedPage(generation, pb.KindService, parentName)
	if err != nil && status.Code(err) != codes.NotFound {
		return nil, err
	}
	var resolved *pb.ObjectRefT
	if parent != nil {
		resolved = &pb.ObjectRefT{Name: parentName, Incarnation: parent.Accepted.Incarnation}
	}
	selectors, err := m.virtualSelectors(ctx, generation)
	if err != nil {
		return nil, err
	}
	if err := identity.CheckCreate(request.Vs, resolved, selectors); err != nil {
		return nil, err
	}
	slots := pb.Value(request.InitialSessionSlots)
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
	if ceiling := pb.Value(service.MaxSessionSlots); ceiling != 0 && slots > ceiling {
		return nil, status.Error(codes.InvalidArgument, "initial capacity exceeds ceiling")
	}
	reals, err := identity.ReconcileRealStates(service, nil)
	if err != nil {
		return nil, err
	}
	body, err := pb.EncodeVirtualState(service, slots, reals)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	planned := m.permits[string(request.Permit)].Planned
	accepted, err := m.publishVirtual(ctx, generation, name, planned, body, virtualUpdate{Grant: request.Permit})
	if err != nil {
		return nil, err
	}
	m.changeMembership(pb.KindVirtualService, resolved, name, accepted.Incarnation, service.Key)
	return &pb.CreateVirtualServiceResponseT{Accepted: accepted, CreatedReals: m.views[name].CreatedStates(nil)}, nil
}

// ResizeVirtualServiceSessions orders capacity changes with VS replacement.
func (m *ModulePublisher) ResizeVirtualServiceSessions(ctx context.Context, request *pb.ResizeVirtualServiceSessionsRequestT) (*pb.ResizeVirtualServiceSessionsResponseT, error) {
	return m.resizeSessions(ctx, request, virtualUpdate{})
}

func (m *ModulePublisher) resizeSessions(ctx context.Context, request *pb.ResizeVirtualServiceSessionsRequestT, update virtualUpdate) (*pb.ResizeVirtualServiceSessionsResponseT, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	accepted, err := m.updateVirtual(ctx, request.Name, nil, update, func(base identity.RealUpdateBase) ([]byte, error) {
		if !bytes.Equal(base.Token, request.ExpectedToken) {
			return nil, status.Error(codes.Aborted, "stale session resize token")
		}
		service, slots, states, err := decodeVirtual(request.Name, base.Export)
		if err != nil {
			return nil, err
		}
		target := pb.Value(request.NewSlots)
		if target < slots {
			return nil, status.Error(codes.FailedPrecondition, "cannot shrink session table")
		}
		if target == slots {
			return nil, nil
		}
		capacity := uint32(1) << bits.Len32(target-1)
		if capacity > pb.Value(service.MaxSessionSlots) {
			return nil, status.Error(codes.FailedPrecondition, "session capacity exceeds ceiling")
		}
		return pb.EncodeVirtualState(service, capacity, states)
	})
	if err != nil {
		return nil, err
	}
	return &pb.ResizeVirtualServiceSessionsResponseT{Accepted: accepted}, nil
}

// Freeze inherited overrides at acceptance. Absent stored classes always
// denote the fixed 60 s fallback, independent of the next owner's policy.
func (m operationPolicy) InheritTCP(service *pb.VirtualServiceT) {
	if service.SessionTimeouts != nil && service.SessionTimeouts.Tcp != nil {
		return
	}
	if m.Syn == 60000 && m.Established == 60000 && m.TimeWait == 60000 {
		return
	}
	if service.SessionTimeouts == nil {
		service.SessionTimeouts = &pb.SessionTimeoutsT{}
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

func resolveSourceDefaults(service *pb.VirtualServiceT) {
	if service.SourceBaseIpv4 == nil {
		service.SourceBaseIpv4 = make([]byte, 4)
	}
	if service.SourceBaseIpv6 == nil {
		service.SourceBaseIpv6 = make([]byte, 16)
	}
	if template := service.SourceTemplateIpv6; template != nil && template.PrefixLength == nil {
		template.PrefixLength = new(uint32(128))
	}
}

// Compare resolved defaults without changing the export or TCP inheritance.
func normalizeForComparison(service *pb.VirtualServiceT) {
	service.Ops = new(pb.Value(service.Ops))
	service.WlcPower = new(pb.Value(service.WlcPower))
	if service.Encapsulation == nil {
		service.Encapsulation = new(pb.EncapsulationIpip)
	}
	if service.SessionTimeouts == nil {
		service.SessionTimeouts = &pb.SessionTimeoutsT{}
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

func (m *ModulePublisher) replaceVirtualService(base identity.RealUpdateBase, request *pb.UpdateVirtualServiceRequestT) ([]byte, error) {
	current, slots, states, err := base.Decode()
	if err != nil {
		return nil, status.Error(codes.Unavailable, "invalid accepted service")
	}
	if err := identity.CheckReplacement(request, current, base.Token); err != nil {
		return nil, err
	}
	if current.Retiring {
		return nil, status.Error(codes.FailedPrecondition, "virtual service retiring")
	}
	if _, err := selectorCapacity(request.Vs); err != nil {
		return nil, err
	}
	next := pb.Clone(request.Vs, pb.GetRootAsVirtualService)

	resolveSourceDefaults(next)
	m.policy.InheritTCP(next)
	if pb.Value(next.MaxSessionSlots) < slots {
		return nil, status.Error(codes.FailedPrecondition, "ceiling below current capacity")
	}
	previous := map[identity.EndpointKey]*pb.RealT{}
	for _, member := range current.Reals.Members {
		previous[identity.Endpoint(member.Key)] = member
	}
	if len(previous) != len(states) {
		return nil, status.Error(codes.Unavailable, "inconsistent real membership")
	}
	for _, state := range states {
		key := state.Real.Key
		if key == nil || previous[identity.Endpoint(key)] == nil {
			return nil, status.Error(codes.Unavailable, "unexpected accepted real")
		}
	}
	updated, err := identity.ReconcileRealStates(next, states)
	if err != nil {
		return nil, err
	}
	for _, member := range next.Reals.Members {
		if survivor := previous[identity.Endpoint(member.Key)]; survivor != nil {
			member.InitialWeight = survivor.InitialWeight
			member.InitialAdminEnabled = survivor.InitialAdminEnabled
		}
	}
	comparison := pb.Clone(next, pb.GetRootAsVirtualService)
	normalizeForComparison(current)
	normalizeForComparison(comparison)
	if pb.Equal(comparison, current) {
		return nil, nil
	}
	body, err := pb.EncodeVirtualState(next, slots, updated)
	if err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	return body, nil
}

// UpdateVirtualService keeps the table and the identities of surviving reals.
func (m *ModulePublisher) UpdateVirtualService(ctx context.Context, request *pb.UpdateVirtualServiceRequestT) (*pb.UpdateVirtualServiceResponseT, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	response := &pb.UpdateVirtualServiceResponseT{}
	accepted, err := m.updateVirtual(ctx, request.Vs.Name, response, virtualUpdate{}, func(base identity.RealUpdateBase) ([]byte, error) {
		return m.replaceVirtualService(base, request)
	})
	if err != nil {
		return nil, err
	}
	response.Accepted = accepted
	return response, nil
}

func (m *ModulePublisher) updateVirtual(ctx context.Context, name string, response *pb.UpdateVirtualServiceResponseT, update virtualUpdate, apply func(identity.RealUpdateBase) ([]byte, error)) (*pb.AcceptedVersionT, error) {
	begin := m.beginWrite
	if update.Automatic {
		begin = m.beginMaintenance
	}
	generation, err := begin(ctx)
	if err != nil {
		return nil, err
	}
	defer m.release()
	if update.Automatic {
		defer m.finishMaintenance(ctx, generation)
	} else {
		defer m.finishWrite(ctx, generation)
	}
	page, err := m.pinnedExport(generation, pb.KindVirtualService, name)
	if err != nil {
		return nil, err
	}
	previous, _, err := m.virtualView(generation, name)
	if err != nil {
		return nil, err
	}
	candidate, err := apply(identity.RealUpdateBase{Token: page.Accepted.Token, Export: page.Chunk, States: previous.States})
	if err != nil {
		return nil, err
	}
	if candidate == nil {
		return page.Accepted, nil
	}
	accepted, err := m.publishVirtual(ctx, generation, name, page.Accepted.Incarnation, candidate, update)
	if err == nil && response != nil {
		response.CreatedReals = m.views[name].CreatedStates(previous)
	}
	return accepted, err
}

func (m *ModulePublisher) UpdateRealServerState(ctx context.Context, request *pb.UpdateRealServerStateRequestT) (*pb.UpdateRealServerStateResponseT, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	accepted, err := m.updateVirtual(ctx, request.Name, nil, virtualUpdate{}, func(base identity.RealUpdateBase) ([]byte, error) {
		return identity.ApplyRealUpdate(base, request.Name, request.ExpectedToken, request.Targets)
	})
	if err != nil {
		return nil, err
	}
	return &pb.UpdateRealServerStateResponseT{Accepted: accepted}, nil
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
