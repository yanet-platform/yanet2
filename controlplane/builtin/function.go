package builtin

import (
	"context"
	"errors"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
)

// Function is an in-process gRPC service for managing functions.
type Function struct {
	ynpb.UnimplementedFunctionServiceServer

	instance *zone.Instance
	// options reach every update and delete the service runs.
	options []cpconfig.UpdateOption
	log     *zap.Logger
}

// FunctionOption configures the Function constructor.
type FunctionOption func(*functionOptions)

type functionOptions struct {
	Deliver cpconfig.Deliver
	Log     *zap.Logger
}

func newFunctionOptions() *functionOptions {
	return &functionOptions{
		Log: zap.NewNop(),
	}
}

// WithFunctionLog sets the logger for the function service.
func WithFunctionLog(log *zap.Logger) FunctionOption {
	return func(o *functionOptions) {
		o.Log = log
	}
}

// WithFunctionDelivery supplies worker delivery for an externally driven
// dataplane.
func WithFunctionDelivery(deliver cpconfig.Deliver) FunctionOption {
	return func(o *functionOptions) {
		o.Deliver = deliver
	}
}

// NewFunction creates a new Function service.
func NewFunction(instance *zone.Instance, options ...FunctionOption) *Function {
	opts := newFunctionOptions()
	for _, o := range options {
		o(opts)
	}

	return &Function{
		instance: instance,
		options:  []cpconfig.UpdateOption{cpconfig.WithDelivery(opts.Deliver)},
		log:      opts.Log,
	}
}

// Name returns the service name.
func (m *Function) Name() string { return "function" }

// Endpoint returns empty string indicating in-process service.
func (m *Function) Endpoint() string { return "" }

// ServicesNames returns the gRPC service names served by this service.
func (m *Function) ServicesNames() []string {
	return []string{ynpb.FunctionService_ServiceDesc.ServiceName}
}

// RegisterService registers the service on the given gRPC server.
func (m *Function) RegisterService(server *grpc.Server) {
	ynpb.RegisterFunctionServiceServer(server, m)
}

// List returns all function IDs.
func (m *Function) List(
	ctx context.Context,
	request *ynpb.ListFunctionsRequest,
) (*ynpb.ListFunctionsResponse, error) {
	functions, err := m.functions()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	response := &ynpb.ListFunctionsResponse{
		Ids: make([]*commonpb.FunctionId, len(functions)),
	}
	for idx, function := range functions {
		response.Ids[idx] = &commonpb.FunctionId{
			Name: function.Name,
		}
	}

	return response, nil
}

// Get returns the function with the given ID.
func (m *Function) Get(
	ctx context.Context,
	request *ynpb.GetFunctionRequest,
) (*ynpb.GetFunctionResponse, error) {
	reqId := request.GetId()
	functions, err := m.functions()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	for _, function := range functions {
		if reqId.Name == function.Name {
			respChains := make([]*ynpb.FunctionChain, len(function.Chains))
			for idx, chain := range function.Chains {
				respModules := make([]*commonpb.ModuleId, len(chain.Modules))
				for idx, module := range chain.Modules {
					respModules[idx] = &commonpb.ModuleId{
						Type: module.Type,
						Name: module.Name,
					}
				}

				respChain := &ynpb.Chain{
					Name:    chain.Name,
					Modules: respModules,
				}

				respChains[idx] = &ynpb.FunctionChain{
					Chain:  respChain,
					Weight: chain.Weight,
				}
			}

			respFunction := ynpb.Function{
				Id: &commonpb.FunctionId{
					Name: function.Name,
				},
				Chains: respChains,
			}

			return &ynpb.GetFunctionResponse{
				Function: &respFunction,
			}, nil
		}
	}

	return nil, status.Errorf(codes.NotFound, "function %q not found", reqId.GetName())
}

// Update updates or inserts a function.
func (m *Function) Update(
	ctx context.Context,
	request *ynpb.UpdateFunctionRequest,
) (*ynpb.UpdateFunctionResponse, error) {
	reqFunction := request.GetFunction()
	function := cpconfig.FunctionConfig{
		Name: reqFunction.Id.Name,
	}
	for _, reqFunctionChain := range reqFunction.Chains {
		reqChain := reqFunctionChain.GetChain()

		modules := make([]cpconfig.ChainModuleConfig, 0, len(reqChain.Modules))
		for _, reqChainModule := range reqChain.Modules {
			modules = append(modules, cpconfig.ChainModuleConfig{
				Type: reqChainModule.Type,
				Name: reqChainModule.Name,
			})
		}
		chain := cpconfig.ChainConfig{
			Name:    reqChain.Name,
			Modules: modules,
		}

		functionChain := cpconfig.FunctionChainConfig{
			Weight: reqFunctionChain.Weight,
			Chain:  chain,
		}
		function.Chains = append(function.Chains, functionChain)
	}

	if err := cpconfig.UpdateFunctions(m.instance, []cpconfig.FunctionConfig{function}, m.options...); err != nil {
		return nil, topologyError(err)
	}

	return &ynpb.UpdateFunctionResponse{}, nil
}

// Delete deletes the function with the given name.
func (m *Function) Delete(
	ctx context.Context,
	request *ynpb.DeleteFunctionRequest,
) (*ynpb.DeleteFunctionResponse, error) {
	reqId := request.GetId()
	functionName := reqId.Name

	if err := cpconfig.DeleteFunction(m.instance, functionName, m.options...); err != nil {
		return nil, topologyError(err)
	}

	return &ynpb.DeleteFunctionResponse{}, nil
}

// functions returns the functions the dataplane publishes now.
func (m *Function) functions() ([]zone.Function, error) {
	generation, err := m.instance.Pin()
	if err != nil {
		return nil, err
	}
	defer generation.Release()
	return generation.Functions(), nil
}

// topologyError turns a failed function or pipeline publication into its
// gRPC status.
//
// A name the published generation does not hold reports NotFound, a change
// the live topology refuses, such as deleting what a device still reaches,
// reports FailedPrecondition, and a generation the zone has no room for
// reports ResourceExhausted.
func topologyError(err error) error {
	err = crud.NativeError(err)
	code := codes.Internal
	switch {
	case errors.Is(err, cerrors.NotFound):
		code = codes.NotFound
	case errors.Is(err, cerrors.FailedPrecondition):
		code = codes.FailedPrecondition
	case errors.Is(err, cerrors.ResourceExhausted):
		code = codes.ResourceExhausted
	case errors.Is(err, cerrors.InvalidArgument):
		code = codes.InvalidArgument
	}
	return status.Error(code, err.Error())
}
