package pdumpfb_test

import (
	"fmt"
	"strings"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	pdumpfb "github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpfb/v1"
	ringfb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringfb/v1"
)

// Test_ShowConfigRequest_Validate verifies that an empty or nil request is
// rejected while a named request passes.
func Test_ShowConfigRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *pdumpfb.ShowConfigRequest
		message string
	}{
		{name: "empty name", request: fbtest.Receive(pdumpfb.NewShowConfigRequest("")), message: "name is required"},
		{name: "name set", request: fbtest.Receive(pdumpfb.NewShowConfigRequest("pdump0"))},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_SetConfigRequest_Validate verifies that the rules for the config fields
// a request carries report their exact field and rule text.
func Test_SetConfigRequest_Validate(t *testing.T) {
	builder := flatbuffers.NewBuilder(64)
	builder.Finish((&pdumpfb.SetConfigRequestT{Name: "pdump0"}).Pack(builder))
	missing := fbtest.Receive(xgrpc.TakeFlatBuffer[pdumpfb.SetConfigRequest](builder))
	request := func(patch pdumpfb.Patch) *pdumpfb.SetConfigRequest {
		return fbtest.Receive(pdumpfb.NewSetConfigRequest("pdump0", patch))
	}
	cases := []struct {
		name    string
		request *pdumpfb.SetConfigRequest
		message string
	}{
		{
			name:    "empty name",
			request: fbtest.Receive(pdumpfb.NewSetConfigRequest("", pdumpfb.Patch{})),
			message: "name is required",
		},
		{name: "nil request", request: nil, message: "name is required"},
		{
			name:    "missing config",
			request: missing,
			message: "config is required",
		},
		{
			name:    "config without fields",
			request: request(pdumpfb.Patch{}),
		},
		{
			name:    "absent snaplen is not checked",
			request: request(pdumpfb.Patch{Filter: []byte("tcp")}),
		},
		{
			name:    "zero mode is accepted",
			request: request(pdumpfb.Patch{Mode: new(uint32(0))}),
		},
		{
			name:    "maximum mode is accepted",
			request: request(pdumpfb.Patch{Mode: new(uint32(pdumpfb.MaxMode))}),
		},
		{
			name:    "mode above maximum",
			request: request(pdumpfb.Patch{Mode: new(uint32(pdumpfb.MaxMode + 1))}),
			message: "config: mode 4 must be in range 0..3",
		},
		{
			name:    "zero snaplen",
			request: request(pdumpfb.Patch{Snaplen: new(uint32(0))}),
			message: "config: snaplen must be greater than zero",
		},
		{
			name:    "positive snaplen",
			request: request(pdumpfb.Patch{Snaplen: new(uint32(1))}),
		},
		{
			name:    "ring_name is absent",
			request: request(pdumpfb.Patch{Snaplen: new(uint32(1))}),
		},
		{
			name:    "ring_name is empty",
			request: request(pdumpfb.Patch{RingName: []byte("")}),
			message: "config: ring_name is required",
		},
		{
			name:    "ring_name contains NUL",
			request: request(pdumpfb.Patch{RingName: []byte("ring\x00a")}),
			message: "config: ring_name must not contain NUL",
		},
		{
			name:    "ring_name is overlong",
			request: request(pdumpfb.Patch{RingName: []byte(strings.Repeat("r", ringfb.MaxRingNameLen))}),
			message: fmt.Sprintf("config: ring_name must be shorter than %d bytes", ringfb.MaxRingNameLen),
		},
		{
			name:    "ring_name at the longest accepted length",
			request: request(pdumpfb.Patch{RingName: []byte(strings.Repeat("r", ringfb.MaxRingNameLen-1))}),
		},
		{
			name:    "ring_name is valid",
			request: request(pdumpfb.Patch{RingName: []byte("ring0")}),
		},
		{
			name:    "filter contains NUL",
			request: request(pdumpfb.Patch{Filter: []byte("tcp\x00udp")}),
			message: "config: filter must not contain NUL",
		},
		{
			name:    "filter is not valid UTF-8",
			request: request(pdumpfb.Patch{Filter: []byte{0xff}}),
			message: "config: filter must be valid UTF-8",
		},
		{
			name:    "explicit zero disables the rate limit",
			request: request(pdumpfb.Patch{RatePPS: new(uint64(0))}),
		},
		{
			name:    "maximum rate is accepted",
			request: request(pdumpfb.Patch{RatePPS: new(uint64(pdumpfb.MaxRatePPS))}),
		},
		{
			name:    "rate above maximum is rejected",
			request: request(pdumpfb.Patch{RatePPS: new(uint64(pdumpfb.MaxRatePPS + 1))}),
			message: "config: rate_pps 1000001 must be in range 0..1000000",
		},
		{
			name:    "full uint64 rate is rejected",
			request: request(pdumpfb.Patch{RatePPS: new(^uint64(0))}),
			message: "config: rate_pps 18446744073709551615 must be in range 0..1000000",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_DeleteConfigRequest_Validate verifies that an empty or nil request is
// rejected while a named request passes.
func Test_DeleteConfigRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *pdumpfb.DeleteConfigRequest
		message string
	}{
		{name: "empty name", request: fbtest.Receive(pdumpfb.NewDeleteConfigRequest("")), message: "name is required"},
		{name: "name set", request: fbtest.Receive(pdumpfb.NewDeleteConfigRequest("pdump0"))},
		{name: "nil request", request: nil, message: "name is required"},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := tc.request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}
