package builtin

import (
	"context"
	"errors"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
)

// Pipeline is an in-process gRPC service for managing pipelines.
type Pipeline struct {
	ynpb.UnimplementedPipelineServiceServer

	instance *zone.Instance
	updates  []cpconfig.UpdateOption
	log      *zap.Logger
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
	return func(options *pipelineOptions) {
		options.Deliver = deliver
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
		updates:  []cpconfig.UpdateOption{cpconfig.WithDelivery(opts.Deliver)},
		log:      opts.Log,
	}
}

// Name returns the service name.
func (m *Pipeline) Name() string { return "pipeline" }

// Endpoint returns empty string indicating in-process service.
func (m *Pipeline) Endpoint() string { return "" }

// ServicesNames returns the gRPC service names served by this service.
func (m *Pipeline) ServicesNames() []string {
	return []string{ynpb.PipelineService_ServiceDesc.ServiceName}
}

// RegisterService registers the service on the given gRPC server.
func (m *Pipeline) RegisterService(server *grpc.Server) {
	ynpb.RegisterPipelineServiceServer(server, m)
}

// List returns all pipeline IDs.
func (m *Pipeline) List(
	ctx context.Context,
	request *ynpb.ListPipelinesRequest,
) (*ynpb.ListPipelinesResponse, error) {
	generation, err := m.instance.Pin()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	pipelines := generation.Pipelines()
	generation.Release()

	response := &ynpb.ListPipelinesResponse{
		Ids: make([]*commonpb.PipelineId, len(pipelines)),
	}
	for idx, pipeline := range pipelines {
		response.Ids[idx] = &commonpb.PipelineId{
			Name: pipeline.Name,
		}
	}

	return response, nil
}

// Get returns the pipeline with the given ID.
func (m *Pipeline) Get(
	ctx context.Context,
	request *ynpb.GetPipelineRequest,
) (*ynpb.GetPipelineResponse, error) {
	reqId := request.GetId()
	generation, err := m.instance.Pin()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	pipelines := generation.Pipelines()
	generation.Release()
	for _, pipeline := range pipelines {
		if reqId.Name == pipeline.Name {
			respFunctions := make([]*commonpb.FunctionId, len(pipeline.Functions))
			for idx, function := range pipeline.Functions {
				respFunctions[idx] = &commonpb.FunctionId{
					Name: function,
				}
			}

			respPipeline := ynpb.Pipeline{
				Id: &commonpb.PipelineId{
					Name: pipeline.Name,
				},
				Functions: respFunctions,
			}

			return &ynpb.GetPipelineResponse{
				Pipeline: &respPipeline,
			}, nil
		}
	}

	return nil, status.Errorf(codes.NotFound, "pipeline %q not found", reqId.GetName())
}

// Update updates or inserts a pipeline.
func (m *Pipeline) Update(
	ctx context.Context,
	request *ynpb.UpdatePipelineRequest,
) (*ynpb.UpdatePipelineResponse, error) {
	reqPipeline := request.GetPipeline()
	pipelineID := reqPipeline.GetId()
	pipeline := cpconfig.PipelineConfig{
		Name:      pipelineID.Name,
		Functions: make([]string, len(reqPipeline.Functions)),
	}

	for idx, reqFunctionId := range reqPipeline.Functions {
		pipeline.Functions[idx] = reqFunctionId.Name
	}

	if err := cpconfig.UpdatePipelines(m.instance, []cpconfig.PipelineConfig{pipeline}, m.updates...); err != nil {
		if errors.Is(err, cpconfig.ErrRepeated) ||
			errors.Is(err, cpconfig.ErrMissingModule) ||
			errors.Is(err, cpconfig.ErrMissingFunction) ||
			errors.Is(err, cpconfig.ErrMissingPipeline) ||
			errors.Is(err, cpconfig.ErrMissingObject) {
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &ynpb.UpdatePipelineResponse{}, nil
}

// Delete deletes the pipeline with the given ID.
func (m *Pipeline) Delete(
	ctx context.Context,
	request *ynpb.DeletePipelineRequest,
) (*ynpb.DeletePipelineResponse, error) {
	reqId := request.GetId()
	pipelineName := reqId.Name

	if err := cpconfig.DeletePipeline(m.instance, pipelineName, m.updates...); err != nil {
		switch {
		case errors.Is(err, cpconfig.ErrNotFound):
			return nil, status.Error(codes.NotFound, err.Error())
		case errors.Is(err, cpconfig.ErrRepeated) ||
			errors.Is(err, cpconfig.ErrMissingModule) ||
			errors.Is(err, cpconfig.ErrMissingFunction) ||
			errors.Is(err, cpconfig.ErrMissingPipeline) ||
			errors.Is(err, cpconfig.ErrMissingObject):
			// The live configuration still runs the pipeline.
			return nil, status.Error(codes.FailedPrecondition, err.Error())
		}
		return nil, status.Error(codes.Internal, err.Error())
	}

	return &ynpb.DeletePipelineResponse{}, nil
}
