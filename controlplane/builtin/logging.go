package builtin

import (
	"context"

	flatbuffers "github.com/google/flatbuffers/go"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// Logging is an in-process gRPC service that exposes logging configuration
// at runtime.
type Logging struct {
	atom     *zap.AtomicLevel
	observer func(zapcore.Level)
	log      *zap.Logger
}

// LoggingOption configures the Logging constructor.
type LoggingOption func(*loggingOptions)

type loggingOptions struct {
	Observer func(zapcore.Level)
	Log      *zap.Logger
}

func newLoggingOptions() *loggingOptions {
	return &loggingOptions{
		Log: zap.NewNop(),
	}
}

// WithLoggingLog sets the logger for the logging service.
func WithLoggingLog(log *zap.Logger) LoggingOption {
	return func(o *loggingOptions) {
		o.Log = log
	}
}

// WithLoggingLevelObserver registers a function called with the new level
// every time UpdateLevel changes it, in addition to the atomic Go level.
func WithLoggingLevelObserver(observer func(zapcore.Level)) LoggingOption {
	return func(o *loggingOptions) {
		o.Observer = observer
	}
}

// NewLogging creates a new Logging service.
func NewLogging(level *zap.AtomicLevel, options ...LoggingOption) *Logging {
	opts := newLoggingOptions()
	for _, o := range options {
		o(opts)
	}

	return &Logging{
		atom:     level,
		observer: opts.Observer,
		log:      opts.Log,
	}
}

// Name returns the service name.
func (m *Logging) Name() string { return "logging" }

// Endpoint returns empty string indicating in-process service.
func (m *Logging) Endpoint() string { return "" }

// ServicesNames returns the gRPC service names served by this service.
func (m *Logging) ServicesNames() []string {
	return []string{ynfb.Logging_ServiceDesc.ServiceName}
}

// RegisterService registers the service on the given gRPC server.
func (m *Logging) RegisterService(server *grpc.Server) {
	ynfb.RegisterLoggingServer(server, m)
}

// UpdateLevel updates the minimum logging level.
func (m *Logging) UpdateLevel(
	ctx context.Context,
	request *ynfb.UpdateLevelRequest,
) (*xgrpc.FlatBuffer[ynfb.UpdateLevelResponse], error) {
	if m.atom == nil {
		return nil, status.Errorf(codes.Unimplemented, "service doesn't support setting log level dynamically")
	}

	level := convertLevel(request.Level())

	// The observer drives an external gate that must never be stricter
	// than zap, even momentarily, or a line it drops never reaches zap
	// to be re-filtered. zapcore.Level orders from most to least verbose,
	// so widening the level (a numerically smaller value) applies the
	// observer before the atomic level. Narrowing keeps the old order,
	// since a temporarily loose gate only costs some extra formatting.
	if level < m.atom.Level() {
		if m.observer != nil {
			m.observer(level)
		}
		m.atom.SetLevel(level)
	} else {
		m.atom.SetLevel(level)
		if m.observer != nil {
			m.observer(level)
		}
	}
	m.log.Info("updated log level", zap.Stringer("level", level))

	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&ynfb.UpdateLevelResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.UpdateLevelResponse](builder), nil
}

// GetLevel returns the minimum logging level currently in effect.
func (m *Logging) GetLevel(
	ctx context.Context,
	request *ynfb.GetLevelRequest,
) (*xgrpc.FlatBuffer[ynfb.GetLevelResponse], error) {
	if m.atom == nil {
		return nil, status.Errorf(codes.Unimplemented, "service doesn't support reading log level dynamically")
	}

	level, err := convertZapLevel(m.atom.Level())
	if err != nil {
		return nil, err
	}

	builder := flatbuffers.NewBuilder(32)
	response := ynfb.GetLevelResponseT{Level: level}
	builder.Finish(response.Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.GetLevelResponse](builder), nil
}

func convertLevel(level ynfb.LogLevel) zapcore.Level {
	switch level {
	case ynfb.LogLevelDEBUG:
		return zapcore.DebugLevel
	case ynfb.LogLevelINFO:
		return zapcore.InfoLevel
	case ynfb.LogLevelWARN:
		return zapcore.WarnLevel
	case ynfb.LogLevelERROR:
		return zapcore.ErrorLevel
	default:
		panic("logging level was not validated")
	}
}

func convertZapLevel(level zapcore.Level) (ynfb.LogLevel, error) {
	switch level {
	case zapcore.DebugLevel:
		return ynfb.LogLevelDEBUG, nil
	case zapcore.InfoLevel:
		return ynfb.LogLevelINFO, nil
	case zapcore.WarnLevel:
		return ynfb.LogLevelWARN, nil
	case zapcore.ErrorLevel:
		return ynfb.LogLevelERROR, nil
	default:
		// DPanic, Panic and Fatal come only from the startup config, the API enum
		// has no value for them.
		return 0, status.Errorf(
			codes.FailedPrecondition,
			"current log level %s has no equivalent among DEBUG, INFO, WARN, ERROR",
			level,
		)
	}
}
