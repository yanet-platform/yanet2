package l3b

import (
	"bytes"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"hash/crc32"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
)

const (
	snapshotCursor byte = iota + 1
	inventoryCursor
	statusCursor
	sessionCursor
	realCursor

	cursorHeader   = 2
	cursorOverhead = cursorHeader + sha256.Size + crc32.Size
	positionSize   = sha256.Size + 8
)

func (m *ModulePublisher) cursorMAC(data []byte) []byte {
	mac := hmac.New(sha256.New, m.cursorKey)
	mac.Write([]byte("cursor:"))
	mac.Write(data)
	return mac.Sum(nil)
}

func (m *ModulePublisher) encodeCursor(purpose byte, kind pb.Kind, body []byte) []byte {
	data := make([]byte, 0, cursorOverhead+len(body))
	data = append(data, purpose, byte(kind))
	data = append(data, body...)
	data = append(data, m.cursorMAC(data)...)
	return binary.BigEndian.AppendUint32(data, crc32.ChecksumIEEE(data))
}

// Check for damage before testing whether this publisher issued the cursor.
func (m *ModulePublisher) openCursor(purpose byte, kind pb.Kind, cursor []byte, size int) ([]byte, error) {
	if len(cursor) == 0 {
		return nil, nil
	}
	if len(cursor) != cursorOverhead+size || cursor[0] != purpose || cursor[1] != byte(kind) {
		return nil, status.Error(codes.InvalidArgument, "malformed or wrong-purpose cursor")
	}
	data := cursor[:len(cursor)-crc32.Size]
	if crc32.ChecksumIEEE(data) != binary.BigEndian.Uint32(cursor[len(data):]) {
		return nil, status.Error(codes.InvalidArgument, "damaged cursor")
	}
	end := cursorHeader + size
	if !hmac.Equal(data[end:], m.cursorMAC(data[:end])) {
		return nil, status.Error(codes.Aborted, "cursor cannot be resumed")
	}
	return cursor[cursorHeader:end], nil
}

func (m *ModulePublisher) positionCursor(purpose byte, kind pb.Kind, revision []byte, position int) []byte {
	return m.encodeCursor(purpose, kind, binary.BigEndian.AppendUint64(bytes.Clone(revision), uint64(position)))
}

func (m *ModulePublisher) objectRevision(name string, accepted *pb.AcceptedVersionT, encoding uint32) []byte {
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
