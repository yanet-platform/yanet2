package operator

import "go.uber.org/zap"

// options holds operator-level configuration.
type options struct {
	Schemas []string
	Log     *zap.Logger
}

func newOptions() *options {
	return &options{
		Log: zap.NewNop(),
	}
}

// Option configures NewOperator.
type Option func(*options)

// WithLog sets the logger for the Operator and all sub-components.
func WithLog(log *zap.Logger) Option {
	return func(o *options) {
		o.Log = log
	}
}

// WithFlatBuffers links binary schemas from the operator's module bundle.
// An explicit descriptor file takes precedence over these schemas.
func WithFlatBuffers(schemas ...string) Option {
	return func(o *options) {
		o.Schemas = append(o.Schemas, schemas...)
	}
}
