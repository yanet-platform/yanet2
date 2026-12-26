package builtin

import (
	"context"
	"unicode/utf8"

	flatbuffers "github.com/google/flatbuffers/go"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// Pipeline is an in-process gRPC service for managing pipelines.
type Pipeline struct {
	instance *zone.Instance
	// options reach every update and delete the service runs.
	options []cpconfig.UpdateOption
	log     *zap.Logger
}

// PipelineOption configures the Pipeline constructor.
type PipelineOption func(*pipelineOptions)

type pipelineOptions struct {
	Deliver cpconfig.Deliver
	Log     *zap.Logger
}

func newPipelineOptions() *pipelineOptions {
	return &pipelineOptions{
		Log: zap.NewNop(),
	}
}

// WithPipelineLog sets the logger for the pipeline service.
func WithPipelineLog(log *zap.Logger) PipelineOption {
	return func(o *pipelineOptions) {
		o.Log = log
	}
}

// WithPipelineDelivery supplies worker delivery for an externally driven
// dataplane.
func WithPipelineDelivery(deliver cpconfig.Deliver) PipelineOption {
	return func(o *pipelineOptions) {
		o.Deliver = deliver
	}
}

// NewPipeline creates a new Pipeline service.
func NewPipeline(instance *zone.Instance, options ...PipelineOption) *Pipeline {
	opts := newPipelineOptions()
	for _, o := range options {
		o(opts)
	}

	return &Pipeline{
		instance: instance,
		options:  []cpconfig.UpdateOption{cpconfig.WithDelivery(opts.Deliver)},
		log:      opts.Log,
	}
}

// Name returns the service name.
func (m *Pipeline) Name() string { return "pipeline" }

// Endpoint returns empty string indicating in-process service.
func (m *Pipeline) Endpoint() string { return "" }

// ServicesNames returns the gRPC service names served by this service.
func (m *Pipeline) ServicesNames() []string {
	return []string{ynfb.PipelineService_ServiceDesc.ServiceName}
}

// RegisterService registers the service on the given gRPC server.
func (m *Pipeline) RegisterService(server *grpc.Server) {
	ynfb.RegisterPipelineServiceServer(server, m)
}

// List returns pipeline identifiers in registry order.
func (m *Pipeline) List(
	ctx context.Context,
	request *ynfb.ListPipelinesRequest,
) (*xgrpc.FlatBuffer[ynfb.ListPipelinesResponse], error) {
	pipelines, err := m.pipelines()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	builder := flatbuffers.NewBuilder(64 + 32*len(pipelines))
	offsets := make([]flatbuffers.UOffsetT, len(pipelines))
	for idx, pipeline := range pipelines {
		if !utf8.ValidString(pipeline.Name) {
			return nil, status.Error(codes.Internal, "pipeline name is not valid UTF-8")
		}
		offsets[idx] = (&commonfb.PipelineIdT{Name: pipeline.Name}).Pack(builder)
	}
	ids := builder.CreateVectorOfTables(offsets)
	ynfb.ListPipelinesResponseStart(builder)
	ynfb.ListPipelinesResponseAddIds(builder, ids)
	builder.Finish(ynfb.ListPipelinesResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ynfb.ListPipelinesResponse](builder), nil
}

// Get returns the pipeline with the given ID.
func (m *Pipeline) Get(
	ctx context.Context,
	request *ynfb.GetPipelineRequest,
) (*xgrpc.FlatBuffer[ynfb.GetPipelineResponse], error) {
	name := string(request.Id(nil).Name())
	pipelines, err := m.pipelines()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	for _, pipeline := range pipelines {
		if pipeline.Name != name {
			continue
		}
		for _, function := range pipeline.Functions {
			if !utf8.ValidString(function) {
				return nil, status.Error(codes.Internal, "function name is not valid UTF-8")
			}
		}

		builder := flatbuffers.NewBuilder(128)
		definition := ynfb.PackPipeline(builder, name, pipeline.Functions)
		ynfb.GetPipelineResponseStart(builder)
		ynfb.GetPipelineResponseAddPipeline(builder, definition)
		builder.Finish(ynfb.GetPipelineResponseEnd(builder))
		return xgrpc.TakeFlatBuffer[ynfb.GetPipelineResponse](builder), nil
	}

	return nil, status.Errorf(codes.NotFound, "pipeline %q not found", name)
}

// Update updates or inserts a pipeline.
func (m *Pipeline) Update(
	ctx context.Context,
	request *ynfb.UpdatePipelineRequest,
) (*xgrpc.FlatBuffer[ynfb.UpdatePipelineResponse], error) {
	definition := request.Pipeline(nil)
	pipeline := cpconfig.PipelineConfig{
		Name:      string(definition.Id(nil).Name()),
		Functions: make([]string, definition.FunctionsLength()),
	}
	var function commonfb.FunctionId
	for idx := range pipeline.Functions {
		definition.Functions(&function, idx)
		pipeline.Functions[idx] = string(function.Name())
	}

	if err := cpconfig.UpdatePipelines(m.instance, []cpconfig.PipelineConfig{pipeline}, m.options...); err != nil {
		return nil, topologyError(err)
	}

	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&ynfb.UpdatePipelineResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.UpdatePipelineResponse](builder), nil
}

// Delete deletes the pipeline with the given ID.
func (m *Pipeline) Delete(
	ctx context.Context,
	request *ynfb.DeletePipelineRequest,
) (*xgrpc.FlatBuffer[ynfb.DeletePipelineResponse], error) {
	name := string(request.Id(nil).Name())
	if err := cpconfig.DeletePipeline(m.instance, name, m.options...); err != nil {
		return nil, topologyError(err)
	}

	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&ynfb.DeletePipelineResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.DeletePipelineResponse](builder), nil
}

// pipelines returns the pipelines the dataplane publishes now.
func (m *Pipeline) pipelines() ([]zone.Pipeline, error) {
	generation, err := m.instance.Pin()
	if err != nil {
		return nil, err
	}
	defer generation.Release()
	return generation.Pipelines(), nil
}
