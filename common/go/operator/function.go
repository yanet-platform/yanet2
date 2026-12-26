package operator

import (
	"context"
	"errors"
	"fmt"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

type functionActuatorOptions struct {
	// IgnoreModuleType leaves the named module type out of both definitions.
	IgnoreModuleType string
	// Log records successful skips and updates.
	Log *zap.Logger
}

func newFunctionActuatorOptions() *functionActuatorOptions {
	return &functionActuatorOptions{
		Log: zap.NewNop(),
	}
}

// FunctionActuatorOption configures NewFunctionActuator.
type FunctionActuatorOption func(*functionActuatorOptions)

// WithFunctionLog sets the logger for the function actuator.
func WithFunctionLog(log *zap.Logger) FunctionActuatorOption {
	return func(o *functionActuatorOptions) {
		o.Log = log
	}
}

// WithIgnorePDump leaves pdump modules on both sides out of the check
// whether the gateway already holds the wanted function.
func WithIgnorePDump() FunctionActuatorOption {
	return func(o *functionActuatorOptions) {
		o.IgnoreModuleType = "pdump"
	}
}

type functionClient interface {
	Get(context.Context, *xgrpc.FlatBuffer[ynfb.GetFunctionRequest], ...grpc.CallOption) (*ynfb.GetFunctionResponse, error)
	Update(context.Context, *xgrpc.FlatBuffer[ynfb.UpdateFunctionRequest], ...grpc.CallOption) (*ynfb.UpdateFunctionResponse, error)
}

// FunctionActuator publishes network functions to a gateway, leaving alone
// the ones the gateway already holds.
type FunctionActuator struct {
	client           functionClient
	ignoreModuleType string
	log              *zap.Logger
}

// NewFunctionActuator returns a FunctionActuator publishing through client.
func NewFunctionActuator(
	client functionClient,
	options ...FunctionActuatorOption,
) *FunctionActuator {
	opts := newFunctionActuatorOptions()
	for _, o := range options {
		o(opts)
	}

	return &FunctionActuator{
		client:           client,
		ignoreModuleType: opts.IgnoreModuleType,
		log:              opts.Log,
	}
}

// Apply publishes function to the gateway unless it already holds it.
func (m *FunctionActuator) Apply(ctx context.Context, request *ynfb.UpdateFunctionRequest) error {
	var function ynfb.Function
	var id commonfb.FunctionId
	if request == nil || request.Function(&function) == nil || function.Id(&id) == nil || len(id.Name()) == 0 {
		return errors.New("the function has no name")
	}
	name := string(id.Name())
	if function.ChainsLength() == 0 {
		return fmt.Errorf("function %q has no chains", name)
	}

	ok, err := m.alreadyCorrect(ctx, name, &function)
	if err != nil {
		return err
	}
	if ok {
		m.log.Debug("function already correct, skipped", zap.String("function", name))
		return nil
	}

	req := xgrpc.WrapFlatBuffer[ynfb.UpdateFunctionRequest](request.Table().Bytes)
	if _, err := m.client.Update(ctx, req); err != nil {
		return fmt.Errorf("failed to update function %q: %w", name, err)
	}
	m.log.Info("updated function", zap.String("function", name))

	return nil
}

// Close is a no-op, the client's connection belongs to the caller.
func (m *FunctionActuator) Close() error {
	return nil
}

// alreadyCorrect reports whether the gateway already holds function.
func (m *FunctionActuator) alreadyCorrect(ctx context.Context, name string, function *ynfb.Function) (bool, error) {
	resp, err := m.client.Get(ctx, ynfb.NewGetFunctionRequest(name))
	if err != nil {
		if status.Code(err) == codes.NotFound {
			return false, nil
		}
		return false, fmt.Errorf("failed to get function %q: %w", name, err)
	}

	return function.EqualIgnoringModules(resp.Function(nil), m.ignoreModuleType), nil
}
