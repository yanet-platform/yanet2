// Package cursor encodes and decodes the opaque continuation tokens of the
// l3b v2 read RPCs.
//
// A token binds its purpose and the exact scope the reply was produced from,
// so a continuation cannot be replayed against another object, revision or
// purpose. The token is an integrity binding, not an access right: the caller
// still passes the full access check, and a token carries no reference into
// server state between RPCs.
//
// Ownership: the signing key belongs to the publisher, which supplies it from
// its protected attach context. The package keeps no store of its own, reads no
// configuration, keeps no fallback key and never generates one; all it holds is
// an in-memory copy of the secret it was given, for as long as the codec lives.
// Rotation stays a publisher decision, made by constructing a new codec.
//
// The caller passes the purpose; the token carries its own scope. The publisher
// decides whether that scope is still the current one from its protected
// state, because a scope re-derived at decode time is not the same
// continuation context and would relabel a valid continuation as foreign.
//
// Error classes stay separate because the RPC layer classifies them
// differently: a malformed, unsigned or wrong-purpose token is
// InvalidArgument; a proven signature whose owner, instance, epoch or revision
// is no longer current is Aborted and is decided by the publisher, not here; an
// unavailable authority is neither, and the caller reports Unavailable without
// decoding.
//
// An encoding version this codec does not implement is malformed here, not a
// stale continuation: a token is Aborted for its version only when it is
// structurally as well as integrity-valid, and this codec cannot establish the
// structure of a layout it does not implement. The signature shows the token
// came from this authority; it does not show which fields it carries, so
// claiming the continuation is merely out of date would assert a structure
// nobody has read. Only one version exists today, and the branch is exercised
// by a synthetic token rather than by a real predecessor.
package cursor

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
)

// MaxLength is the published cursor budget.
const MaxLength = 1024

// formatVersion is the only accepted encoding version.
const formatVersion byte = 1

// tagLength is the HMAC-SHA256 tag length.
const tagLength = 32

// fixedLength covers the version, the purpose, the scope length and the
// position.
const fixedLength = 1 + 1 + 2 + 8

// MinSecretLength is the shortest instance secret accepted by the codec.
const MinSecretLength = 32

// ErrMalformed reports a token that was not produced by this codec, or was
// changed after encoding; the RPC layer answers InvalidArgument.
var ErrMalformed = errors.New("malformed cursor")

// ErrPurpose reports a valid token presented to another purpose; the RPC layer
// answers InvalidArgument.
var ErrPurpose = errors.New("cursor purpose mismatch")

// Purpose names the RPC family a token was issued for.
type Purpose uint8

// The purposes separate continuations that share an object.
const (
	PurposeNameMembership Purpose = iota + 1
	PurposeConfigurationExport
	PurposeSessionTraversal
	PurposeStatusPage
)

// Token is one decoded continuation.
type Token struct {
	Purpose  Purpose
	Scope    []byte
	Position uint64
}

// Codec signs and verifies tokens with one instance secret.
type Codec struct {
	secret []byte
}

// NewCodec returns a codec bound to the instance secret.
func NewCodec(secret []byte) (*Codec, error) {
	if len(secret) < MinSecretLength {
		return nil, fmt.Errorf(
			"secret must be at least %d bytes",
			MinSecretLength,
		)
	}
	copied := make([]byte, len(secret))
	copy(copied, secret)
	return &Codec{secret: copied}, nil
}

// Encode returns the signed token for the continuation.
func (m *Codec) Encode(token Token) ([]byte, error) {
	if !token.Purpose.Valid() {
		return nil, ErrPurpose
	}
	if len(token.Scope) > 0xffff {
		return nil, errors.New("scope is too long")
	}
	if fixedLength+len(token.Scope)+tagLength > MaxLength {
		return nil, errors.New("cursor exceeds its budget")
	}

	raw := make([]byte, fixedLength+len(token.Scope))
	raw[0] = formatVersion
	raw[1] = byte(token.Purpose)
	binary.BigEndian.PutUint16(raw[2:4], uint16(len(token.Scope)))
	copy(raw[4:], token.Scope)
	binary.BigEndian.PutUint64(
		raw[4+len(token.Scope):],
		token.Position,
	)
	return m.sign(raw), nil
}

// Decode verifies the token envelope and returns the continuation it carries.
//
// An empty token starts a listing and is reported as such, not as an error.
// The returned scope is the one the token was issued for; whether it is still
// current is the publisher's decision.
func (m *Codec) Decode(raw []byte, purpose Purpose) (Token, error) {
	if !purpose.Valid() {
		return Token{}, ErrPurpose
	}
	if len(raw) == 0 {
		return Token{Purpose: purpose}, nil
	}
	// Only the tag size is known before the version is read, so the version 1
	// layout is checked after the signature and the version byte.
	if len(raw) > MaxLength || len(raw) <= tagLength {
		return Token{}, ErrMalformed
	}

	body := raw[:len(raw)-tagLength]
	expected := m.sign(body)
	if !hmac.Equal(expected, raw) {
		return Token{}, ErrMalformed
	}
	if body[0] != formatVersion {
		// The version is not this codec's, so its layout cannot be checked;
		// only a layout this codec can validate can be called stale.
		return Token{}, ErrMalformed
	}
	// The version 1 layout has a fixed part, so a body shorter than it cannot
	// be parsed even though its signature verified.
	if len(body) < fixedLength {
		return Token{}, ErrMalformed
	}

	scopeLength := int(binary.BigEndian.Uint16(body[2:4]))
	if fixedLength+scopeLength != len(body) {
		return Token{}, ErrMalformed
	}
	token := Token{
		Purpose:  Purpose(body[1]),
		Scope:    body[4 : 4+scopeLength],
		Position: binary.BigEndian.Uint64(body[4+scopeLength:]),
	}
	if !token.Purpose.Valid() || token.Purpose != purpose {
		return Token{}, ErrPurpose
	}
	return token, nil
}

func (m Purpose) Valid() bool {
	switch m {
	case PurposeNameMembership,
		PurposeConfigurationExport,
		PurposeSessionTraversal,
		PurposeStatusPage:
		return true
	default:
		return false
	}
}

// sign returns the encoded body followed by its tag.
func (m *Codec) sign(body []byte) []byte {
	mac := hmac.New(sha256.New, m.secret)
	mac.Write(body)

	signed := make([]byte, 0, len(body)+tagLength)
	signed = append(signed, body...)
	return append(signed, mac.Sum(nil)...)
}
