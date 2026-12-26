// Package snaptest builds Inspect fixtures for the snapshot and replay tools.
package snaptest

import (
	"context"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"

	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

// Inspect returns the wire image of a local inspection.
func Inspect(response *ynfb.InspectResponseT) []byte {
	builder := flatbuffers.NewBuilder(256)
	builder.Finish(response.Pack(builder))
	return builder.FinishedBytes()
}

// Instance returns a view into a complete local inspection.
func Instance(info *ynfb.InstanceInfoT) *ynfb.InstanceInfo {
	data := Inspect(&ynfb.InspectResponseT{InstanceInfo: info})
	return ynfb.GetRootAsInspectResponse(data, 0).InstanceInfo(nil)
}

// CaptureInstance writes the registry that a snapshot needs before loading.
func CaptureInstance(t *testing.T, writer *yanetsnap.Writer, response *ynfb.InspectResponseT) {
	t.Helper()
	entry := yanetsnap.Entry{
		Kind: yanetsnap.KindInstance, Path: "instance.fb",
		Service: ynfb.InspectService_ServiceDesc.ServiceName, Method: "Inspect",
	}
	require.NoError(t, writer.ReadFlatBuffer(t.Context(), entry, func(ctx context.Context) ([]byte, error) {
		return Inspect(response), nil
	}))
}
