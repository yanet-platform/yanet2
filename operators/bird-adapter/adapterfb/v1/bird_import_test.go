package adapterfb_test

import (
	"math"
	"strings"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	adapterfb "github.com/yanet-platform/yanet2/operators/bird-adapter/adapterfb/v1"
	"github.com/yanet-platform/yanet2/operators/bird-adapter/internal/bird"
)

// Test_SetupConfigRequest_Validate verifies that setup rejects invalid names,
// malformed strings and out-of-range settings before starting an import.
func Test_SetupConfigRequest_Validate(t *testing.T) {
	sockets := []string{"bird.sock"}
	valid := &adapterfb.ImportConfigT{Sockets: sockets}
	for _, tc := range []struct {
		name       string
		importName string
		config     *adapterfb.ImportConfigT
		message    string
	}{
		{"empty name", "", valid, "name is required"},
		{"embedded NUL", "a\x00b", valid, "name must not contain NUL"},
		{"invalid name encoding", "\xff", valid, "name must be valid UTF-8"},
		{"overlong name", strings.Repeat("x", commonfb.MaxModuleNameLen), valid, "name must be shorter"},
		{"missing config", "bird0", nil, "config is required"},
		{"no sockets", "bird0", &adapterfb.ImportConfigT{}, "config: sockets must contain at least one socket"},
		{
			"invalid socket encoding", "bird0",
			&adapterfb.ImportConfigT{Sockets: []string{"first.sock", "\xff"}},
			"config: sockets[1] must be valid UTF-8",
		},
		{
			"invalid log level encoding", "bird0",
			&adapterfb.ImportConfigT{Sockets: sockets, LogLevel: "\xff"},
			"config: log_level must be valid UTF-8",
		},
		{
			"negative threshold", "bird0",
			&adapterfb.ImportConfigT{Sockets: sockets, DumpThreshold: -1},
			"config: dump_threshold -1 must not be negative",
		},
		{
			"negative timeout", "bird0",
			&adapterfb.ImportConfigT{Sockets: sockets, DumpTimeout: -1},
			"config: dump_timeout -1 must not be negative",
		},
		{
			"buffer exceeds chunk size", "bird0",
			&adapterfb.ImportConfigT{Sockets: sockets, ParserBufSize: math.MaxUint32 + 1},
			"config: parser_buf_size",
		},
		{"default settings", "bird0", valid, ""},
		{
			"maximum buffer and unrecognized log level", "bird0",
			&adapterfb.ImportConfigT{Sockets: sockets, ParserBufSize: math.MaxUint32, LogLevel: "invalid"},
			"",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := fbtest.Receive(adapterfb.NewSetupConfigRequest(tc.importName, tc.config))
			err := request.Validate()
			if tc.message == "" {
				require.NoError(t, err)
			} else {
				require.ErrorContains(t, err, tc.message)
			}
		})
	}
}

// Test_ImportConfig_ToConfig verifies that zero selects the reader defaults
// and explicit settings preserve socket order, byte counts and nanoseconds.
func Test_ImportConfig_ToConfig(t *testing.T) {
	sockets := []string{"first.sock", "second.sock"}
	defaults := bird.DefaultConfig()
	defaults.Sockets = sockets
	for _, tc := range []struct {
		name     string
		config   *adapterfb.ImportConfigT
		expected *bird.Config
	}{
		{
			name:     "reader defaults",
			config:   &adapterfb.ImportConfigT{Sockets: sockets},
			expected: defaults,
		},
		{
			name: "explicit settings",
			config: &adapterfb.ImportConfigT{
				Sockets:       sockets,
				ParserBufSize: 4096,
				DumpTimeout:   int64(time.Second + time.Nanosecond),
				DumpThreshold: 5,
			},
			expected: &bird.Config{
				Sockets:       sockets,
				ParserBufSize: 4 * datasize.KB,
				DumpTimeout:   time.Second + time.Nanosecond,
				DumpThreshold: 5,
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := fbtest.Receive(adapterfb.NewSetupConfigRequest("bird0", tc.config))
			require.Equal(t, tc.expected, request.Config(nil).ToConfig())
		})
	}
}

// Test_SessionListBuilder_Reuse verifies that finishing a replacement leaves
// the earlier snapshot intact even if it is still waiting to be sent.
func Test_SessionListBuilder_Reuse(t *testing.T) {
	previous := &adapterfb.SessionInfoT{Name: "bird0", Sockets: []string{"first.sock"}}
	current := &adapterfb.SessionInfoT{Name: "bird0", Sockets: []string{"second.sock"}, Replacing: previous}
	var builder adapterfb.SessionListBuilder
	builder.Start(1)
	builder.Add(current)
	pending := builder.Finish()

	current.Replacing = nil
	builder.Start(1)
	builder.Add(current)
	running := builder.Finish()

	builder.Start(0)
	require.Zero(t, fbtest.Receive(builder.Finish()).SessionsLength())
	require.Equal(t, []*adapterfb.SessionInfoT{current}, fbtest.Receive(running).UnPack().Sessions)
	current.Replacing = previous
	require.Equal(t, []*adapterfb.SessionInfoT{current}, fbtest.Receive(pending).UnPack().Sessions)
}
