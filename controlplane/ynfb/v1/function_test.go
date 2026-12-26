package ynfb_test

import (
	"bytes"
	"fmt"
	"math"
	"strings"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// Test_Function_Validate verifies that chain weights obey a shared budget
// without changing the supplied definition.
func Test_Function_Validate(t *testing.T) {
	for _, tc := range []struct {
		name     string
		function *ynfb.FunctionT
		message  string
	}{
		{name: "empty chain list", function: functionWithWeights()},
		{name: "disabled chain", function: functionWithWeights(0)},
		{name: "individual limit", function: functionWithWeights(65535)},
		{name: "sum at limit", function: functionWithWeights(0, 65534, 1)},
		{
			name: "individual above limit", function: functionWithWeights(65536),
			message: "chains[0]: weight 65536 must be in range 0..65535",
		},
		{
			name: "sum above limit", function: functionWithWeights(65535, 1),
			message: "chains weight sum 65536 must be in range 0..65535",
		},
		{
			name: "overflowing sum", function: functionWithWeights(1, math.MaxUint64),
			message: "chains[1]: weight 18446744073709551615 must be in range 0..65535",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			function := ynfb.NewFunctionUpdate(tc.function).Function(nil)
			before := bytes.Clone(function.Table().Bytes)
			err := function.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
			require.Equal(t, before, function.Table().Bytes)
		})
	}
}

