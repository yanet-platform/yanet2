package snaptest

import (
	flatbuffers "github.com/google/flatbuffers/go"

	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// Pipeline returns the complete read response a snapshot stores for replay.
func Pipeline(name string, functions ...string) []byte {
	builder := flatbuffers.NewBuilder(128)
	pipeline := ynfb.PackPipeline(builder, name, functions)
	ynfb.GetPipelineResponseStart(builder)
	ynfb.GetPipelineResponseAddPipeline(builder, pipeline)
	builder.Finish(ynfb.GetPipelineResponseEnd(builder))
	return builder.FinishedBytes()
}
