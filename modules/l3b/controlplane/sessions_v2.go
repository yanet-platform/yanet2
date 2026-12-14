package l3b

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/binary"
	"sync/atomic"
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
func sessionLayers(table *layout.Fwtable, instance uint32, incarnation []byte) (sessionScan, error) {
	var scan sessionScan
	scope := binary.BigEndian.AppendUint32([]byte("l3b-layer:"), instance)
	scope = append(scope, incarnation...)
	chain := sha256.New()
	front := table.Head.Load()
	if front == nil {
		return scan, status.Error(codes.Unavailable, "no active session layer")
	}
	for idx, layer := 0, front; layer != nil; idx, layer = idx+1, layer.Next.Load() {
		if idx >= len(scan.layers) || layer.IndexSize == 0 || layer.IndexSize > 1<<30 || (idx != 0 && layer.IndexSize >= front.IndexSize) {
			return scan, status.Error(codes.Unavailable, "inconsistent session layers")
		}
		id := sha256.Sum256(binary.BigEndian.AppendUint32(scope, layer.IndexSize))
		scan.layers[idx], scan.ids[idx] = layer, id[:]
		scan.end[idx] = min(layer.IndexSize, atomic.LoadUint32(&layer.KeyCursor))
		chain.Write(id[:])
	}
	scan.chain = chain.Sum(nil)
	return scan, nil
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

func (m *sessionScan) cursorBody() []byte {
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

func (m *sessionScan) record(now uint64) (*pb.SessionRecord, error) {
	i, slot, role := 0, m.position, pb.LayerRole_LAYER_ROLE_FRONT
	if slot >= m.end[0] {
		i, slot, role = 1, slot-m.end[0], pb.LayerRole_LAYER_ROLE_BACK
	}
	k, v, err := objectshm.ReadSlot(m.layers[i], slot)
	if err != nil {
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
	limit, err := m.policy.records(request.GetLimit())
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
	accepted, err := m.acceptedPage(generation, pb.Kind_KIND_VIRTUAL_SERVICE, name)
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
	scan, err := sessionLayers(&table.Table, m.owner.Instance.Dp.InstanceIdx, ref.Incarnation)
	if err != nil {
		return nil, err
	}
	if err := scan.resume(cursor); err != nil {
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
	page := &pb.SessionPage{Vs: ref, ChainId: scan.chain, ClockDomain: []byte(domain), NowMs: now}
	end := scan.end[0] + scan.end[1]
	remaining := m.policy.ResponseBytes - proto.Size(page) - cursorOverhead - sessionCursorBody - 16
	for steps := 0; steps < m.policy.ScanSteps && scan.position < end && len(page.Records) < limit; steps++ {
		if err := ctx.Err(); err != nil {
			return nil, status.FromContextError(err).Err()
		}
		row, err := scan.record(now)
		if err != nil {
			return nil, err
		}
		if row != nil {
			size := protowire.SizeTag(5) + protowire.SizeBytes(proto.Size(row))
			if size > remaining {
				if len(page.Records) == 0 {
					return nil, status.Error(codes.ResourceExhausted, "session exceeds page budget")
				}
				break
			}
			remaining -= size
			page.Records = append(page.Records, row)
		}
		scan.position++
	}
	if table.Table.Head.Load() != scan.layers[0] || scan.layers[0].Next.Load() != scan.layers[1] {
		return nil, status.Error(codes.Aborted, "session chain changed")
	}
	page.Complete = scan.position == end
	if !page.Complete {
		page.NextCursor = m.signCursor(sessionCursor, pb.Kind_KIND_VIRTUAL_SERVICE, scan.cursorBody())
	}
	return &pb.ListSessionsResponse{Page: page}, nil
}
