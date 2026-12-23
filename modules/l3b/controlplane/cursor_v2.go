package l3b

import (
	"bytes"
	"crypto/ed25519"
	"crypto/sha256"
	"encoding/binary"
	"google.golang.org/protobuf/proto"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

const (
	snapshotCursor byte = iota + 1
	inventoryCursor
	statusCursor
	sessionCursor

	cursorHeader   = 2 + ed25519.PublicKeySize
	cursorOverhead = cursorHeader + ed25519.SignatureSize
	positionSize   = sha256.Size + 8
)

func (m *ModulePublisher) signCursor(purpose byte, kind pb.Kind, body []byte) []byte {
	data := make([]byte, 0, cursorOverhead+len(body))
	data = append(data, purpose, byte(kind))
	data = append(data, m.cursorSigner.Public().(ed25519.PublicKey)...)
	data = append(data, body...)
	return append(data, ed25519.Sign(m.cursorSigner, data)...)
}

// The embedded key distinguishes damage from a stale epoch. Only the current
// attachment's own key can authorize a continuation.
func (m *ModulePublisher) openCursor(purpose byte, kind pb.Kind, cursor []byte, size int) ([]byte, error) {
	if len(cursor) == 0 {
		return nil, nil
	}
	if len(cursor) != cursorOverhead+size || cursor[0] != purpose || cursor[1] != byte(kind) {
		return nil, status.Error(codes.InvalidArgument, "malformed or wrong-purpose cursor")
	}
	key := ed25519.PublicKey(cursor[2:cursorHeader])
	end := cursorHeader + size
	if !ed25519.Verify(key, cursor[:end], cursor[end:]) {
		return nil, status.Error(codes.InvalidArgument, "invalid cursor signature")
	}
	if !key.Equal(m.cursorSigner.Public()) {
		return nil, status.Error(codes.Aborted, "cursor owner changed")
	}
	return cursor[cursorHeader:end], nil
}

func (m *ModulePublisher) positionCursor(purpose byte, kind pb.Kind, revision []byte, position int) []byte {
	return m.signCursor(purpose, kind, binary.BigEndian.AppendUint64(bytes.Clone(revision), uint64(position)))
}

func (m *ModulePublisher) objectRevision(name string, accepted *pb.AcceptedVersion, encoding uint32) []byte {
	data := binary.BigEndian.AppendUint32(nil, m.owner.Instance.Dp.InstanceIdx)
	data = binary.BigEndian.AppendUint32(data, encoding)
	data = append(data, name...)
	data = append(data, accepted.Incarnation...)
	digest := sha256.Sum256(append(data, accepted.Token...))
	return digest[:]
}

func cursorPosition(body, revision []byte, size int) (int, error) {
	if len(body) == 0 {
		return 0, nil
	}
	position := binary.BigEndian.Uint64(body[sha256.Size:])
	if position == 0 {
		return 0, status.Error(codes.InvalidArgument, "invalid cursor position")
	}
	if !bytes.Equal(body[:sha256.Size], revision) || position >= uint64(size) {
		return 0, status.Error(codes.Aborted, "cursor context changed")
	}
	return int(position), nil
}

// The record limit may change between calls. Projection order carries no meaning.
func inventoryRevision(scope *pb.ListScope, include []pb.Include, versions ...[]byte) []byte {
	query, _ := proto.MarshalOptions{Deterministic: true}.Marshal(scope)
	digest := sha256.New()
	digest.Write(binary.BigEndian.AppendUint32(nil, uint32(len(query))))
	digest.Write(query)
	var mask byte
	for _, group := range include {
		mask |= 1 << group
	}
	digest.Write([]byte{mask})
	for _, version := range versions {
		digest.Write([]byte{byte(len(version))})
		digest.Write(version)
	}
	return digest.Sum(nil)
}
