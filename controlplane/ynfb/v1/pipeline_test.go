package ynfb_test

import (
	"strings"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// Test_PipelineRequests_ValidateID verifies that lookup, deletion and update
// distinguish a missing identifier from an empty or malformed name.
func Test_PipelineRequests_ValidateID(t *testing.T) {
	cases := []struct {
		name    string
		id      *commonfb.PipelineIdT
		message string
	}{
		{name: "missing id", message: "id is required"},
		{name: "empty name", id: &commonfb.PipelineIdT{}, message: "id.name is required"},
		{name: "named id", id: &commonfb.PipelineIdT{Name: "pipeline0"}},
		{
			name:    "name with NUL",
			id:      &commonfb.PipelineIdT{Name: "pipeline0\x00other"},
			message: "id.name must not contain NUL",
		},
		{
			name:    "invalid UTF-8",
			id:      &commonfb.PipelineIdT{Name: "\xff"},
			message: "id.name must be valid UTF-8",
		},
		{
			name:    "name occupies the whole buffer",
			id:      &commonfb.PipelineIdT{Name: strings.Repeat("a", commonfb.MaxPipelineNameLen)},
			message: "id.name must be shorter than 80 bytes",
		},
		{
			name: "longest name",
			id:   &commonfb.PipelineIdT{Name: strings.Repeat("a", commonfb.MaxPipelineNameLen-1)},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(128)
			builder.Finish((&ynfb.GetPipelineRequestT{Id: tc.id}).Pack(builder))
			getErr := ynfb.GetRootAsGetPipelineRequest(builder.FinishedBytes(), 0).Validate()
			builder.Reset()
			builder.Finish((&ynfb.DeletePipelineRequestT{Id: tc.id}).Pack(builder))
			deleteErr := ynfb.GetRootAsDeletePipelineRequest(builder.FinishedBytes(), 0).Validate()
			builder.Reset()
			request := ynfb.UpdatePipelineRequestT{Pipeline: &ynfb.PipelineT{Id: tc.id}}
			builder.Finish(request.Pack(builder))
			updateErr := ynfb.GetRootAsUpdatePipelineRequest(builder.FinishedBytes(), 0).Validate()
			if tc.message == "" {
				require.NoError(t, getErr)
				require.NoError(t, deleteErr)
				require.NoError(t, updateErr)
			} else {
				require.EqualError(t, getErr, tc.message)
				require.EqualError(t, deleteErr, tc.message)
				require.EqualError(t, updateErr, "pipeline: "+tc.message)
			}
		})
	}
}

// Test_UpdatePipelineRequest_Validate verifies that references are validated
// in order and the error identifies the offending function.
func Test_UpdatePipelineRequest_Validate(t *testing.T) {
	id := &commonfb.PipelineIdT{Name: "main"}
	cases := []struct {
		name     string
		pipeline *ynfb.PipelineT
		message  string
	}{
		{name: "missing pipeline", message: "pipeline is required"},
		{name: "empty path", pipeline: &ynfb.PipelineT{Id: id}},
		{
			name:     "missing function name",
			pipeline: &ynfb.PipelineT{Id: id, Functions: []*commonfb.FunctionIdT{{Name: "first"}, {}}},
			message:  "pipeline: functions[1]: name is required",
		},
		{
			name:     "function contains NUL",
			pipeline: &ynfb.PipelineT{Id: id, Functions: []*commonfb.FunctionIdT{{Name: "a\x00b"}}},
			message:  "pipeline: functions[0]: name must not contain NUL",
		},
		{
			name:     "function name occupies the whole buffer",
			pipeline: &ynfb.PipelineT{Id: id, Functions: []*commonfb.FunctionIdT{{Name: strings.Repeat("f", commonfb.MaxFunctionNameLen)}}},
			message:  "pipeline: functions[0]: name must be shorter than 80 bytes",
		},
		{
			name:     "repeated function",
			pipeline: &ynfb.PipelineT{Id: id, Functions: []*commonfb.FunctionIdT{{Name: "first"}, {Name: "first"}}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(128)
			builder.Finish((&ynfb.UpdatePipelineRequestT{Pipeline: tc.pipeline}).Pack(builder))
			err := ynfb.GetRootAsUpdatePipelineRequest(builder.FinishedBytes(), 0).Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.EqualError(t, err, tc.message)
			}
		})
	}
}

// Test_Pipeline_Equal verifies that repeated references and their order
// survive comparison even when an empty vector is omitted.
func Test_Pipeline_Equal(t *testing.T) {
	pipeline := func(name string, functions ...string) *ynfb.Pipeline {
		builder := flatbuffers.NewBuilder(128)
		builder.Finish(ynfb.PackPipeline(builder, name, functions))
		return ynfb.GetRootAsPipeline(builder.FinishedBytes(), 0)
	}
	first := pipeline("main", "a", "b", "a")
	require.True(t, first.Equal(pipeline("main", "a", "b", "a")))
	require.False(t, first.Equal(pipeline("other", "a", "b", "a")))
	require.False(t, first.Equal(pipeline("main", "a", "b")))
	require.False(t, first.Equal(pipeline("main", "a", "a", "b")))
	builder := flatbuffers.NewBuilder(64)
	builder.Finish((&ynfb.PipelineT{Id: &commonfb.PipelineIdT{Name: "main"}}).Pack(builder))
	require.True(t, pipeline("main").Equal(ynfb.GetRootAsPipeline(builder.FinishedBytes(), 0)))
}
