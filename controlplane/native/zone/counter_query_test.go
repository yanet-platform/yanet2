//go:build linux && (amd64 || arm64)

package zone_test

import (
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
)

// Test_CounterQuery_WholeNameGlobs verifies that whole-name
// matching handles OR, literal punctuation and Unicode.
func Test_CounterQuery_WholeNameGlobs(t *testing.T) {
	names := []string{"rx", "tx", "rx_packets", "rx.bytes", "rx/bytes", "rx終", "rx*", "雪", ""}
	cases := []struct {
		name  string
		query []string
		want  []string
	}{
		{"empty query selects all", nil, names},
		{"exact whole name", []string{"rx"}, []string{"rx"}},
		{"prefix", []string{"rx*"}, []string{"rx", "rx_packets", "rx.bytes", "rx終", "rx*"}},
		{"suffix", []string{"*bytes"}, []string{"rx.bytes"}},
		{"contains", []string{"*pack*"}, []string{"rx_packets"}},
		{"one Unicode character", []string{"rx?"}, []string{"rx終", "rx*"}},
		{"range", []string{"[r-t]x"}, []string{"rx", "tx"}},
		{"negated class", []string{"[^t]x"}, []string{"rx"}},
		{"alternatives use repeated patterns", []string{"rx", "tx"}, []string{"rx", "tx"}},
		{"escaped wildcard", []string{`rx\*`}, []string{"rx*"}},
		{"literal dot", []string{"rx.*"}, []string{"rx.bytes"}},
		{"Unicode literal", []string{"雪"}, []string{"雪"}},
		{"empty pattern selects empty name", []string{""}, []string{""}},
		{"OR keeps order without duplicates", []string{"tx", "rx", "*x", "rx"}, []string{"rx", "tx"}},
		{"no selected names", []string{"absent*"}, nil},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := &arena{memory: make([]uint64, 1<<16)}
			generation, items := craftedGeneration(memory, len(names))
			for idx, name := range names {
				craftedCounterStorage(memory, &items[idx], name, uint64(idx+1))
			}
			pinned := zone.Generation{Gen: generation}
			query := slices.Clone(tc.query)
			groups, err := pinned.CountersByTags(nil, tc.query)
			require.NoError(t, err)
			require.Equal(t, query, tc.query)
			var got []string
			for _, group := range groups {
				for _, counter := range group.Counters {
					got = append(got, counter.Name)
				}
			}
			require.Equal(t, tc.want, got)
			if tc.want == nil {
				require.Empty(t, groups, "no empty group for a storage without selected names")
			}
			runtime.KeepAlive(memory)
		})
	}
}

// Test_CounterQuery_RejectsInvalidPatterns verifies that invalid patterns
// fail with indexed errors even after a catch-all and without storage.
func Test_CounterQuery_RejectsInvalidPatterns(t *testing.T) {
	cases := []struct {
		name    string
		query   []string
		message string
	}{
		{"invalid syntax", []string{"["}, "pattern 0"},
		{"trailing escape", []string{`rx\`}, "pattern 0"},
		{"trailing escape after mismatch", []string{`no-match\`}, "pattern 0"},
		{"invalid syntax after catch all", []string{"*", "["}, "pattern 1"},
		{"NUL", []string{"a\x00b"}, "pattern 0"},
		{"overlong bytes", []string{strings.Repeat("雪", 171)}, "pattern 0"},
		{"overlong after catch all", []string{"*", strings.Repeat("x", 513)}, "pattern 1"},
		{"too many patterns", make([]string, 65), "65 patterns"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var generation zone.Generation
			_, err := generation.CountersByTags(nil, tc.query)
			require.ErrorIs(t, err, zone.ErrInvalidQuery)
			require.Error(t, validateCounterRequest(&ynfb.CountersByTagsRequestT{Query: tc.query}))
			require.ErrorContains(t, err, tc.message)
		})
	}
}

// Test_CounterQuery_AcceptsLimits verifies that query and byte limits are inclusive.
func Test_CounterQuery_AcceptsLimits(t *testing.T) {
	var generation zone.Generation
	query := make([]string, 64)
	query[0] = strings.Repeat("x", 512)
	require.NoError(t, validateCounterRequest(&ynfb.CountersByTagsRequestT{Query: query}))
	_, err := generation.CountersByTags(nil, query)
	require.NoError(t, err)
}

// Test_CounterQuery_WholeNameEdgeCases verifies that empty, overlapping
// and Unicode matches respect literal braces and slash boundaries.
func Test_CounterQuery_WholeNameEdgeCases(t *testing.T) {
	cases := []struct {
		name    string
		pattern string
		counter string
		want    bool
	}{
		{"overlapping prefix and suffix do not consume twice", "rx*rx", "rx", false},
		{"prefix and suffix with empty middle", "rx*rx", "rxrx", true},
		{"question mark consumes one character", "?", "", false},
		{"question mark consumes Unicode before suffix", "?x", "雪x", true},
		{"question mark consumes replacement character", "?x", "�x", true},
		{"replacement character is a valid literal", "�", "�", true},
		{"Unicode range", "[雪-雬]x", "雪x", true},
		{"star matches an empty name", "*", "", true},
		{"star does not cross slash", "rx*", "rx/bytes", false},
		{"question mark does not cross slash", "rx?bytes", "rx/bytes", false},
		{"explicit slash", "rx/*", "rx/bytes", true},
		{"prefix wildcard stops at next slash", "rx/*", "rx/bytes/total", false},
		{"prefix wildcard has empty remainder", "rx/*", "rx/", true},
		{"escaped star remains literal before wildcard", `rx\**`, "rx*bytes", true},
		{"escaped star is not a wildcard", `rx\**`, "rxbytes", false},
		{"braces and comma are literal", "{rx,tx}", "{rx,tx}", true},
		{"braces do not select alternatives", "{rx,tx}", "rx", false},
		{"unclosed brace is literal", "{rx", "{rx", true},
		{"literal backslash", `rx\\bytes`, `rx\bytes`, true},
		{"literal brackets", `rx\[0\]`, "rx[0]", true},
		{"many stars no hit", strings.Repeat("*a", 255) + "b", strings.Repeat("a", 79), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			memory := &arena{memory: make([]uint64, 1<<16)}
			generation, items := craftedGeneration(memory, 1)
			craftedCounterStorage(memory, &items[0], tc.counter, 17)
			pinned := zone.Generation{Gen: generation}
			groups, err := pinned.CountersByTags(nil, []string{tc.pattern})
			require.NoError(t, err)
			if tc.want {
				require.Len(t, groups, 1)
				require.Equal(t, []zone.Counter{{Name: tc.counter, Values: [][]uint64{{17}}}}, groups[0].Counters)
			} else {
				require.Empty(t, groups)
			}
			runtime.KeepAlive(memory)
		})
	}
}