// Test_GetFunctionRequest_Validate verifies that a function identifier and
// its name are required before a state lookup.
func Test_GetFunctionRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *ynfb.GetFunctionRequestT
		message string
	}{
		{name: "nil request", request: nil, message: "id is required"},
		{name: "missing id", request: &ynfb.GetFunctionRequestT{}, message: "id is required"},
		{
			name:    "missing id name",
			request: &ynfb.GetFunctionRequestT{Id: &commonfb.FunctionIdT{}},
			message: "id: name is required",
		},
		{
			name:    "named id",
			request: &ynfb.GetFunctionRequestT{Id: &commonfb.FunctionIdT{Name: "function0"}},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var request *ynfb.GetFunctionRequest
			if tc.request != nil {
				builder := flatbuffers.NewBuilder(128)
				builder.Finish(tc.request.Pack(builder))
				request = ynfb.GetRootAsGetFunctionRequest(builder.FinishedBytes(), 0)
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

// Test_UpdateFunctionRequest_Validate verifies that update delegates function
// errors with the function field path.
func Test_UpdateFunctionRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *ynfb.UpdateFunctionRequestT
		message string
	}{
		{name: "nil request", request: nil, message: "function is required"},
		{name: "missing function", request: &ynfb.UpdateFunctionRequestT{}, message: "function is required"},
		{
			name:    "missing function id",
			request: &ynfb.UpdateFunctionRequestT{Function: &ynfb.FunctionT{}},
			message: "function: id is required",
		},
		{
			name: "missing function id name",
			request: &ynfb.UpdateFunctionRequestT{Function: &ynfb.FunctionT{
				Id: &commonfb.FunctionIdT{},
			}},
			message: "function: id: name is required",
		},
		{
			name: "missing chain",
			request: &ynfb.UpdateFunctionRequestT{Function: &ynfb.FunctionT{
				Id:     &commonfb.FunctionIdT{Name: "function0"},
				Chains: []*ynfb.FunctionChainT{{}},
			}},
			message: "function: chains[0]: chain is required",
		},
		{
			name: "invalid UTF-8 in the function id",
			request: &ynfb.UpdateFunctionRequestT{Function: &ynfb.FunctionT{
				Id: &commonfb.FunctionIdT{Name: "\xff"},
			}},
			message: "function: id: name must be valid UTF-8",
		},
		{
			name: "function id at the buffer size",
			request: &ynfb.UpdateFunctionRequestT{Function: &ynfb.FunctionT{
				Id: &commonfb.FunctionIdT{Name: strings.Repeat("f", commonfb.MaxFunctionNameLen)},
			}},
			message: "function: id: name must be shorter than 80 bytes",
		},
		{
			name: "empty module identifier",
			request: &ynfb.UpdateFunctionRequestT{Function: &ynfb.FunctionT{
				Id: &commonfb.FunctionIdT{Name: "function0"},
				Chains: []*ynfb.FunctionChainT{{
					Chain: &ynfb.ChainT{Name: "chain0", Modules: []*commonfb.ModuleIdT{{}}},
				}},
			}},
			message: "function: chains[0]: chain: modules[0]: type is required",
		},
		{
			name: "module name with NUL",
			request: &ynfb.UpdateFunctionRequestT{Function: &ynfb.FunctionT{
				Id: &commonfb.FunctionIdT{Name: "function0"},
				Chains: []*ynfb.FunctionChainT{{
					Chain: &ynfb.ChainT{Name: "chain0", Modules: []*commonfb.ModuleIdT{{Type: "forward", Name: "fwd0\x00fwd1"}}},
				}},
			}},
			message: "function: chains[0]: chain: modules[0]: name must not contain NUL",
		},
		{
			name: "invalid chain weight",
			request: &ynfb.UpdateFunctionRequestT{Function: &ynfb.FunctionT{
				Id:     &commonfb.FunctionIdT{Name: "function0"},
				Chains: []*ynfb.FunctionChainT{{Weight: 65536, Chain: &ynfb.ChainT{Name: "chain0"}}},
			}},
			message: "function: chains[0]: weight 65536 must be in range 0..65535",
		},
		{
			name:    "valid function",
			request: &ynfb.UpdateFunctionRequestT{Function: functionWithWeights(1)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var request *ynfb.UpdateFunctionRequest
			if tc.request != nil {
				builder := flatbuffers.NewBuilder(128)
				builder.Finish(tc.request.Pack(builder))
				request = ynfb.GetRootAsUpdateFunctionRequest(builder.FinishedBytes(), 0)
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

// Test_DeleteFunctionRequest_Validate verifies that deletion uses the same
// identifier and name rules as get.
func Test_DeleteFunctionRequest_Validate(t *testing.T) {
	cases := []struct {
		name    string
		request *ynfb.DeleteFunctionRequestT
		message string
	}{
		{name: "nil request", request: nil, message: "id is required"},
		{name: "missing id", request: &ynfb.DeleteFunctionRequestT{}, message: "id is required"},
		{
			name:    "missing id name",
			request: &ynfb.DeleteFunctionRequestT{Id: &commonfb.FunctionIdT{}},
			message: "id: name is required",
		},
		{
			name:    "named id",
			request: &ynfb.DeleteFunctionRequestT{Id: &commonfb.FunctionIdT{Name: "function0"}},
		},
		{
			name:    "id name with NUL",
			request: &ynfb.DeleteFunctionRequestT{Id: &commonfb.FunctionIdT{Name: "foo\x00bar"}},
			message: "id: name must not contain NUL",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var request *ynfb.DeleteFunctionRequest
			if tc.request != nil {
				builder := flatbuffers.NewBuilder(128)
				builder.Finish(tc.request.Pack(builder))
				request = ynfb.GetRootAsDeleteFunctionRequest(builder.FinishedBytes(), 0)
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

// functionWithWeights creates a named function whose chains have no modules.
func functionWithWeights(weights ...uint64) *ynfb.FunctionT {
	function := &ynfb.FunctionT{Id: &commonfb.FunctionIdT{Name: "f"}}
	for idx, weight := range weights {
		function.Chains = append(function.Chains, &ynfb.FunctionChainT{
			Chain: &ynfb.ChainT{Name: fmt.Sprintf("c%d", idx)}, Weight: weight,
		})
	}
	return function
}

// Test_Function_EqualIgnoringModules verifies that
// comparison ignores exact type matches and preserves both definitions.
func Test_Function_EqualIgnoringModules(t *testing.T) {
	function := &ynfb.FunctionT{
		Id: &commonfb.FunctionIdT{Name: "fn"},
		Chains: []*ynfb.FunctionChainT{
			{
				Chain: &ynfb.ChainT{
					Name: "default",
					Modules: []*commonfb.ModuleIdT{
						{Type: "pdump", Name: "pd0"},
						{Type: "forward", Name: "fwd0"},
						{Type: "pdumpx", Name: "pdx0"},
					},
				},
				Weight: 3,
			},
			{
				Chain:  &ynfb.ChainT{Name: "tap", Modules: []*commonfb.ModuleIdT{{Type: "pdump", Name: "pd1"}}},
				Weight: 1,
			},
			{Weight: 1},
		},
	}
	original := ynfb.NewFunctionUpdate(function).Function(nil)
	before := bytes.Clone(original.Table().Bytes)
	filtered := ynfb.NewFunctionUpdate(&ynfb.FunctionT{
		Id: &commonfb.FunctionIdT{Name: "fn"},
		Chains: []*ynfb.FunctionChainT{
			{
				Chain: &ynfb.ChainT{
					Name: "default",
					Modules: []*commonfb.ModuleIdT{
						{Type: "forward", Name: "fwd0"},
						{Type: "pdumpx", Name: "pdx0"},
					},
				},
				Weight: 3,
			},
			{Chain: &ynfb.ChainT{Name: "tap"}, Weight: 1},
			{Weight: 1},
		},
	}).Function(nil)
	require.False(t, original.Equal(filtered))
	require.True(t, original.EqualIgnoringModules(filtered, "pdump"))
	require.True(t, filtered.EqualIgnoringModules(original, "pdump"))
	require.Equal(t, before, original.Table().Bytes)
}
