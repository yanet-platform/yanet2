package cursor_test

import (
	"crypto/hmac"
	"crypto/sha256"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/internal/cursor"
)

// testSecret is a fixed instance secret for the codec cases.
var testSecret = []byte("0123456789abcdef0123456789abcdef")

// newCodec returns a codec over the fixed test secret.
func newCodec(t *testing.T) *cursor.Codec {
	t.Helper()

	codec, err := cursor.NewCodec(testSecret)
	require.NoError(t, err)
	return codec
}

// Test_Codec_RoundTrip_PreservesToken verifies that an encoded token decodes
// back to the purpose, scope and position it was issued for.
func Test_Codec_RoundTrip_PreservesToken(t *testing.T) {
	codec := newCodec(t)
	scope := []byte("vs-incarnation\x00\x01")

	for _, purpose := range []cursor.Purpose{
		cursor.PurposeNameMembership,
		cursor.PurposeConfigurationExport,
		cursor.PurposeSessionTraversal,
		cursor.PurposeStatusPage,
	} {
		encoded, err := codec.Encode(cursor.Token{
			Purpose:  purpose,
			Scope:    scope,
			Position: 1 << 40,
		})
		require.NoError(t, err)

		decoded, err := codec.Decode(encoded, purpose)
		require.NoError(t, err)
		require.Equal(t, purpose, decoded.Purpose)
		require.Equal(t, scope, decoded.Scope)
		require.Equal(t, uint64(1<<40), decoded.Position)
	}
}

// Test_Codec_Decode_EmptyStartsListing verifies that an empty continuation is
// the start of a listing rather than an error.
func Test_Codec_Decode_EmptyStartsListing(t *testing.T) {
	codec := newCodec(t)

	decoded, err := codec.Decode(nil, cursor.PurposeNameMembership)
	require.NoError(t, err)
	require.Equal(t, cursor.PurposeNameMembership, decoded.Purpose)
	require.Equal(t, uint64(0), decoded.Position)
}

// Test_Codec_Decode_EmptyUnknownPurposeIsRejected verifies that an empty
// continuation cannot introduce a purpose outside the published domain.
func Test_Codec_Decode_EmptyUnknownPurposeIsRejected(t *testing.T) {
	_, err := newCodec(t).Decode(nil, cursor.Purpose(255))
	require.ErrorIs(t, err, cursor.ErrPurpose)
}

// Test_Codec_Decode_TamperedByteIsMalformed verifies that any changed byte
// fails verification.
func Test_Codec_Decode_TamperedByteIsMalformed(t *testing.T) {
	codec := newCodec(t)
	scope := []byte("scope")

	encoded, err := codec.Encode(cursor.Token{
		Purpose:  cursor.PurposeStatusPage,
		Scope:    scope,
		Position: 7,
	})
	require.NoError(t, err)

	encoded[5] ^= 0x01
	_, err = codec.Decode(encoded, cursor.PurposeStatusPage)
	require.ErrorIs(t, err, cursor.ErrMalformed)
}

// Test_Codec_Decode_TruncatedIsMalformed verifies that a token shorter than
// the fixed envelope plus its tag is rejected.
func Test_Codec_Decode_TruncatedIsMalformed(t *testing.T) {
	codec := newCodec(t)
	scope := []byte("scope")

	encoded, err := codec.Encode(cursor.Token{
		Purpose: cursor.PurposeStatusPage,
		Scope:   scope,
	})
	require.NoError(t, err)

	_, err = codec.Decode(encoded[:len(encoded)-1], cursor.PurposeStatusPage)
	require.ErrorIs(t, err, cursor.ErrMalformed)
}

// Test_Codec_Decode_ForeignSecretIsMalformed verifies that a token signed by
// another instance is not accepted.
func Test_Codec_Decode_ForeignSecretIsMalformed(t *testing.T) {
	foreign, err := cursor.NewCodec(
		[]byte("fedcba9876543210fedcba9876543210"),
	)
	require.NoError(t, err)

	encoded, err := foreign.Encode(cursor.Token{
		Purpose: cursor.PurposeStatusPage,
	})
	require.NoError(t, err)

	_, err = newCodec(t).Decode(encoded, cursor.PurposeStatusPage)
	require.ErrorIs(t, err, cursor.ErrMalformed)
}

// Test_Codec_Decode_OtherPurposeIsRejected verifies that a token issued for
// one RPC family does not continue another.
func Test_Codec_Decode_OtherPurposeIsRejected(t *testing.T) {
	codec := newCodec(t)

	encoded, err := codec.Encode(cursor.Token{
		Purpose: cursor.PurposeSessionTraversal,
	})
	require.NoError(t, err)

	_, err = codec.Decode(encoded, cursor.PurposeStatusPage)
	require.ErrorIs(t, err, cursor.ErrPurpose)
}

