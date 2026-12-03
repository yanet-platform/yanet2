package authority_test

import (
	"encoding/binary"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// Test_ServicePolicyGeometry verifies the two record lengths against the control
// numbers of the frozen pair: source `s`, key `k`, revision `r` is an 11-byte frame
// and a 72-byte policy record, and a two-worker catalogue is 136 bytes.
func Test_ServicePolicyGeometry(t *testing.T) {
	frame := emptyPolicyFrame("s", "k", "r")
	require.Equal(t, []byte{
		0x00, 0x01, 's', 0x00, 0x01, 'k', 0x00, 0x01, 'r', 0x01, 0x00,
	}, frame)

	size, ok := authority.ServicePolicyRecordSize(len(frame))
	require.True(t, ok)
	require.Equal(t, uint64(72), size)

	catalogue, ok := authority.PolicyCountersRecordSize(2)
	require.True(t, ok)
	require.Equal(t, uint64(136), catalogue)

	_, ok = authority.PolicyCountersRecordSize(0)
	require.False(t, ok)
	_, ok = authority.ServicePolicyRecordSize(0)
	require.False(t, ok)
}

// Test_IsEmptyPolicyFrame verifies the emptiness rule: only the ordered triples and
// the `deny_all` tail are the explicit empty policy. A non-empty rule list, a
// truncated triple and a changed tail are not.
func Test_IsEmptyPolicyFrame(t *testing.T) {
	require.True(t, authority.IsEmptyPolicyFrame(emptyPolicyFrame("a", "b", "c")))

	nonEmpty := append(emptyPolicyFrame("a", "b", "c")[:len(emptyPolicyFrame("a", "b", "c"))-2], 0x02, 0x00)
	require.False(t, authority.IsEmptyPolicyFrame(nonEmpty),
		"a rule list is not the empty policy")

	changed := append([]byte(nil), emptyPolicyFrame("a", "b", "c")...)
	changed[len(changed)-1] = 0x01
	require.False(t, authority.IsEmptyPolicyFrame(changed),
		"the deny_all tail is exact")

	require.False(t, authority.IsEmptyPolicyFrame([]byte{0x00}))
	require.False(t, authority.IsEmptyPolicyFrame(nil))

	for _, tc := range []struct {
		name  string
		frame []byte
	}{
		{"tail without tuple", []byte{1, 0}},
		{"missing revision", emptyPolicyFrame("a", "b", "c")[3:]},
		{"extra component", append([]byte{0, 1, 'd'}, emptyPolicyFrame("a", "b", "c")...)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.False(t, authority.IsEmptyPolicyFrame(tc.frame))
		})
	}
}

// emptyPolicyFrame builds the canonical frame of the frozen pair: each of the three
// canonical strings with its own two-byte big-endian length, then the tail.
func emptyPolicyFrame(source, key, revision string) []byte {
	var frame []byte
	for _, value := range []string{source, key, revision} {
		length := make([]byte, 2)
		binary.BigEndian.PutUint16(length, uint16(len(value)))
		frame = append(frame, length...)
		frame = append(frame, value...)
	}

	return append(frame, 0x01, 0x00)
}
