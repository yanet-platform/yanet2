package xcfg_test

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
)

// Test_DecodeDocument_Values verifies that YAML resolves tags and aliases
// while preserving integer precision and explicit null mapping values.
func Test_DecodeDocument_Values(t *testing.T) {
	for _, tc := range []struct {
		name  string
		input string
		want  any
	}{
		{"empty stream", "", nil},
		{"comment only", "# nothing here\n", nil},
		{"bare separator", "---\n", nil},
		{"empty documents", "--- \n---\n", nil},
		{"null document", "null\n", nil},
		{"empty mapping", "{}\n", map[string]any{}},
		{"null field", "value: null\n", map[string]any{"value": nil}},
		{"quoted numeric key", `"443": allow`, map[string]any{"443": "allow"}},
		{"largest unsigned integer", "18446744073709551615", uint64(18446744073709551615)},
		{"date", "2024-01-01", time.Date(2024, time.January, 1, 0, 0, 0, 0, time.UTC)},
		{"sequence of scalars", "[42, 1.5, true, text]", []any{42, 1.5, true, "text"}},
		{
			name:  "explicit keys override merged defaults",
			input: "base: &base {a: 1, b: 2}\nderived: {<<: *base, b: 3}\n",
			want: map[string]any{
				"base":    map[string]any{"a": 1, "b": 2},
				"derived": map[string]any{"a": 1, "b": 3},
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := xcfg.DecodeDocument([]byte(tc.input))
			require.NoError(t, err)
			require.Equal(t, tc.want, got)
		})
	}
}

// Test_DecodeDocument_TrailingSeparators verifies that only empty documents
// may follow a value, even when the next value explicitly spells null.
func Test_DecodeDocument_TrailingSeparators(t *testing.T) {
	for _, suffix := range []string{"---\n", "---", "---\n# end\n", "---\n---\n"} {
		got, err := xcfg.DecodeDocument([]byte("value: x\n" + suffix))
		require.NoError(t, err, "%q", suffix)
		require.Equal(t, map[string]any{"value": "x"}, got, "%q", suffix)
	}
	for _, input := range []string{
		"value: a\n---\nvalue: b\n",
		"---\n---\nvalue: a\n",
		"value: a\n---\nnull\n",
		"value: a\n---\n!!null \"\"\n",
		"value: a\n--- !!null\n",
		"value: a\n---\n{}\n",
	} {
		got, err := xcfg.DecodeDocument([]byte(input))
		require.ErrorContains(t, err, "more than one document", "%q", input)
		require.Nil(t, got)
	}
}

// Test_DecodeDocument_RejectsMalformedDocuments verifies that invalid YAML
// and unsupported entries fail without returning a partial document.
func Test_DecodeDocument_RejectsMalformedDocuments(t *testing.T) {
	for _, tc := range []struct {
		name, input, wantErr string
	}{
		{"duplicate key", "value: a\nvalue: b\n", `key "value" already defined`},
		{"syntax error", "value: [unclosed\n", "yaml"},
		{"syntax error after separator", "value: a\n---\nvalue: [unclosed\n", "yaml"},
		{"alias cycle", "a: &loop\n  b: *loop\n", "contains itself"},
		{"numeric key", "443: allow", "the document has a non-string mapping key"},
		{"nested numeric key", "ports: {443: allow}", "ports has a non-string mapping key"},
		{"null in a scalar sequence", "tags: [a, null, b]", "tags[1] is null"},
		{"null in a mapping sequence", "rules: [{name: a}, null]", "rules[1] is null"},
		{"null in a nested sequence", "rules: [{ports: [null]}]", "rules[0].ports[0] is null"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := xcfg.DecodeDocument([]byte(tc.input))
			require.ErrorContains(t, err, tc.wantErr)
			require.Nil(t, got)
		})
	}
}

// Test_DecodeDocument_RejectsExcessiveAliases verifies that a compact
// document cannot expand into an arbitrarily large tree through aliases.
func Test_DecodeDocument_RejectsExcessiveAliases(t *testing.T) {
	var builder strings.Builder
	builder.WriteString("l0: &l0 [" + strings.Repeat("x, ", 10) + "]\n")
	for level := 1; level < 6; level++ {
		fmt.Fprintf(&builder, "l%d: &l%d [", level, level)
		for range 10 {
			fmt.Fprintf(&builder, "*l%d, ", level-1)
		}
		builder.WriteString("]\n")
	}

	_, err := xcfg.DecodeDocument([]byte(builder.String()))
	require.ErrorContains(t, err, "excessive aliasing")
}
