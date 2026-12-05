package counters_test

import (
	"fmt"
	"strings"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	dataplaneut "github.com/yanet-platform/yanet2/bindings/go/dataplane_ut"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// Memory sizes and topology for the query harness.
const (
	queryCPSize    = 32 * datasize.MB
	queryDPSize    = 4 * datasize.MB
	queryAgentSize = 2 * datasize.MB

	queryPipelineCount = 20

	queryPatternMaxLen = 512
	queryLongListSize  = 64
)

func installQuerySurface(t *testing.T) *counterReader {
	t.Helper()

	h, err := dataplaneut.NewHarness(dataplaneut.Config{
		CPMemory:      uint64(queryCPSize),
		DPMemory:      uint64(queryDPSize),
		WorkerCount:   1,
		Devices:       []string{"port0"},
		DevicesToLoad: []string{"plain"},
	})
	require.NoError(t, err)
	t.Cleanup(h.Free)

	agent, err := h.SharedMemory().AgentAttach("query-probe", 0, queryAgentSize)
	require.NoError(t, err)
	t.Cleanup(func() { _ = agent.CleanUp() })

	input := make([]cpconfig.DevicePipelineConfig, queryPipelineCount)
	for idx := range queryPipelineCount {
		name := fmt.Sprintf("query-pipeline-%d", idx)
		require.NoError(t, agent.UpdatePipeline(ffi.PipelineConfig{Name: name}))
		input[idx] = cpconfig.DevicePipelineConfig{Name: name, Weight: 1}
	}
	h.UpdatePlainDevices(t, agent, cpconfig.DeviceConfig{
		Name:  "port0",
		Input: input,
	})

	return &counterReader{instance: h.NativeInstance(t)}
}

func queryNames(t *testing.T, dp *counterReader, query []string) []string {
	t.Helper()

	groups, err := dp.read(nil, query)
	require.NoError(t, err)

	names := make([]string, 0)
	for _, group := range groups[0] {
		for _, counter := range group.Counters {
			names = append(names, counter.Name)
		}
	}

	return names
}

// A pattern selects a subset of the surface and nothing outside it.
func TestCountersByTagsPatternSelectsSubset(t *testing.T) {
	dp := installQuerySurface(t)

	all := queryNames(t, dp, nil)
	require.NotEmpty(t, all, "the installed surface registered no counters")

	require.Equal(t, all, queryNames(t, dp, []string{"*"}),
		"the catch-all pattern must agree with imposing no constraint",
	)

	prefix := all[0][:1]
	selected := queryNames(t, dp, []string{prefix + "*"})

	require.NotEmpty(t, selected, "prefix %q selected nothing", prefix)
	require.Less(t, len(selected), len(all),
		"prefix %q selected the whole surface", prefix,
	)
	for _, name := range selected {
		require.True(t, strings.HasPrefix(name, prefix),
			"%q does not start with %q", name, prefix,
		)
	}
}

// An empty pattern list and an absent one are the same request here.
func TestCountersByTagsEmptyQueryMatchesEverything(t *testing.T) {
	dp := installQuerySurface(t)

	all := queryNames(t, dp, nil)
	require.NotEmpty(t, all)

	require.Equal(t, all, queryNames(t, dp, []string{}))
}

// Test_CountersByTags_PatternsCombineAsAlternatives verifies that disjoint
// patterns contribute all their matches to the combined result.
func Test_CountersByTags_PatternsCombineAsAlternatives(t *testing.T) {
	dp := installQuerySurface(t)

	all := queryNames(t, dp, nil)
	require.NotEmpty(t, all)

	exact := all[0]
	glob := "[!" + exact[:1] + "]*"

	onlyExact := queryNames(t, dp, []string{exact})
	onlyGlob := queryNames(t, dp, []string{glob})
	union := queryNames(t, dp, []string{exact, glob})

	require.NotEmpty(t, onlyExact, "exact name %q selected nothing", exact)
	require.NotEmpty(t, onlyGlob)
	require.NotContains(t, onlyGlob, exact)
	require.ElementsMatch(t, append(onlyExact, onlyGlob...), union)
}

// Test_CountersByTags_AcceptsLongExactNameList verifies that C reads retain
// support for more literal names than the RPC query limit.
func Test_CountersByTags_AcceptsLongExactNameList(t *testing.T) {
	dp := installQuerySurface(t)

	all := queryNames(t, dp, nil)
	require.Greater(t, len(all), queryLongListSize,
		"the surface must hold more counters than the RPC query limit",
	)

	seen := map[string]struct{}{}
	names := make([]string, 0)
	for _, name := range all {
		if _, dup := seen[name]; dup {
			continue
		}
		seen[name] = struct{}{}
		names = append(names, name)
	}
	real := len(names)

	for len(names) <= queryLongListSize {
		names = append(names, fmt.Sprintf("no_such_counter_%d", len(names)))
	}
	require.Greater(t, len(names), queryLongListSize)

	require.Equal(t, all, queryNames(t, dp, names),
		"a list of %d exact names (%d of them real) must select the "+
			"whole surface",
		len(names), real,
	)
}

// Test_CountersByTags_FoldsStoragesIntoGroups verifies that every
// matched storage's counters come back folded into one group stating
// that storage's tags once, so the surface's storage count fixes the
// group count and no two groups share a storage.
func Test_CountersByTags_FoldsStoragesIntoGroups(t *testing.T) {
	dp := installQuerySurface(t)

	groups, err := dp.read(nil, nil)
	require.NoError(t, err)

	require.Len(t, groups, 1)
	require.Len(t, groups[0], queryPipelineCount+1,
		"every storage must fold into exactly one group",
	)

	pipelines := map[string]struct{}{}
	devices := 0
	for _, group := range groups[0] {
		require.NotEmpty(t, group.Tags,
			"a group must state its storage's tags",
		)
		require.NotEmpty(t, group.Counters)

		switch tagValue(group.Tags, "kind") {
		case "pipeline":
			pipelines[tagValue(group.Tags, "pipeline")] = struct{}{}
		case "device":
			devices++
		}
	}
	require.Len(t, pipelines, queryPipelineCount,
		"each pipeline storage must appear as its own group",
	)
	require.Equal(t, 1, devices,
		"the device storage must appear as its own group",
	)
}

// tagValue returns the value a tag set carries for key, or an empty
// string when the key is absent.
func tagValue(tags []zone.CounterTag, key string) string {
	for _, tag := range tags {
		if tag.Key == key {
			return tag.Value
		}
	}
	return ""
}

// A query the matcher refuses fails the call rather than returning nothing.
func TestCountersByTagsRejectsBadQuery(t *testing.T) {
	dp := installQuerySurface(t)

	for _, tc := range []struct {
		name  string
		query []string
	}{
		{
			name:  "over the length limit",
			query: []string{strings.Repeat("a", queryPatternMaxLen+1)},
		},
		{name: "overlong pattern after catch-all", query: []string{"*", strings.Repeat("a", queryPatternMaxLen+1)}},
		{name: "embedded NUL", query: []string{"rx\x00*"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			groups, err := dp.read(nil, tc.query)
			require.Error(t, err)
			require.ErrorIs(t, err, cerrors.InvalidArgument)
			require.Nil(t, groups)
		})
	}
}

// tagFieldLen mirrors the fixed size of the C counter_tag key and value
// fields.
const tagFieldLen = 80

// A tag the fixed-size C fields cannot carry fails the call instead of
// being silently truncated into a predicate for a different tag set.
func TestCountersByTagsRejectsBadTag(t *testing.T) {
	dp := installQuerySurface(t)

	for _, tc := range []struct {
		name string
		tag  zone.CounterTag
	}{
		{
			name: "over-long key",
			tag:  zone.CounterTag{Key: strings.Repeat("k", tagFieldLen)},
		},
		{
			name: "over-long value",
			tag: zone.CounterTag{
				Key:   "device",
				Value: strings.Repeat("v", tagFieldLen),
			},
		},
		{
			name: "embedded NUL",
			tag:  zone.CounterTag{Key: "device", Value: "port0\x00x"},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			groups, err := dp.read([]zone.CounterTag{tc.tag}, nil)
			require.Error(t, err)
			require.ErrorIs(t, err, cerrors.InvalidArgument)
			require.Nil(t, groups)
		})
	}
}
