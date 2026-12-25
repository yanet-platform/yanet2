package aclfb_test

import (
	"strings"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"go.uber.org/zap/zapcore"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
)

// Test_Selectors_Validate verifies that only the counter query permits an
// empty name and every selector enforces the shared name buffer limit.
func Test_Selectors_Validate(t *testing.T) {
	for _, tc := range []struct {
		name  string
		value string
		valid bool
	}{
		{"empty", "", false},
		{"NUL", "a\x00b", false},
		{"invalid UTF-8", "\xff", false},
		{"longest valid name", strings.Repeat("a", commonpb.MaxModuleNameLen-1), true},
		{"no room for terminator", strings.Repeat("a", commonpb.MaxModuleNameLen), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			builder := flatbuffers.NewBuilder(0)
			name := builder.CreateString(tc.value)
			aclfb.ShowConfigRequestStart(builder)
			aclfb.ShowConfigRequestAddName(builder, name)
			builder.Finish(aclfb.ShowConfigRequestEnd(builder))
			show := aclfb.GetRootAsShowConfigRequest(builder.FinishedBytes(), 0)
			require.Equal(t, tc.valid, show.Validate() == nil)

			builder.Reset()
			name = builder.CreateString(tc.value)
			aclfb.DeleteConfigRequestStart(builder)
			aclfb.DeleteConfigRequestAddName(builder, name)
			builder.Finish(aclfb.DeleteConfigRequestEnd(builder))
			remove := aclfb.GetRootAsDeleteConfigRequest(builder.FinishedBytes(), 0)
			require.Equal(t, tc.valid, remove.Validate() == nil)

			builder.Reset()
			name = builder.CreateString(tc.value)
			aclfb.GetRulesCountersRequestStart(builder)
			aclfb.GetRulesCountersRequestAddName(builder, name)
			builder.Finish(aclfb.GetRulesCountersRequestEnd(builder))
			counters := aclfb.GetRootAsGetRulesCountersRequest(builder.FinishedBytes(), 0)
			require.Equal(t, tc.valid || tc.value == "", counters.Validate() == nil)
		})
	}
}

// Test_UpdateConfigRequest_Redaction verifies that debug logs expose only
// the configuration name and rule count.
func Test_UpdateConfigRequest_Redaction(t *testing.T) {
	builder := flatbuffers.NewBuilder(0)
	name := builder.CreateString("edge")
	counter := builder.CreateString("private")
	aclfb.RuleStart(builder)
	aclfb.RuleAddCounter(builder, counter)
	rules := builder.CreateVectorOfTables([]flatbuffers.UOffsetT{aclfb.RuleEnd(builder)})
	aclfb.UpdateConfigRequestStart(builder)
	aclfb.UpdateConfigRequestAddName(builder, name)
	aclfb.UpdateConfigRequestAddRules(builder, rules)
	builder.Finish(aclfb.UpdateConfigRequestEnd(builder))

	request := aclfb.GetRootAsUpdateConfigRequest(builder.FinishedBytes(), 0)
	encoder := zapcore.NewMapObjectEncoder()
	require.NoError(t, request.MarshalLogObject(encoder))
	require.Equal(t, map[string]any{"name": "edge", "rules": "<redacted>", "rules_count": 1}, encoder.Fields)
}
