package builtin_test

import (
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/testutils/memnet"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/builtin"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// loggingClient connects to the built-in service through request validation.
func loggingClient(t *testing.T, service *builtin.Logging) *ynfb.LoggingClient {
	t.Helper()
	return ynfb.NewLoggingClient(builtinConnection(t, service.RegisterService))
}

// builtinConnection connects to an in-process service through request validation.
func builtinConnection(t *testing.T, register func(*grpc.Server)) *grpc.ClientConn {
	t.Helper()
	network := memnet.NewNetwork()
	listener := network.Listen("builtin")
	server := grpc.NewServer(grpc.UnaryInterceptor(xgrpc.ValidateUnaryInterceptor()))
	register(server)
	go func() { _ = server.Serve(listener) }()
	t.Cleanup(server.Stop)

	connection, err := grpc.NewClient("passthrough:///builtin",
		grpc.WithContextDialer(network.Dial),
		grpc.WithTransportCredentials(insecure.NewCredentials()),
	)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, connection.Close()) })
	return connection
}

// getLevelRequest encodes an empty table for the process-wide query.
func getLevelRequest() *xgrpc.FlatBuffer[ynfb.GetLevelRequest] {
	builder := flatbuffers.NewBuilder(16)
	builder.Finish((&ynfb.GetLevelRequestT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.GetLevelRequest](builder)
}

// updateLevelRequest sends the supplied wire value even if it is unknown.
func updateLevelRequest(level ynfb.LogLevel) *xgrpc.FlatBuffer[ynfb.UpdateLevelRequest] {
	builder := flatbuffers.NewBuilder(32)
	request := ynfb.UpdateLevelRequestT{Level: level}
	builder.Finish(request.Pack(builder))
	return xgrpc.TakeFlatBuffer[ynfb.UpdateLevelRequest](builder)
}

// Test_Logging_GetLevel_ReportsStartupLevel verifies that the level read back
// is the one the service started with, for every level the API represents.
func Test_Logging_GetLevel_ReportsStartupLevel(t *testing.T) {
	cases := []struct {
		name         string
		zapLevel     zapcore.Level
		wantAPILevel ynfb.LogLevel
	}{
		{name: "debug", zapLevel: zapcore.DebugLevel, wantAPILevel: -1},
		{name: "info", zapLevel: zapcore.InfoLevel, wantAPILevel: 0},
		{name: "warn", zapLevel: zapcore.WarnLevel, wantAPILevel: 3},
		{name: "error", zapLevel: zapcore.ErrorLevel, wantAPILevel: 4},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			atom := zap.NewAtomicLevelAt(tc.zapLevel)
			client := loggingClient(t, builtin.NewLogging(&atom))

			response, err := client.GetLevel(t.Context(), getLevelRequest())
			require.NoError(t, err)
			require.Equal(t, tc.wantAPILevel, response.Level())
		})
	}
}

// Test_Logging_UpdateLevel_GetLevel_RoundTrips verifies that the observer
// sees each update once, before widening and after narrowing the log filter.
func Test_Logging_UpdateLevel_GetLevel_RoundTrips(t *testing.T) {
	cases := []struct {
		name       string
		level      ynfb.LogLevel
		duringCall zapcore.Level
	}{
		{name: "debug", level: ynfb.LogLevelDEBUG, duringCall: zapcore.InfoLevel},
		{name: "info", level: ynfb.LogLevelINFO, duringCall: zapcore.InfoLevel},
		{name: "warn", level: ynfb.LogLevelWARN, duringCall: zapcore.WarnLevel},
		{name: "error", level: ynfb.LogLevelERROR, duringCall: zapcore.ErrorLevel},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			atom := zap.NewAtomicLevelAt(zapcore.InfoLevel)

			var observed, duringCall zapcore.Level
			var observedCount int
			service := builtin.NewLogging(&atom, builtin.WithLoggingLevelObserver(func(level zapcore.Level) {
				observed = level
				duringCall = atom.Level()
				observedCount++
			}))
			client := loggingClient(t, service)

			_, err := client.UpdateLevel(t.Context(), updateLevelRequest(tc.level))
			require.NoError(t, err)

			response, err := client.GetLevel(t.Context(), getLevelRequest())
			require.NoError(t, err)

			require.Equal(t, tc.level, response.Level())
			require.Equal(t, 1, observedCount)
			require.Equal(t, atom.Level(), observed)
			require.Equal(t, tc.duringCall, duringCall)
		})
	}
}

// Test_Logging_UpdateLevel_UnknownLevel verifies that invalid wire values
// leave both log filters untouched and report the rejected number.
func Test_Logging_UpdateLevel_UnknownLevel(t *testing.T) {
	atom := zap.NewAtomicLevelAt(zapcore.InfoLevel)
	observed := false
	service := builtin.NewLogging(&atom, builtin.WithLoggingLevelObserver(func(level zapcore.Level) {
		observed = true
	}))
	client := loggingClient(t, service)

	_, err := client.UpdateLevel(t.Context(), updateLevelRequest(99))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	require.Equal(t, "level unknown value 99", status.Convert(err).Message())
	require.Equal(t, zapcore.InfoLevel, atom.Level())
	require.False(t, observed)
}

// Test_Logging_NilAtomicLevel verifies that both operations answer
// Unimplemented when the process has no dynamic log level.
func Test_Logging_NilAtomicLevel(t *testing.T) {
	client := loggingClient(t, builtin.NewLogging(nil))

	_, err := client.GetLevel(t.Context(), getLevelRequest())
	require.Equal(t, codes.Unimplemented, status.Code(err))

	_, err = client.UpdateLevel(t.Context(), updateLevelRequest(ynfb.LogLevelWARN))
	require.Equal(t, codes.Unimplemented, status.Code(err))
}

// Test_Logging_GetLevel_UnrepresentableLevel verifies that a startup level the
// API cannot represent answers FailedPrecondition.
func Test_Logging_GetLevel_UnrepresentableLevel(t *testing.T) {
	atom := zap.NewAtomicLevelAt(zapcore.FatalLevel)
	client := loggingClient(t, builtin.NewLogging(&atom))

	_, err := client.GetLevel(t.Context(), getLevelRequest())

	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}
