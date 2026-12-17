//go:build linux && (amd64 || arm64)

package nativetest

import "github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"

// RoundWithBufferID returns an opaque identity for comparing input slots across rounds.
func (m *Dataplane) RoundWithBufferID(device uint16, frame []byte) (*RoundResult, uint64, error) {
	tailroom := uint16(max(0, 256-len(frame)))
	build := m.built([][]byte{frame}, exact([]uint16{tailroom}))
	var identity uint64
	result, err := m.run(round{
		Name:    "recycled input",
		Request: helperproto.Request{Op: uint64(helperproto.OpRound)},
		Devices: []uint16{device},
		Whole:   true,
	}, func(scratch *arena, request *helperproto.Request) ([]*helperproto.Packet, error) {
		packets, err := build(scratch, request)
		identity = request.First
		return packets, err
	})
	return result, identity, err
}
