package l3b

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"sync/atomic"
	"time"
	"unsafe"

	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protowire"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

type sessionScan struct {
	layers   [2]*layout.Fwmap
	ids      [2][]byte
	end      [2]uint32
	position uint32
	chain    []byte
}

// Capacity grows strictly within one incarnation, so a layer retains its ID
// across demotion and removing the back changes the chain ID.
func (m *sessionScan) Start(table *layout.Fwtable, instance uint32, incarnation, cursor []byte) error {
	scope := binary.BigEndian.AppendUint32([]byte("l3b-layer:"), instance)
	scope = append(scope, incarnation...)
	chain := sha256.New()
	front := table.Head.Load()
	if front == nil {
		return status.Error(codes.Unavailable, "no active session layer")
	}
	for idx, layer := 0, front; layer != nil; idx, layer = idx+1, layer.Next.Load() {
		if idx >= len(m.layers) || layer.IndexSize == 0 || layer.IndexSize > 1<<30 || (idx != 0 && layer.IndexSize >= front.IndexSize) {
			return status.Error(codes.Unavailable, "inconsistent session layers")
		}
		id := sha256.Sum256(binary.BigEndian.AppendUint32(scope, layer.IndexSize))
		m.layers[idx], m.ids[idx] = layer, id[:]
		m.end[idx] = min(layer.IndexSize, atomic.LoadUint32(&layer.KeyCursor))
		chain.Write(id[:])
	}
	m.chain = chain.Sum(nil)
	return m.resume(cursor)
}

const sessionCursorBody = 12 + sha256.Size

func (m *sessionScan) resume(cursor []byte) error {
	if len(cursor) == 0 {
		return nil
	}
	if !bytes.Equal(m.chain, cursor[12:]) {
		return status.Error(codes.Aborted, "session chain changed")
	}
	for idx, end := range m.end {
		bound := binary.BigEndian.Uint32(cursor[4*idx:])
		if bound > end {
			return status.Error(codes.Aborted, "session layer changed")
		}
		m.end[idx] = bound
	}
	m.position = binary.BigEndian.Uint32(cursor[8:])
	if m.position == 0 || m.position >= m.end[0]+m.end[1] {
		return status.Error(codes.Aborted, "invalid session position")
	}
	return nil
}

func (m *sessionScan) CursorBody() []byte {
	body := binary.BigEndian.AppendUint32(nil, m.end[0])
	body = binary.BigEndian.AppendUint32(body, m.end[1])
	body = binary.BigEndian.AppendUint32(body, m.position)
	return append(body, m.chain...)
}

func sessionAddress(family byte, address [16]byte) []byte {
	switch family {
	case 4:
		if [12]byte(address[4:]) == [12]byte{} {
			return address[:4]
		}
	case 6:
		return address[:]
	}
	return nil
}

