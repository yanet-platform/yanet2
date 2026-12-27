package route_test

import (
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	route "github.com/yanet-platform/yanet2/modules/route/controlplane"
	routefb "github.com/yanet-platform/yanet2/modules/route/controlplane/routefb/v1"
)

// mustRange parses both addresses and leaves family and order checks
// to the service.
func mustRange(t *testing.T, start, end string) *commonfb.IPRangeT {
	t.Helper()

	return &commonfb.IPRangeT{
		Start: commonfb.NewIPAddressFromAddr(netip.MustParseAddr(start)),
		End:   commonfb.NewIPAddressFromAddr(netip.MustParseAddr(end)),
	}
}

// rangeEntry builds a FIBEntry with no nexthops.
func rangeEntry(t *testing.T, start, end string) *routefb.FIBEntryT {
	t.Helper()

	return &routefb.FIBEntryT{Range: mustRange(t, start, end)}
}

// TestUpdateFIBInvalidRangesRejected verifies that a nil range, an inverted
// range, and a family-mismatched range are all rejected as InvalidArgument
// before reaching the backend.
func TestUpdateFIBInvalidRangesRejected(t *testing.T) {
	v4 := commonfb.NewIPAddressFromAddr(netip.MustParseAddr("10.0.0.1"))
	v6 := commonfb.NewIPAddressFromAddr(netip.MustParseAddr("2001:db8::1"))

	tests := []struct {
		name  string
		entry *routefb.FIBEntryT
	}{
		{
			name:  "nil range",
			entry: &routefb.FIBEntryT{},
		},
		{
			name: "inverted range",
			entry: &routefb.FIBEntryT{
				Range: &commonfb.IPRangeT{
					Start: commonfb.NewIPAddressFromAddr(netip.MustParseAddr("10.0.0.255")),
					End:   commonfb.NewIPAddressFromAddr(netip.MustParseAddr("10.0.0.0")),
				},
			},
		},
		{
			name: "family mismatch",
			entry: &routefb.FIBEntryT{
				Range: &commonfb.IPRangeT{Start: v4, End: v6},
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			backend := newFakeBackend()
			service := route.NewRouteService(backend)

			err := updateFIB(t, service, &routefb.UpdateFIBRequestT{
				ModuleName: "cfg",
				Entries:    []*routefb.FIBEntryT{test.entry},
			})
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.Empty(t, backend.calls)
		})
	}
}

// TestUpdateFIBPreservesOrder verifies that UpdateFIB forwards entries to the
// backend in the exact order the request carried, since order is a
// documented wire contract a sort or dedup would silently break.
func TestUpdateFIBPreservesOrder(t *testing.T) {
	backend := newFakeBackend()
	service := route.NewRouteService(backend)

	// Start addresses are strictly descending, so a sort of any kind (by
	// start, by end, or by range) would visibly reorder this input.
	entries := []*routefb.FIBEntryT{
		rangeEntry(t, "10.0.2.0", "10.0.2.255"),
		rangeEntry(t, "10.0.1.0", "10.0.1.255"),
		rangeEntry(t, "10.0.0.0", "10.0.0.255"),
	}
	wantStarts := []string{"10.0.2.0", "10.0.1.0", "10.0.0.0"}
	wantEnds := []string{"10.0.2.255", "10.0.1.255", "10.0.0.255"}

	err := updateFIB(t, service, &routefb.UpdateFIBRequestT{
		ModuleName: "cfg",
		Entries:    entries,
	})
	require.NoError(t, err)
	require.Len(t, backend.newFIBCalls, 1)

	got := backend.newFIBCalls[0].entries
	require.Len(t, got, len(wantStarts))
	for idx := range wantStarts {
		gotStart, gotEnd := got[idx].Start, got[idx].End
		require.Equal(t, wantStarts[idx], gotStart.String(), "entry %d start", idx)
		require.Equal(t, wantEnds[idx], gotEnd.String(), "entry %d end", idx)
	}
}
