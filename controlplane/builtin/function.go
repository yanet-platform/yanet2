package builtin

import (
	"context"
	"errors"

	flatbuffers "github.com/google/flatbuffers/go"
	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// Function is an in-process gRPC service for managing functions.
type Function struct {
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
	return []string{ynfb.FunctionService_ServiceDesc.ServiceName}
}

// RegisterService registers the service on the given gRPC server.
func (m *Function) RegisterService(server *grpc.Server) {
	ynfb.RegisterFunctionServiceServer(server, m)
}

// List returns all function IDs.
func (m *Function) List(
	ctx context.Context,
	request *ynfb.ListFunctionsRequest,
) (*xgrpc.FlatBuffer[ynfb.ListFunctionsResponse], error) {
	functions, err := m.functions()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}

	builder := flatbuffers.NewBuilder(256)
	ids := packTables(builder, functions, packFunctionID)
	ynfb.ListFunctionsResponseStart(builder)
	ynfb.ListFunctionsResponseAddIds(builder, ids)
	builder.Finish(ynfb.ListFunctionsResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ynfb.ListFunctionsResponse](builder), nil
}

func packFunctionID(builder *flatbuffers.Builder, function zone.Function) flatbuffers.UOffsetT {
	id := commonfb.FunctionIdT{Name: function.Name}
	return id.Pack(builder)
}

// Get returns the function with the given ID.
func (m *Function) Get(
	ctx context.Context,
	request *ynfb.GetFunctionRequest,
) (*xgrpc.FlatBuffer[ynfb.GetFunctionResponse], error) {
	name := string(request.Id(nil).Name())
	functions, err := m.functions()
	if err != nil {
		return nil, status.Error(codes.Internal, err.Error())
	}
	for _, function := range functions {
		if name != function.Name {
			continue
		}
		builder := flatbuffers.NewBuilder(256)
		id := packFunctionID(builder, function)
		chains := packTables(builder, function.Chains, packFunctionChain)
		ynfb.FunctionStart(builder)
		ynfb.FunctionAddId(builder, id)
		ynfb.FunctionAddChains(builder, chains)
		definition := ynfb.FunctionEnd(builder)
		ynfb.GetFunctionResponseStart(builder)
		ynfb.GetFunctionResponseAddFunction(builder, definition)
		builder.Finish(ynfb.GetFunctionResponseEnd(builder))
		return xgrpc.TakeFlatBuffer[ynfb.GetFunctionResponse](builder), nil
	}

	return nil, status.Errorf(codes.NotFound, "function %q not found", name)
}

func packFunctionChain(builder *flatbuffers.Builder, chain zone.FunctionChain) flatbuffers.UOffsetT {
	name := builder.CreateString(chain.Name)
	modules := packTables(builder, chain.Modules, packModuleID)
	ynfb.ChainStart(builder)
	ynfb.ChainAddName(builder, name)
	ynfb.ChainAddModules(builder, modules)
	definition := ynfb.ChainEnd(builder)
	ynfb.FunctionChainStart(builder)
	ynfb.FunctionChainAddChain(builder, definition)
	ynfb.FunctionChainAddWeight(builder, chain.Weight)
	return ynfb.FunctionChainEnd(builder)
}

func packModuleID(builder *flatbuffers.Builder, module zone.ChainModule) flatbuffers.UOffsetT {
	id := commonfb.ModuleIdT{Type: module.Type, Name: module.Name}
	return id.Pack(builder)
}

// Update updates or inserts a function.
func (m *Function) Update(
	ctx context.Context,
	request *ynfb.UpdateFunctionRequest,
) (*xgrpc.FlatBuffer[ynfb.UpdateFunctionResponse], error) {
	definition := request.Function(nil)
	function := cpconfig.FunctionConfig{
		Name:   string(definition.Id(nil).Name()),
		Chains: make([]cpconfig.FunctionChainConfig, 0, definition.ChainsLength()),
	}
	for weighted := range definition.AllChains() {
		chain := weighted.Chain(nil)
		modules := make([]cpconfig.ChainModuleConfig, 0, chain.ModulesLength())
		for module := range chain.AllModules() {
			modules = append(modules, cpconfig.ChainModuleConfig{
				Type: string(module.Type()),
				Name: string(module.Name()),
			})
		}
		function.Chains = append(function.Chains, cpconfig.FunctionChainConfig{
			Weight: weighted.Weight(),
			Chain: cpconfig.ChainConfig{
				Name:    string(chain.Name()),
				Modules: modules,
			},
		})
	}

	if err := cpconfig.UpdateFunctions(m.instance, []cpconfig.FunctionConfig{function}, m.options...); err != nil {
		return nil, topologyError(err)
	}

	return ynfb.NewUpdateFunctionResponse(), nil
}

// Delete deletes the function with the given name.
func (m *Function) Delete(
	ctx context.Context,
	request *ynfb.DeleteFunctionRequest,
) (*xgrpc.FlatBuffer[ynfb.DeleteFunctionResponse], error) {
	name := string(request.Id(nil).Name())
	if err := cpconfig.DeleteFunction(m.instance, name, m.options...); err != nil {
		return nil, topologyError(err)
	}

	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&ynfb.DeleteFunctionResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.DeleteFunctionResponse](builder), nil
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
	code := crud.PublishCode(err)
	if errors.Is(err, cpconfig.ErrNotFound) {
		code = codes.NotFound
	}
	return status.Error(code, err.Error())
}
