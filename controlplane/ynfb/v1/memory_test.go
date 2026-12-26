package ynfb_test

import (
	"math"
	"strings"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// Test_ExtendAgentRequest_Validate verifies that names fit the C buffer
// without NUL and extension sizes are positive and safe to round up.
func Test_ExtendAgentRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *ynfb.ExtendAgentRequestT
		message string
	}{
		{name: "nil request", request: nil, message: "agent is required"},
		{name: "missing agent", request: &ynfb.ExtendAgentRequestT{Size: 1}, message: "agent is required"},
		{
			name:    "invalid UTF-8 in the agent name",
			request: &ynfb.ExtendAgentRequestT{Agent: "route\xff", Size: 1},
			message: "agent must be valid UTF-8",
		},
		{
			name:    "agent with NUL",
			request: &ynfb.ExtendAgentRequestT{Agent: "agent0\x00other", Size: 1},
			message: "agent must not contain NUL",
		},
		{
			name:    "agent of the buffer size",
			request: &ynfb.ExtendAgentRequestT{Agent: strings.Repeat("a", ynfb.MaxAgentNameLen), Size: 1},
			message: "agent must be shorter than 80 bytes",
		},
		{
			name:    "longest agent",
			request: &ynfb.ExtendAgentRequestT{Agent: strings.Repeat("a", ynfb.MaxAgentNameLen-1), Size: 1},
		},
		{name: "zero size", request: &ynfb.ExtendAgentRequestT{Agent: "agent0"}, message: "size must be positive"},
		{
			name:    "largest safely rounded size",
			request: &ynfb.ExtendAgentRequestT{Agent: "route", Size: ynfb.MaxAgentExtensionSize},
		},
		{
			name:    "size overflows once rounded up",
			request: &ynfb.ExtendAgentRequestT{Agent: "route", Size: math.MaxUint64},
			message: "size 18446744073709551615 must be in range 1..18446744073709551608",
		},
		{name: "positive size", request: &ynfb.ExtendAgentRequestT{Agent: "agent0", Size: 1}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var request *ynfb.ExtendAgentRequest
			if tc.request != nil {
				builder := flatbuffers.NewBuilder(128)
				builder.Finish(tc.request.Pack(builder))
				request = ynfb.GetRootAsExtendAgentRequest(builder.FinishedBytes(), 0)
			}
			err := request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}
