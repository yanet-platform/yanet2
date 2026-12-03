package l3b_test

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"

	"github.com/stretchr/testify/require"

	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// The positive request vector of the draft (revision 4): a 16-byte mutation token
// and two targets in their authored order.
func updateRealServerStateVector(token []byte) *l3bpb.UpdateRealServerStateRequest {
	enabled := false
	enabledSecond := true
	port := uint32(80)
	portSecond := uint32(443)

	return &l3bpb.UpdateRealServerStateRequest{
		Name:          "vs1",
		ExpectedToken: token,
		Targets: []*l3bpb.SetState{
			{
				Real: &l3bpb.RealRef{
					Key: &l3bpb.RealKey{
						DestinationAddress: []byte{10, 0, 0, 1},
						Port:               &port,
					},
					Incarnation: []byte{0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17, 0x18},
				},
				Enabled: &enabled,
			},
			{
				Real: &l3bpb.RealRef{
					Key: &l3bpb.RealKey{
						DestinationAddress: []byte{10, 0, 0, 2},
						Port:               &portSecond,
					},
					Incarnation: []byte{0x21, 0x22, 0x23, 0x24, 0x25, 0x26, 0x27, 0x28},
				},
				Enabled: &enabledSecond,
			},
		},
	}
}

// Test_CanonicalUpdateRealServerState_BindsTheRequest verifies that the digest a
// manifest carries is computed from the request value itself and matches the
// documented canonical bytes.
func Test_CanonicalUpdateRealServerState_BindsTheRequest(t *testing.T) {
	token := []byte{
		0, 0, 0, 0, 0, 0, 0, 3,
		0, 0, 0, 0, 0, 0, 0, 11,
	}
	canonical, err := l3b.CanonicalUpdateRealServerState(updateRealServerStateVector(token))
	require.NoError(t, err)
	require.Len(t, canonical, 80)
	require.Equal(t,
		"8a01037673319201100000000000000003000000000000000b9a01180a140a080a040a0000011050"+
			"1208111213141516171810009a01190a150a090a040a00000210bb03120821222324252627281001",
		hex.EncodeToString(canonical),
	)
	digest := sha256.Sum256(canonical)
	require.Equal(t, "1e0a0d9f00a492ee2d0c24d3be987ef3442ba727817dd342ca58f5e5227752e8",
		hex.EncodeToString(digest[:]))

	// A different requested value is a different digest, so the two cannot be
	// confused for one another.
	other := updateRealServerStateVector(token)
	other.Targets[0].Enabled = nil
	otherCanonical, err := l3b.CanonicalUpdateRealServerState(other)
	require.NoError(t, err)
	require.NotEqual(t, canonical, otherCanonical)
}

// Test_CanonicalUpdateRealServerState_RefusesAnEightByteToken verifies the
// token-length rule: exactly 16 bytes, epoch and identity, each 8 bytes
// big-endian.
func Test_CanonicalUpdateRealServerState_RefusesAnEightByteToken(t *testing.T) {
	_, err := l3b.CanonicalUpdateRealServerState(updateRealServerStateVector(
		[]byte{1, 2, 3, 4, 5, 6, 7, 8},
	))
	require.ErrorContains(t, err, "exactly 16 bytes")

	// A zero identity is not a token either.
	_, err = l3b.CanonicalUpdateRealServerState(updateRealServerStateVector(
		[]byte{0, 0, 0, 0, 0, 0, 0, 3, 0, 0, 0, 0, 0, 0, 0, 0},
	))
	require.ErrorContains(t, err, "zero identity")
}

// Test_CanonicalUpdateRealServerState_KeepsTheEarlierRefusalFirst verifies that
// the token rule does not jump in front of the checks that precede it: an empty
// target list is reported as such even when the token is also wrong.
func Test_CanonicalUpdateRealServerState_KeepsTheEarlierRefusalFirst(t *testing.T) {
	request := updateRealServerStateVector([]byte{1, 2, 3, 4, 5, 6, 7, 8})
	request.Targets = nil
	_, err := l3b.CanonicalUpdateRealServerState(request)
	require.ErrorContains(t, err, "targets must not be empty")
	require.NotContains(t, err.Error(), "expected_token")
}