// Test_Codec_Decode_ReturnsIssuedScope verifies that decoding reports the
// scope the token was issued for, leaving the stale-or-current decision to the
// publisher.
func Test_Codec_Decode_ReturnsIssuedScope(t *testing.T) {
	codec := newCodec(t)

	encoded, err := codec.Encode(cursor.Token{
		Purpose: cursor.PurposeNameMembership,
		Scope:   []byte("revision-1"),
	})
	require.NoError(t, err)

	decoded, err := codec.Decode(encoded, cursor.PurposeNameMembership)
	require.NoError(t, err)
	require.Equal(t, []byte("revision-1"), decoded.Scope)
}

// Test_Codec_Encode_OverBudgetIsRejected verifies that a scope which cannot
// fit the published cursor budget is refused rather than truncated.
func Test_Codec_Encode_OverBudgetIsRejected(t *testing.T) {
	codec := newCodec(t)

	_, err := codec.Encode(cursor.Token{
		Purpose: cursor.PurposeStatusPage,
		Scope:   make([]byte, cursor.MaxLength),
	})
	require.ErrorContains(t, err, "budget")
}

// Test_Codec_Encode_UnknownPurposeIsRejected verifies that the signer cannot
// issue a token for a purpose outside the published domain.
func Test_Codec_Encode_UnknownPurposeIsRejected(t *testing.T) {
	_, err := newCodec(t).Encode(cursor.Token{Purpose: cursor.Purpose(255)})
	require.ErrorIs(t, err, cursor.ErrPurpose)
}

// Test_NewCodec_ShortSecretIsRejected verifies the instance secret bound.
func Test_NewCodec_ShortSecretIsRejected(t *testing.T) {
	_, err := cursor.NewCodec([]byte("short"))
	require.ErrorContains(t, err, "secret")
}

// Test_Codec_Decode_ShortSignedBodyIsMalformed verifies that a token whose
// signature verifies over a body too short for the version 1 layout is
// reported as malformed instead of panicking on the fixed-part reads.
func Test_Codec_Decode_ShortSignedBodyIsMalformed(t *testing.T) {
	// 11 is one byte below the twelve-byte fixed part of version 1.
	for _, length := range []int{1, 2, 3, 11} {
		body := make([]byte, length)
		body[0] = 1

		mac := hmac.New(sha256.New, testSecret)
		mac.Write(body)
		token := append(body, mac.Sum(nil)...)

		_, err := newCodec(t).Decode(token, cursor.PurposeStatusPage)
		require.ErrorIs(t, err, cursor.ErrMalformed, "body length %d", length)
	}
}

// Test_Codec_Decode_UnknownVersionIsMalformed verifies that a token signed by
// this authority with an encoding version this codec does not implement is
// reported as malformed, not as a stale continuation: without the version's
// layout the codec cannot establish the structural validity that the Aborted
// class requires.
func Test_Codec_Decode_UnknownVersionIsMalformed(t *testing.T) {
	const nextFormatVersion = 2

	body := make([]byte, 12)
	body[0] = nextFormatVersion
	body[1] = byte(cursor.PurposeStatusPage)

	mac := hmac.New(sha256.New, testSecret)
	mac.Write(body)
	token := append(body, mac.Sum(nil)...)

	_, err := newCodec(t).Decode(token, cursor.PurposeStatusPage)
	require.ErrorIs(t, err, cursor.ErrMalformed)
	require.NotErrorIs(t, err, cursor.ErrPurpose)
}

// Test_Codec_Decode_SignedUnknownPurposeIsRejected verifies that a valid
// signature cannot admit an undeclared purpose from the token body.
func Test_Codec_Decode_SignedUnknownPurposeIsRejected(t *testing.T) {
	body := make([]byte, 12)
	body[0] = 1
	body[1] = 255

	mac := hmac.New(sha256.New, testSecret)
	mac.Write(body)
	token := append(body, mac.Sum(nil)...)

	_, err := newCodec(t).Decode(token, cursor.PurposeStatusPage)
	require.ErrorIs(t, err, cursor.ErrPurpose)
}

// Test_Codec_Decode_OversizedIsMalformed verifies that a token above the
// budget is rejected before verification.
func Test_Codec_Decode_OversizedIsMalformed(t *testing.T) {
	codec := newCodec(t)

	_, err := codec.Decode(
		make([]byte, cursor.MaxLength+1),
		cursor.PurposeStatusPage,
	)
	require.True(t, errors.Is(err, cursor.ErrMalformed))
}
