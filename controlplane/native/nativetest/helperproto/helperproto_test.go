package helperproto_test

import (
	"bytes"
	"encoding/gob"
	"math"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
)

// Test_Ranges_MarshalBinary_RoundTripsThroughRequest verifies that the
// marks of a request reach the helper exactly as sent, in order, and leave
// the request's other fields and the next request of the stream intact.
func Test_Ranges_MarshalBinary_RoundTripsThroughRequest(t *testing.T) {
	many := make(helperproto.Ranges, 10000)
	for idx := range many {
		many[idx] = helperproto.Range{Offset: uint64(idx) * 4096, Size: uint64(idx%512 + 1)}
	}
	cases := []struct {
		name  string
		marks helperproto.Ranges
	}{
		{name: "no marks"},
		{name: "one range", marks: helperproto.Ranges{{Offset: 0x1000, Size: 8}}},
		{
			name:  "extreme offsets and sizes",
			marks: helperproto.Ranges{{Offset: 0, Size: 1}, {Offset: math.MaxUint64, Size: math.MaxUint64}},
		},
		{name: "many ranges", marks: many},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			sent := []helperproto.Request{
				{Op: helperproto.OpDeliver, Offset: 0x2000, Marks: tc.marks},
				{Op: helperproto.OpRound, Worker: 1, Frames: [][]byte{{1, 2, 3}}},
			}
			var stream bytes.Buffer
			encoder := gob.NewEncoder(&stream)
			for idx := range sent {
				require.NoError(t, encoder.Encode(&sent[idx]))
			}

			decoder := gob.NewDecoder(&stream)
			for idx := range sent {
				var received helperproto.Request
				require.NoError(t, decoder.Decode(&received))
				require.Equal(t, sent[idx], received)
			}
		})
	}
}

// Test_Ranges_UnmarshalBinary_RejectsPartialRange verifies that packed
// bytes short of a whole range are refused.
func Test_Ranges_UnmarshalBinary_RejectsPartialRange(t *testing.T) {
	var ranges helperproto.Ranges
	require.Error(t, ranges.UnmarshalBinary(make([]byte, 17)))
}
