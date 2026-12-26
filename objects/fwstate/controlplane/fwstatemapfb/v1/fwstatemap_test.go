package fwstatemapfb_test

import (
	"math"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	fwstatemapfb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapfb/v1"
)

// Test_MapRequests_Name verifies that each selector fits the same native
// name buffer and identifies the field that failed validation.
func Test_MapRequests_Name(t *testing.T) {
	for _, tc := range []struct {
		name, value, message string
	}{
		{"empty name", "", " is required"},
		{"embedded NUL", "a\x00b", " must not contain NUL"},
		{"invalid UTF-8", "\xff", " must be valid UTF-8"},
		{"last usable byte", strings.Repeat("a", fwstatemapfb.MaxMapNameLen-1), ""},
		{"no room for NUL", strings.Repeat("é", 40), " must be shorter than 80 bytes"},
		{"overlong name", strings.Repeat("a", 200), " must be shorter than 80 bytes"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			create := fbtest.Receive(fwstatemapfb.NewCreateMapRequest(&fwstatemapfb.CreateMapRequestT{Name: tc.value}))
			remove := fbtest.Receive(fwstatemapfb.NewDeleteMapRequest(tc.value))
			stats := fbtest.Receive(fwstatemapfb.NewGetMapStatsRequest(tc.value))
			insert := fbtest.Receive(fwstatemapfb.NewInsertLayerRequest(&fwstatemapfb.InsertLayerRequestT{Name: tc.value}))
			entries := fbtest.Receive(fwstatemapfb.NewListEntriesRequest(&fwstatemapfb.ListEntriesRequestT{MapName: tc.value}))
			for _, err := range []error{create.Validate(), remove.Validate(), stats.Validate(), insert.Validate()} {
				if tc.message == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, "name"+tc.message)
				}
			}
			if tc.message == "" {
				require.NoError(t, entries.Validate())
			} else {
				require.EqualError(t, entries.Validate(), "map_name"+tc.message)
			}
		})
	}

	require.EqualError(t, (*fwstatemapfb.CreateMapRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*fwstatemapfb.DeleteMapRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*fwstatemapfb.GetMapStatsRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*fwstatemapfb.InsertLayerRequest)(nil).Validate(), "name is required")
	require.EqualError(t, (*fwstatemapfb.ListEntriesRequest)(nil).Validate(), "map_name is required")
}

// Test_MapRequests_Sizing verifies that creation and rotation enforce
// the same worker and index limits before narrowing either value.
func Test_MapRequests_Sizing(t *testing.T) {
	for _, tc := range []struct {
		name          string
		workers, size uint32
		message       string
	}{
		{"dataplane defaults", 0, 0, ""},
		{"maximum sizes", math.MaxUint16, 1 << 30, ""},
		{"worker overflow", 65536, 0, "worker_count 65536 exceeds maximum 65535"},
		{"index overflow", 1, 1<<30 + 1, "index_size 1073741825 must be in range 0..1073741824"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			create := fbtest.Receive(fwstatemapfb.NewCreateMapRequest(&fwstatemapfb.CreateMapRequestT{
				Name: "edge", WorkerCount: tc.workers, IndexSize: tc.size,
			}))
			insert := fbtest.Receive(fwstatemapfb.NewInsertLayerRequest(&fwstatemapfb.InsertLayerRequestT{
				Name: "edge", WorkerCount: tc.workers, IndexSize: tc.size,
			}))
			for _, err := range []error{create.Validate(), insert.Validate()} {
				if tc.message == "" {
					require.NoError(t, err)
				} else {
					require.EqualError(t, err, tc.message)
				}
			}
		})
	}
}

// Test_CreateMapRequest_Validate verifies that only supported table kinds
// and worker stashes large enough for a sync record can be published.
func Test_CreateMapRequest_Validate(t *testing.T) {
	for _, tc := range []struct {
		name    string
		kind    fwstatemapfb.Kind
		stash   uint64
		message string
	}{
		{"default IPv4 stash", fwstatemapfb.KindV4, 0, ""},
		{"one IPv6 record", fwstatemapfb.KindV6, 57, ""},
		{"maximum NAT64 stash", fwstatemapfb.KindNAT64, 1 << 20, ""},
		{"unknown kind", 3, 0, "kind unknown value 3"},
		{"short stash", fwstatemapfb.KindV4, 56, "stash_size 56 is below the minimum 57"},
		{"oversized stash", fwstatemapfb.KindV4, 1<<20 + 1, "stash_size 1048577 exceeds maximum allowed value 1048576"},
		{"full wire width", fwstatemapfb.KindV4, 1 << 32, "stash_size 4294967296 exceeds maximum allowed value 1048576"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := fbtest.Receive(fwstatemapfb.NewCreateMapRequest(&fwstatemapfb.CreateMapRequestT{
				Name: "edge", Kind: tc.kind, StashSize: tc.stash,
			}))
			if tc.message == "" {
				require.NoError(t, request.Validate())
			} else {
				require.EqualError(t, request.Validate(), tc.message)
			}
		})
	}
}

// Test_ListEntriesRequest_Validate verifies that only a backward walk
// accepts a negative cursor.
func Test_ListEntriesRequest_Validate(t *testing.T) {
	for _, tc := range []struct {
		name      string
		direction fwstatemapfb.Direction
		index     int64
		message   string
	}{
		{"unknown direction", 2, 0, "direction unknown value 2"},
		{"negative forward index", fwstatemapfb.DirectionFORWARD, -1, "index must not be negative for forward reads"},
		{"minimum forward index", fwstatemapfb.DirectionFORWARD, math.MinInt64, "index must not be negative for forward reads"},
		{"start forward", fwstatemapfb.DirectionFORWARD, 0, ""},
		{"start backward", fwstatemapfb.DirectionBACKWARD, 0, ""},
		{"end backward", fwstatemapfb.DirectionBACKWARD, -1, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			request := fbtest.Receive(fwstatemapfb.NewListEntriesRequest(&fwstatemapfb.ListEntriesRequestT{
				MapName: "edge", Direction: tc.direction, Index: tc.index,
			}))
			if tc.message == "" {
				require.NoError(t, request.Validate())
			} else {
				require.EqualError(t, request.Validate(), tc.message)
			}
		})
	}
}
