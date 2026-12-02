package l3b

import (
	"encoding/binary"
	"errors"
	"fmt"

	l3bpb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// CanonicalUpdateRealServerState returns the canonical bytes of the normalized
// O09 request.
//
// This is the value the operation manifest's normalized_request_digest is
// computed over. It is produced from the request the caller actually holds and
// already validated, never taken from a client or from an earlier digest: a
// digest supplied by the caller would prove nothing about this request.
//
// The encoding is the proto3 wire format this build knows, fields in ascending
// order and repeated targets in their authored order. Validation does not sort
// them and neither does this function, so the bytes describe the request as it
// was accepted.
func CanonicalUpdateRealServerState(
	request *l3bpb.UpdateRealServerStateRequest,
) ([]byte, error) {
	if request == nil {
		return nil, errors.New("update_real_server_state request is required")
	}
	// The order is the one the shared validator already uses: the name and the
	// targets are checked before the token, so the stricter token rule below
	// never reports itself in front of a refusal that comes earlier.
	targets := request.GetTargets()
	if len(targets) == 0 {
		return nil, errors.New("targets must not be empty")
	}
	token := request.GetExpectedToken()
	// Design 3.1: the mutation token is the management epoch followed by one
	// nonzero immutable identity, each 8 bytes big-endian, so the exact length is
	// 16. The shared validator only bounds the length, so this producer rule is
	// applied here, after the checks that precede the token.
	if len(token) != 16 {
		return nil, fmt.Errorf(
			"expected_token must be exactly 16 bytes, got %d", len(token),
		)
	}
	if binary.BigEndian.Uint64(token[8:16]) == 0 {
		return nil, errors.New("expected_token names a zero identity")
	}

	canonical := make([]byte, 0, 64+32*len(targets))
	canonical = appendCanonicalBytes(canonical, 17, []byte(request.GetName()))
	canonical = appendCanonicalBytes(canonical, 18, token)
	for _, target := range targets {
		if target == nil {
			return nil, errors.New("target is required")
		}
		body, err := canonicalSetState(target)
		if err != nil {
			return nil, err
		}
		canonical = appendCanonicalBytes(canonical, 19, body)
	}

	return canonical, nil
}

// canonicalSetState encodes one target in the same wire form.
func canonicalSetState(target *l3bpb.SetState) ([]byte, error) {
	real := target.GetReal()
	if real == nil {
		return nil, errors.New("real is required")
	}
	key := real.GetKey()
	if key == nil {
		return nil, errors.New("real key is required")
	}
	keyBody := appendCanonicalBytes(nil, 1, key.GetDestinationAddress())
	if key.Port != nil {
		keyBody = appendCanonicalVarint(keyBody, 2, uint64(key.GetPort()))
	}
	realBody := appendCanonicalBytes(nil, 1, keyBody)
	realBody = appendCanonicalBytes(realBody, 2, real.GetIncarnation())
	body := appendCanonicalBytes(nil, 1, realBody)
	// enabled is optional: an absent value is not the default value, and a
	// present false is encoded.
	if target.Enabled != nil {
		value := uint64(0)
		if target.GetEnabled() {
			value = 1
		}
		body = appendCanonicalVarint(body, 2, value)
	}

	return body, nil
}

func appendCanonicalBytes(buffer []byte, field uint64, payload []byte) []byte {
	buffer = appendCanonicalVarintTag(buffer, field, 2)
	buffer = binary.AppendUvarint(buffer, uint64(len(payload)))

	return append(buffer, payload...)
}

func appendCanonicalVarint(buffer []byte, field, value uint64) []byte {
	buffer = appendCanonicalVarintTag(buffer, field, 0)

	return binary.AppendUvarint(buffer, value)
}

func appendCanonicalVarintTag(buffer []byte, field, wire uint64) []byte {
	return binary.AppendUvarint(buffer, field<<3|wire)
}
