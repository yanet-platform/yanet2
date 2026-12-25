package dynamic_test

import (
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/dynamic"
	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/reflection"
	"github.com/yanet-platform/yanet2/common/go/xflatbuffers/testdata/messages"
)

// Test_Parse_InvalidSchema verifies that broken schema bytes and invalid
// object references are rejected before method resolution.
func Test_Parse_InvalidSchema(t *testing.T) {
	data := []byte(messages.Probe_BinarySchema)
	for _, length := range []int{0, 7, 8, len(data) / 2} {
		_, err := dynamic.Parse(data[:length])
		require.Error(t, err)
	}
	root := reflection.GetRootAsSchema(data, 0)
	var request reflection.Object
	var field reflection.Field
	require.True(t, root.ObjectsByKey(&request, "messages.v1.Request"))
	require.True(t, request.FieldsByKey(&field, "root"))
	require.True(t, field.Type(nil).MutateIndex(int32(root.ObjectsLength())))
	_, err := dynamic.Parse(data)
	require.ErrorContains(t, err, "invalid object index")
}

// Test_Schema_Lookup verifies that only unary calls resolve and that the
// dynamic decoder checks nested reply fields against the declared type.
func Test_Schema_Lookup(t *testing.T) {
	schema, err := dynamic.Parse([]byte(messages.Probe_BinarySchema))
	require.NoError(t, err)
	for _, path := range []string{
		messages.Probe_Watch_FullMethodName, messages.Probe_Write_FullMethodName,
		messages.Probe_Exchange_FullMethodName, "messages.v1.Probe/Missing", "invalid",
	} {
		_, err := schema.Lookup(path)
		require.Error(t, err, path)
	}
	absent, err := schema.Lookup("unknown.Service/Lookup")
	require.NoError(t, err)
	require.Nil(t, absent)
	method, err := schema.Lookup("messages.v1.Probe/Lookup")
	require.NoError(t, err)
	require.NotNil(t, method)
	builder := flatbuffers.NewBuilder(0)
	messages.CounterStart(builder)
	messages.CounterAddValue(builder, 42)
	counter := messages.CounterEnd(builder)
	messages.ResponseStart(builder)
	messages.ResponseAddResultType(builder, messages.ProbeResultCounter)
	messages.ResponseAddResult(builder, counter)
	builder.Finish(messages.ResponseEnd(builder))
	data := builder.FinishedBytes()
	require.True(t, method.InitFlatBuffer(data))
	require.True(t, messages.GetRootAsResponse(data, 0).MutateResultType(255))
	require.False(t, method.InitFlatBuffer(data))
}
