package authority_test

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// Test_ParseObjectName_F01Domain verifies that the exact byte domain is accepted
// before authority lookup or legacy-name copying.
func Test_ParseObjectName_F01Domain(t *testing.T) {
	for _, value := range []string{"a", "A-0_name.value", strings.Repeat("x", 79)} {
		name, err := authority.ParseObjectName(value)
		require.NoError(t, err)
		require.Equal(t, authority.ObjectName(value), name)
	}
	for _, value := range []string{"", strings.Repeat("x", 80), "space name", "slash/name", "é"} {
		_, err := authority.ParseObjectName(value)
		require.Error(t, err, value)
	}
}

// Test_IncarnationCodec_CanonicalNonzero verifies that the fixed-width nonzero
// representation is shared by object and real incarnations.
func Test_IncarnationCodec_CanonicalNonzero(t *testing.T) {
	encoded, err := authority.EncodeIncarnation(0x0102030405060708)
	require.NoError(t, err)
	require.Equal(t, []byte{1, 2, 3, 4, 5, 6, 7, 8}, encoded)
	decoded, err := authority.DecodeIncarnation(encoded)
	require.NoError(t, err)
	require.Equal(t, uint64(0x0102030405060708), decoded)

	_, err = authority.EncodeIncarnation(0)
	require.Error(t, err)
	for _, invalid := range [][]byte{nil, make([]byte, 7), make([]byte, 8), make([]byte, 9)} {
		_, err = authority.DecodeIncarnation(invalid)
		require.Error(t, err)
	}
}

// Test_MutationTokenCodec_CanonicalNonzeroPair verifies that both fenced
// identities retain their canonical order and width.
func Test_MutationTokenCodec_CanonicalNonzeroPair(t *testing.T) {
	want := authority.MutationToken{Epoch: 0x0102030405060708, RecordIdentity: 0x1112131415161718}
	encoded, err := authority.EncodeMutationToken(want)
	require.NoError(t, err)
	require.Equal(t, []byte{
		1, 2, 3, 4, 5, 6, 7, 8,
		17, 18, 19, 20, 21, 22, 23, 24,
	}, encoded)
	got, err := authority.DecodeMutationToken(encoded)
	require.NoError(t, err)
	require.Equal(t, want, got)

	for _, invalid := range []authority.MutationToken{{}, {Epoch: 1}, {RecordIdentity: 1}} {
		_, err = authority.EncodeMutationToken(invalid)
		require.Error(t, err)
	}
	for _, invalid := range [][]byte{nil, make([]byte, 15), make([]byte, 16), append(make([]byte, 8), 0, 0, 0, 0, 0, 0, 0, 1)} {
		_, err = authority.DecodeMutationToken(invalid)
		require.Error(t, err)
	}
}

// Test_RuntimeIdentityCodec_PurposeAndVersionFenced verifies that the canonical
// field order is preserved and incompatible identity domains are rejected.
func Test_RuntimeIdentityCodec_PurposeAndVersionFenced(t *testing.T) {
	want := authority.RuntimeIdentity{Instance: 1, OwnerEpoch: 2, RosterIdentity: 3, TargetIdentity: 4}
	publication, err := authority.EncodePublicationIdentity(want)
	require.NoError(t, err)
	cohort, err := authority.EncodeCohortIdentity(want)
	require.NoError(t, err)
	require.Equal(t, []byte{
		1, 1,
		0, 0, 0, 0, 0, 0, 0, 1,
		0, 0, 0, 0, 0, 0, 0, 2,
		0, 0, 0, 0, 0, 0, 0, 3,
		0, 0, 0, 0, 0, 0, 0, 4,
	}, publication)
	require.NotEqual(t, publication, cohort)

	got, err := authority.DecodePublicationIdentity(publication)
	require.NoError(t, err)
	require.Equal(t, want, got)
	got, err = authority.DecodeCohortIdentity(cohort)
	require.NoError(t, err)
	require.Equal(t, want, got)

	_, err = authority.DecodePublicationIdentity(cohort)
	require.Error(t, err)
	publication[0]++
	_, err = authority.DecodePublicationIdentity(publication)
	require.Error(t, err)
	for _, invalid := range [][]byte{
		make([]byte, 33),
		make([]byte, 35),
		{
			1, 1,
			0, 0, 0, 0, 0, 0, 0, 1,
			0, 0, 0, 0, 0, 0, 0, 2,
			0, 0, 0, 0, 0, 0, 0, 3,
			0, 0, 0, 0, 0, 0, 0, 0,
		},
	} {
		_, err = authority.DecodePublicationIdentity(invalid)
		require.Error(t, err)
	}
	_, err = authority.EncodeCohortIdentity(authority.RuntimeIdentity{Instance: 1})
	require.Error(t, err)
}
