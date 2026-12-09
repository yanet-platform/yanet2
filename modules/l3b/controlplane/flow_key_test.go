package l3b_test

import (
	"bytes"
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// Test_FlowKey_EncodesCanonicalTuple verifies that absent fields and IPv4
// tails are deterministic, and that explicit port zero is not a wildcard.
func Test_FlowKey_EncodesCanonicalTuple(t *testing.T) {
	client := [16]byte{192, 0, 2, 1, 255, 254}
	vip := [16]byte{198, 51, 100, 2, 255, 253}
	portless, ok := testutils.FlowKeyBytes(4, unix.IPPROTO_TCP, client, vip, nil)
	require.True(t, ok)
	require.Equal(t, [40]byte{
		0: 4, 1: unix.IPPROTO_TCP, 4: 192, 6: 2, 7: 1,
		20: 198, 21: 51, 22: 100, 23: 2,
	}, portless)
	zeroPorts, ok := testutils.FlowKeyBytes(4, unix.IPPROTO_TCP, client, vip, &[4]byte{})
	require.True(t, ok)
	portless[2] = 1
	require.Equal(t, portless, zeroPorts)
	ports := [4]byte{1, 2, 3, 4}
	withPorts, ok := testutils.FlowKeyBytes(4, unix.IPPROTO_TCP, client, vip, &ports)
	require.True(t, ok)
	copy(portless[36:], ports[:])
	require.Equal(t, portless, withPorts)
	client[15] = 8
	vip[15] = 9
	specific, ok := testutils.FlowKeyBytes(6, unix.IPPROTO_UDP, client, vip, &ports)
	require.True(t, ok)
	require.Equal(t, [40]byte{
		0: 6, 1: unix.IPPROTO_UDP, 2: 1, 4: 192, 6: 2, 7: 1, 8: 255, 9: 254, 19: 8,
		20: 198, 21: 51, 22: 100, 23: 2, 24: 255, 25: 253, 35: 9,
		36: 1, 37: 2, 38: 3, 39: 4,
	}, specific)
	portlessIPv6, ok := testutils.FlowKeyBytes(6, unix.IPPROTO_UDP, client, vip, nil)
	require.True(t, ok)
	specific[2] = 0
	clear(specific[36:])
	require.Equal(t, specific, portlessIPv6)
}

// Test_FlowKey_RejectsUnknownTuple verifies that invalid family and transport
// leave the previously stored bytes untouched.
func Test_FlowKey_RejectsUnknownTuple(t *testing.T) {
	for _, tc := range []struct {
		name      string
		family    uint8
		transport uint8
	}{
		{"unknown family", 0, unix.IPPROTO_TCP},
		{"non-session protocol", 4, unix.IPPROTO_ICMP},
	} {
		t.Run(tc.name, func(t *testing.T) {
			key, ok := testutils.FlowKeyBytes(tc.family, tc.transport, [16]byte{}, [16]byte{}, nil)
			require.False(t, ok)
			require.Equal(t, bytes.Repeat([]byte{0xff}, len(key)), key[:])
		})
	}
}
