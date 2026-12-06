package authority_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// Test_ReceiveBacking_ClosesRejectedDescriptors observes closure from both peers.
func Test_ReceiveBacking_ClosesRejectedDescriptors(t *testing.T) {
	for _, tc := range []struct {
		name    string
		payload []byte
		rights  int
	}{
		{name: "truncated payload", payload: []byte{1, 1}, rights: 1},
		{name: "multiple rights in padding", payload: []byte{1}, rights: 2},
		{name: "truncated rights", payload: []byte{1}, rights: 8},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkRejectedBacking(t, tc.payload, tc.rights)
		})
	}
}

func checkRejectedBacking(t *testing.T, payload []byte, rights int) {
	t.Helper()
	channel, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	defer unix.Close(channel[0])
	receivedChannel := channel[1]
	defer func() {
		if receivedChannel >= 0 {
			_ = unix.Close(receivedChannel)
		}
	}()

	attachment, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_STREAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, 0)
	require.NoError(t, err)
	defer unix.Close(attachment[0])
	descriptors := make([]int, rights)
	for index := range descriptors {
		descriptors[index] = attachment[1]
	}
	sendError := unix.Sendmsg(channel[0], payload, unix.UnixRights(descriptors...), nil, unix.MSG_NOSIGNAL)
	closeError := unix.Close(attachment[1])
	require.NoError(t, sendError)
	require.NoError(t, closeError)

	file, err := authority.ReceiveBacking(receivedChannel)
	receivedChannel = -1
	if file != nil {
		_ = file.Close()
	}
	require.ErrorContains(t, err, "invalid l3b backing handoff")
	require.Nil(t, file)
	for _, peer := range []int{channel[0], attachment[0]} {
		var buffer [1]byte
		length, err := unix.Read(peer, buffer[:])
		require.NoError(t, err)
		require.Zero(t, length, "peer must observe closure")
	}
}