func (m *sessionScan) record(ctx context.Context, now uint64) (*pb.SessionRecord, error) {
	i, slot, role := 0, m.position, pb.LayerRole_LAYER_ROLE_FRONT
	if slot >= m.end[0] {
		i, slot, role = 1, slot-m.end[0], pb.LayerRole_LAYER_ROLE_BACK
	}
	k, v, err := objectshm.ReadStableSlot(ctx, m.layers[i], slot)
	if err != nil {
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	if v.ExpiresAt <= now {
		return nil, nil
	}
	key := &pb.SessionKey{Client: sessionAddress(k.Family, k.SrcAddr), Vip: sessionAddress(k.Family, k.DstAddr)}
	switch k.Transport {
	case unix.IPPROTO_TCP:
		key.Protocol = pb.Transport_TRANSPORT_TCP
	case unix.IPPROTO_UDP:
		key.Protocol = pb.Transport_TRANSPORT_UDP
	}
	real := &pb.RealKey{DestinationAddress: sessionAddress(v.Family, v.Destination)}
	if k.PortsPresent == 1 {
		key.ClientPort, key.VipPort = new(uint32(k.SrcPort)), new(uint32(k.DstPort))
	} else if k.PortsPresent != 0 || k.SrcPort != 0 || k.DstPort != 0 {
		return nil, status.Error(codes.Unavailable, "invalid flow ports")
	}
	if v.PortPresent == 1 {
		real.Port = new(uint32(v.Port))
	} else if v.PortPresent != 0 || v.Port != 0 {
		return nil, status.Error(codes.Unavailable, "invalid real port")
	}
	row := &pb.SessionRecord{Key: key, Real: &pb.RealRef{Key: real, Incarnation: v.Incarnation[:]}, ExpiresAtMs: v.ExpiresAt, LayerId: m.ids[i], LayerRole: role}
	if v.Incarnation == [32]byte{} || k.Reserved != 0 || row.Validate() != nil {
		return nil, status.Error(codes.Unavailable, "invalid session record")
	}
	return row, nil
}

// ListSessions walks physical slots without changing affinity or expiry.
func (m *ModulePublisher) ListSessions(ctx context.Context, request *pb.ListSessionsRequest) (*pb.ListSessionsResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	if request.GetScope() != nil || request.GetAll() || len(request.GetInclude()) != 0 || request.GetScanLimit() != 0 {
		return nil, status.Error(codes.Unimplemented, "extended session scan unavailable")
	}
	limit, err := m.policy.Records(request.GetLimit())
	if err != nil {
		return nil, err
	}
	generation, err := m.pinCurrent()
	if err != nil {
		return nil, err
	}
	defer generation.Release()
	cursor, err := m.openCursor(sessionCursor, pb.Kind_KIND_VIRTUAL_SERVICE, request.GetCursor(), sessionCursorBody)
	if err != nil {
		return nil, err
	}
	name := request.GetName()
	accepted, err := m.pinnedExport(generation, pb.Kind_KIND_VIRTUAL_SERVICE, name)
	if err != nil {
		if len(request.GetCursor()) != 0 && status.Code(err) == codes.NotFound {
			return nil, status.Error(codes.Aborted, "session owner deleted")
		}
		return nil, err
	}
	key := acceptedKey(pb.Kind_KIND_VIRTUAL_SERVICE, name)
	vs := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(generation.LookupObject(acceptedType, key)))
	table := (*layout.L3bSessionTableObject)(unsafe.Pointer(generation.LookupObject(objectshm.SessionTableObjectType, key)))
	if table == nil || vs.VirtualService.SessionTable.Get() != table {
		return nil, status.Error(codes.Unavailable, "inconsistent session table")
	}
	ref := &pb.ObjectRef{Name: name, Incarnation: accepted.GetAccepted().GetIncarnation()}
	var scan sessionScan
	if err := scan.Start(&table.Table, m.owner.Instance.Dp.InstanceIdx, ref.Incarnation, cursor); err != nil {
		return nil, err
	}
	domain, err := objectshm.ClockDomain()
	if err != nil {
		return nil, status.Error(codes.Unavailable, "unknown clock domain")
	}
	now, err := objectshm.MonotonicMillis()
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	service, _, _, err := pb.DecodeRetainedVirtualService(accepted.Chunk)
	if err != nil || service.GetName() != name {
		return nil, status.Error(codes.Unavailable, "invalid session owner")
	}
	batch := &pb.SessionBatch{
		Vs: ref, Service: proto.CloneOf(service.Parent), Accepted: accepted.Accepted,
		ChainId: scan.chain, ClockDomain: []byte(domain), NowMs: &now,
		FrontLayerId: scan.ids[0], BackLayerId: scan.ids[1],
		Observations: &pb.Observations{
			Generation:   publicationID(m.owner.Instance.Dp.InstanceIdx, generation.Gen),
			ObservedAtMs: new(uint64(time.Now().UnixMilli())),
		},
	}
	page := &pb.SessionPage{Batches: []*pb.SessionBatch{batch}, Scope: &pb.ListScope{Vs: ref}, End: &pb.PageEnd{}, ScanBudget: uint32(m.policy.ScanSteps)}
	if err := scan.ReadPage(ctx, &table.Table, page, m.policy, limit); err != nil {
		return nil, err
	}
	if !page.End.Complete {
		page.End.NextCursor = m.signCursor(sessionCursor, pb.Kind_KIND_VIRTUAL_SERVICE, scan.CursorBody())
	}
	return &pb.ListSessionsResponse{Page: page}, nil
}

func (m *sessionScan) ReadPage(ctx context.Context, table *layout.Fwtable, page *pb.SessionPage, policy operationPolicy, limit int) error {
	batch := page.Batches[0]
	end := m.end[0] + m.end[1]
	remaining := policy.ResponseBytes - proto.Size(page) - cursorOverhead - sessionCursorBody - 32
	for steps := 0; steps < policy.ScanSteps && m.position < end && len(batch.Records) < limit; steps++ {
		if err := ctx.Err(); err != nil {
			return status.FromContextError(err).Err()
		}
		batch.ExaminedSlots++
		row, err := m.record(ctx, batch.GetNowMs())
		if err != nil {
			return err
		}
		if row != nil {
			size := protowire.SizeTag(5) + protowire.SizeBytes(proto.Size(row))
			if size > remaining {
				if len(batch.Records) == 0 {
					return status.Error(codes.ResourceExhausted, "session exceeds page budget")
				}
				break
			}
			remaining -= size
			batch.Records = append(batch.Records, row)
		}
		m.position++
	}
	if table.Head.Load() != m.layers[0] || m.layers[0].Next.Load() != m.layers[1] {
		return status.Error(codes.Aborted, "session chain changed")
	}
	page.End.Complete = m.position == end
	return nil
}
