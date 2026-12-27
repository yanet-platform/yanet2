package fwstatemap_test

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	fwstatemap "github.com/yanet-platform/yanet2/objects/fwstate/controlplane"
	fwstatemapfb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapfb/v1"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
)

// newMapService returns a map service publishing through the agent
// "fwstate", attached with an agent of the memory limit, 16 MB by default,
// to a one-worker dataplane that loads every map type.
func newMapService(t *testing.T, options ...fwstatemap.MapOption) (*fwstatemap.FWStateMapService, *nativetest.Dataplane) {
	t.Helper()
	return newMapServiceSized(t, 16*datasize.MB, options...)
}

// newMapServiceSized is newMapService with an agent of the memory limit.
func newMapServiceSized(t *testing.T, agentMemory datasize.ByteSize, options ...fwstatemap.MapOption) (*fwstatemap.FWStateMapService, *nativetest.Dataplane) {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(64 * datasize.MB),
		ObjectTypes: []string{"fwstate_map_v4", "fwstate_map_v6", "nat64state_map"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "fwstate", uint64(agentMemory))
	require.NoError(t, err)
	options = append(options, fwstatemap.WithUpdateOptions(cpconfig.WithDelivery(dataplane.Deliver)))
	return fwstatemap.NewFWStateMapService(owner, options...), dataplane
}

// createRequest returns the map settings as decoded by the gRPC codec.
func createRequest(request *fwstatemapfb.CreateMapRequestT) *fwstatemapfb.CreateMapRequest {
	return fbtest.Receive(fwstatemapfb.NewCreateMapRequest(request))
}

// insertRequest returns the layer settings as decoded by the gRPC codec.
func insertRequest(request *fwstatemapfb.InsertLayerRequestT) *fwstatemapfb.InsertLayerRequest {
	return fbtest.Receive(fwstatemapfb.NewInsertLayerRequest(request))
}

// entriesRequest returns the page cursor as decoded by the gRPC codec.
func entriesRequest(request *fwstatemapfb.ListEntriesRequestT) *fwstatemapfb.ListEntriesRequest {
	return fbtest.Receive(fwstatemapfb.NewListEntriesRequest(request))
}

// TestValidateWorkerCount verifies that effective zero worker counts are
// rejected and representable positive worker counts are accepted.
func TestValidateWorkerCount(t *testing.T) {
	cases := []struct {
		name        string
		workerCount uint32
		wantErr     bool
		wantCode    codes.Code
	}{
		{
			name:        "zero rejected",
			workerCount: 0,
			wantErr:     true,
			wantCode:    codes.InvalidArgument,
		},
		{
			name:        "valid value passes",
			workerCount: 1,
			wantErr:     false,
		},
		{
			name:        "max uint16 passes",
			workerCount: 65535,
			wantErr:     false,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			err := fwstatemap.ValidateWorkerCount(tc.workerCount)
			if !tc.wantErr {
				require.NoError(t, err)
				return
			}
			require.Error(t, err)
			require.Equal(t, tc.wantCode, status.Code(err))
		})
	}
}

// TestClampBatchSize verifies the default-substitution and clamping
// behaviour of ClampBatchSize.
func TestClampBatchSize(t *testing.T) {
	cases := []struct {
		name string
		in   uint32
		want uint32
	}{
		{name: "zero defaults", in: 0, want: fwstatemap.DefaultListEntriesBatchSize},
		{name: "small passes", in: 1, want: 1},
		{name: "mid passes", in: 500, want: 500},
		{name: "max clamped", in: 1_000_000, want: fwstatemap.MaxListEntriesBatchSize},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, fwstatemap.ClampBatchSize(tc.in))
		})
	}
}

// TestResolveCreateWorkerCount verifies that the per-worker sizing is derived from, and matched against, the dataplane worker count.
func TestResolveCreateWorkerCount(t *testing.T) {
	dpCount := func() uint32 { return 4 }

	cases := []struct {
		name         string
		workerCount  uint32
		dpWorkerFunc func() uint32
		want         uint16
		wantErr      bool
	}{
		{
			name:        "zero derives the dataplane count",
			workerCount: 0, dpWorkerFunc: dpCount, want: 4,
		},
		{
			name:        "matching explicit value passes",
			workerCount: 4, dpWorkerFunc: dpCount, want: 4,
		},
		{
			name:        "mismatching explicit value rejected",
			workerCount: 1, dpWorkerFunc: dpCount, wantErr: true,
		},
		{
			name:        "above dataplane count rejected",
			workerCount: 8, dpWorkerFunc: dpCount, wantErr: true,
		},
		{
			name:        "agentless zero still rejected",
			workerCount: 0, dpWorkerFunc: nil, wantErr: true,
		},
		{
			name:        "agentless explicit value passes",
			workerCount: 2, dpWorkerFunc: nil, want: 2,
		},
		{
			name:        "agentless out of range rejected",
			workerCount: 65536, dpWorkerFunc: nil, wantErr: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := fwstatemap.ResolveCreateWorkerCount(tc.workerCount, tc.dpWorkerFunc)
			if !tc.wantErr {
				require.NoError(t, err)
				require.Equal(t, tc.want, got)
				return
			}
			require.Error(t, err)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
		})
	}
}

// Test_FWStateMapSizingLimits_MatchDataplane verifies that request sizing
// limits equal the bounds the map build takes.
func Test_FWStateMapSizingLimits_MatchDataplane(t *testing.T) {
	require.Equal(t, uint64(fwstatemapshm.MinStashSize), uint64(fwstatemapfb.MinStashSize))
	require.Equal(t, uint64(fwstatemapshm.MaxStashSize), uint64(fwstatemapfb.MaxStashSize))
	require.Equal(t, uint32(statemap.MaxIndexSize), fwstatemapfb.MaxIndexSize)
}

// Test_FWStateMapService_CreateMap_AcceptsStashSizeBounds verifies that the
// service creates maps with a zero stash size and with the smallest and
// largest accepted sizes; the stored sizes are checked by the map object
// tests.
func Test_FWStateMapService_CreateMap_AcceptsStashSizeBounds(t *testing.T) {
	svc, _ := newMapService(t)
	cases := []struct {
		name string
		kind fwstatemapfb.Kind
		size uint64
	}{
		{name: "zero selects the default", kind: fwstatemapfb.KindV4, size: 0},
		{name: "one record", kind: fwstatemapfb.KindV6, size: fwstatemapfb.MinStashSize},
		{name: "maximum", kind: fwstatemapfb.KindV4, size: fwstatemapfb.MaxStashSize},
	}
	for idx, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := svc.CreateMap(t.Context(), createRequest(&fwstatemapfb.CreateMapRequestT{
				Name:      fmt.Sprintf("stash-%d", idx),
				Kind:      tc.kind,
				IndexSize: 1024,
				StashSize: tc.size,
			}))
			require.NoError(t, err)
		})
	}
}

// Test_MapLabeler_MapRequests verifies that the cursor and management
// operations label the same map while a listing remains unscoped.
func Test_MapLabeler_MapRequests(t *testing.T) {
	for _, request := range []any{
		createRequest(&fwstatemapfb.CreateMapRequestT{Name: "edge"}),
		fbtest.Receive(fwstatemapfb.NewDeleteMapRequest("edge")),
		fbtest.Receive(fwstatemapfb.NewGetMapStatsRequest("edge")),
		insertRequest(&fwstatemapfb.InsertLayerRequestT{Name: "edge"}),
		entriesRequest(&fwstatemapfb.ListEntriesRequestT{MapName: "edge"}),
	} {
		require.Equal(t, metrics.Labels{"map": "edge"}, fwstatemap.MapLabeler("", request))
	}
	require.Nil(t, fwstatemap.MapLabeler("", fbtest.Receive(fwstatemapfb.NewListMapsRequest())))
}

// recordingReclaimer is a MapLayerReclaimer test double that records
// unlink and free calls so stale-layer reclamation can be asserted
// without a live shared-memory handle.
type recordingReclaimer struct {
	mu        sync.Mutex
	unlinkAt  []uint64
	freeCalls int
	onUnlink  func()
	onFree    func()
}

func (m *recordingReclaimer) UnlinkStaleLayers(now uint64) {
	m.mu.Lock()
	m.unlinkAt = append(m.unlinkAt, now)
	m.mu.Unlock()
	if m.onUnlink != nil {
		m.onUnlink()
	}
}

func (m *recordingReclaimer) FreeStaleLayers() {
	m.mu.Lock()
	m.freeCalls++
	m.mu.Unlock()
	if m.onFree != nil {
		m.onFree()
	}
}

func (m *recordingReclaimer) unlinkCalls() []uint64 {
	m.mu.Lock()
	defer m.mu.Unlock()
	return append([]uint64(nil), m.unlinkAt...)
}

func (m *recordingReclaimer) frees() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.freeCalls
}

// recordingBarrier captures generation-barrier invocations so the RCU
// grace periods around layer unlink can be asserted without a live
// agent. invoke returns the error at the matching index of errs (nil
// for missing entries), letting tests fail only the pre- or post-unlink
// barrier.
type recordingBarrier struct {
	mu    sync.Mutex
	calls int
	errs  []error
}

func (m *recordingBarrier) invoke(*fwstatemapshm.Map) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.calls++
	if m.calls-1 < len(m.errs) {
		return m.errs[m.calls-1]
	}
	return nil
}

func (m *recordingBarrier) count() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.calls
}

// TestReclaimStaleLayersBarrierOrder verifies that the rotation grace
// barrier precedes the unlink decision and the release barrier elapses
// between unlink and free.
//
// Regression guards for lost updates and a use-after-free: a worker
// that loaded the previous head can still be mid-fwtable_insert on it,
// before its deadline is visible — unlinking by that snapshot parks a
// layer the worker then completes into, silently losing the state. And
// the fwmap layer chain is shared memory walked across all config
// generations for fallback lookups, so a worker can be mid-walk on a
// just-unlinked layer at the moment UnlinkStaleLayers parks it; freeing
// before the grace period would release memory a worker still reads.
func TestReclaimStaleLayersBarrierOrder(t *testing.T) {
	var eventsMu sync.Mutex
	var events []string
	record := func(event string) {
		eventsMu.Lock()
		events = append(events, event)
		eventsMu.Unlock()
	}

	reclaimer := &recordingReclaimer{
		onUnlink: func() { record("unlink") },
		onFree:   func() { record("free") },
	}

	svc := fwstatemap.NewFWStateMapServiceForTest(func(*fwstatemapshm.Map) error {
		record("barrier")
		return nil
	})

	svc.ReclaimStaleLayers(reclaimer, nil, 1)

	require.Equal(t, []uint64{1}, reclaimer.unlinkCalls(), "unlink must receive the reclaim time")
	eventsMu.Lock()
	require.Equal(
		t,
		[]string{"barrier", "unlink", "barrier", "free"},
		events,
		"a barrier must wait out in-flight inserts before unlink, and free must follow the post-unlink barrier",
	)
	eventsMu.Unlock()
}

// TestReclaimStaleLayersGraceBarrierFailureSkipsUnlink verifies that a
// failed grace barrier leaves every layer on the active chain: deciding
// expiry while a worker is still mid-insert into the previous head
// could unlink a layer that insert is about to complete into.
func TestReclaimStaleLayersGraceBarrierFailureSkipsUnlink(t *testing.T) {
	reclaimer := &recordingReclaimer{}
	barrier := &recordingBarrier{errs: []error{errors.New("generation barrier failed")}}

	svc := fwstatemap.NewFWStateMapServiceForTest(barrier.invoke)

	svc.ReclaimStaleLayers(reclaimer, nil, 1)

	require.Empty(t, reclaimer.unlinkCalls(), "unlink must not run when the grace barrier fails")
	require.Equal(t, 1, barrier.count())
	require.Equal(t, 0, reclaimer.frees())
}

// TestReclaimStaleLayersBarrierFailureRetainsLayers verifies that a
// failed post-unlink barrier leaves the parked layers allocated.
//
// Freeing after a failed barrier could release memory a worker still
// walks; the layers must survive for a later round with a successful
// barrier.
func TestReclaimStaleLayersBarrierFailureRetainsLayers(t *testing.T) {
	reclaimer := &recordingReclaimer{}
	barrier := &recordingBarrier{
		errs: []error{nil, errors.New("generation barrier failed")},
	}

	svc := fwstatemap.NewFWStateMapServiceForTest(barrier.invoke)

	svc.ReclaimStaleLayers(reclaimer, nil, 1)

	require.Equal(t, []uint64{1}, reclaimer.unlinkCalls(), "unlink runs after a successful grace barrier")
	require.Equal(t, 2, barrier.count(), "the grace barrier succeeds and the release barrier fails")
	require.Equal(t, 0, reclaimer.frees(), "parked layers must be retained when the release barrier fails")
}

// TestListMapsEmpty verifies that a fresh service reports no maps.
func TestListMapsEmpty(t *testing.T) {
	svc := fwstatemap.NewFWStateMapServiceForTest(nil)

	resp, err := svc.ListMaps(t.Context(), fbtest.Receive(fwstatemapfb.NewListMapsRequest()))
	require.NoError(t, err)
	require.Zero(t, fbtest.Receive(resp).MapsLength())
}

// TestDeleteMapNotFound verifies that deleting a missing map returns
// NotFound without touching the agent.
func TestDeleteMapNotFound(t *testing.T) {
	svc := fwstatemap.NewFWStateMapServiceForTest(nil)

	_, err := svc.DeleteMap(t.Context(), fbtest.Receive(fwstatemapfb.NewDeleteMapRequest("absent")))
	require.Error(t, err)
	require.Equal(t, codes.NotFound, status.Code(err))
}

// TestListMapsConcurrent verifies that concurrent ListMaps calls on a
// fresh service do not race.
func TestListMapsConcurrent(t *testing.T) {
	svc := fwstatemap.NewFWStateMapServiceForTest(nil)

	group := errgroup.Group{}
	for range 50 {
		group.Go(func() error {
			resp, err := svc.ListMaps(t.Context(), fbtest.Receive(fwstatemapfb.NewListMapsRequest()))
			if err != nil {
				return err
			}
			require.Zero(t, fbtest.Receive(resp).MapsLength())
			return nil
		})
	}
	require.NoError(t, group.Wait())
}

// TestListEntriesEmptyMapTerminates verifies that both dump directions end
// on an empty map and that a zero backward cursor starts at the upper bound.
func TestListEntriesEmptyMapTerminates(t *testing.T) {
	svc, _ := newMapService(t)
	_, err := svc.CreateMap(t.Context(), createRequest(&fwstatemapfb.CreateMapRequestT{
		Name:             "empty-v4",
		Kind:             fwstatemapfb.KindV4,
		IndexSize:        1024,
		ExtraBucketCount: 64,
	}))
	require.NoError(t, err)

	for _, tc := range []struct {
		name      string
		direction fwstatemapfb.Direction
		wantIndex int64
	}{
		{
			name:      "backward starts at upper cursor bound",
			direction: fwstatemapfb.DirectionBACKWARD,
			wantIndex: math.MaxInt64,
		},
		{name: "forward starts at zero", direction: fwstatemapfb.DirectionFORWARD},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, err := svc.ListEntries(t.Context(), entriesRequest(&fwstatemapfb.ListEntriesRequestT{
				MapName:   "empty-v4",
				Direction: tc.direction,
				BatchSize: 10,
				Index:     0,
			}))
			require.NoError(t, err)
			batch := fbtest.Receive(resp)
			require.Zero(t, batch.EntriesLength())
			require.False(t, batch.HasMore())
			require.Equal(t, tc.wantIndex, batch.Index())
		})
	}
}

// Test_FWStateMapService_ListMaps_CarriesEachMapsKind verifies that the
// listing names each map's kind, so callers can scope a name to a kind
// without a per-map lookup.
func Test_FWStateMapService_ListMaps_CarriesEachMapsKind(t *testing.T) {
	svc, _ := newMapService(t)
	expected := map[string]fwstatemapfb.Kind{
		"kinds-v4":    fwstatemapfb.KindV4,
		"kinds-v6":    fwstatemapfb.KindV6,
		"kinds-nat64": fwstatemapfb.KindNAT64,
	}
	for name, kind := range expected {
		_, err := svc.CreateMap(t.Context(), createRequest(&fwstatemapfb.CreateMapRequestT{
			Name:             name,
			Kind:             kind,
			IndexSize:        1024,
			ExtraBucketCount: 64,
		}))
		require.NoError(t, err)
	}

	resp, err := svc.ListMaps(t.Context(), fbtest.Receive(fwstatemapfb.NewListMapsRequest()))
	require.NoError(t, err)
	listing := fbtest.Receive(resp)
	require.NoError(t, listing.Validate())
	require.Equal(t, len(expected), listing.MapsLength())
	actual := map[string]fwstatemapfb.Kind{}
	for idx := range listing.MapsLength() {
		actual[string(listing.Maps(idx))] = listing.Kinds(idx)
	}
	require.Equal(t, expected, actual)
}

// Test_FWStateMapService_MetricsExposesGRPCSeries verifies that the map
// service's metrics collection returns the gRPC series its interceptor
// records, labelled with the map service's own service name.
func Test_FWStateMapService_MetricsExposesGRPCSeries(t *testing.T) {
	svc := fwstatemap.NewFWStateMapService(
		nil,
		fwstatemap.WithMetrics(fwstatemap.NewMetricsFactory()),
	)
	interceptor := svc.UnaryServerInterceptor()
	require.NotNil(t, interceptor)

	info := &grpc.UnaryServerInfo{
		FullMethod: "/" + fwstatemap.ServiceName + "/ListMaps",
	}
	handler := func(ctx context.Context, req any) (any, error) {
		return svc.ListMaps(ctx, req.(*fwstatemapfb.ListMapsRequest))
	}
	_, err := interceptor(t.Context(), fbtest.Receive(fwstatemapfb.NewListMapsRequest()), info, handler)
	require.NoError(t, err)

	collected, err := svc.Metrics()
	require.NoError(t, err)

	var started *metrics.Sample
	for _, metric := range collected {
		if metric.Name == "grpc_server_started_total" {
			started = &metric
		}
	}
	require.NotNil(t, started, "map service metrics must include the gRPC started counter")

	serviceLabel := ""
	for _, label := range started.Labels {
		if label.Name == "grpc_service" {
			serviceLabel = label.Value
		}
	}
	require.Equal(t, fwstatemap.ServiceName, serviceLabel)
}

// Test_FWStateMapService_ListEntriesWithoutInstanceTime verifies that a
// listing is refused while the instance has published no time.
//
// Every entry a listing returns is labelled with whether it has expired,
// and that label is derived from the instance's clock. Answering without
// one would report every entry as live, expired ones included.
func Test_FWStateMapService_ListEntriesWithoutInstanceTime(t *testing.T) {
	svc, dataplane := newMapService(t)
	// Wind the instance back to where a worker that has never run leaves
	// it, which is how it reports having no time at all.
	require.NoError(t, dataplane.SetTime(time.Unix(0, 0)))
	_, err := svc.CreateMap(t.Context(), createRequest(&fwstatemapfb.CreateMapRequestT{
		Name:             "no-time-list-v4",
		Kind:             fwstatemapfb.KindV4,
		IndexSize:        1024,
		ExtraBucketCount: 64,
	}))
	require.NoError(t, err)

	_, err = svc.ListEntries(t.Context(), entriesRequest(&fwstatemapfb.ListEntriesRequestT{
		MapName:   "no-time-list-v4",
		Direction: fwstatemapfb.DirectionFORWARD,
		BatchSize: 10,
	}))
	require.Equal(t, codes.Unavailable, status.Code(err))
}

// Test_FWStateMapService_MetricsOmitLifetimeWithoutInstanceTime verifies
// that the remaining-lifetime gauge is left out while the instance has
// published no time, and that the rest of the set is still exported.
//
// The furthest deadline in a map is on the instance's clock. With no time
// from that clock there is nothing to measure it against, and a zero would
// read on a dashboard as an expiry that has already happened.
func Test_FWStateMapService_MetricsOmitLifetimeWithoutInstanceTime(t *testing.T) {
	svc, dataplane := newMapService(t)
	// Wind the instance back to where a worker that has never run leaves
	// it, which is how it reports having no time at all.
	require.NoError(t, dataplane.SetTime(time.Unix(0, 0)))
	_, err := svc.CreateMap(t.Context(), createRequest(&fwstatemapfb.CreateMapRequestT{
		Name:             "no-time-v4",
		Kind:             fwstatemapfb.KindV4,
		IndexSize:        1024,
		ExtraBucketCount: 64,
	}))
	require.NoError(t, err)

	collected, err := svc.Metrics()
	require.NoError(t, err)

	gauges := map[string]metrics.Sample{}
	for _, metric := range collected {
		gauges[metric.Name] = metric
	}
	require.NotContains(t, gauges, "fwstate_max_deadline_ns",
		"a lifetime must not be reported without a clock to measure it")
	require.Contains(t, gauges, "fwstate_total_elements",
		"the rest of the gauge set must still be exported")
}

// Test_FWStateMapService_MetricsEmitPerMapGauges verifies that the map
// service's metrics collection exports the table-statistics gauge set
// for every table of every live map, labelled with the map's name and the
// table's address family.
func Test_FWStateMapService_MetricsEmitPerMapGauges(t *testing.T) {
	svc, _ := newMapService(t)
	_, err := svc.CreateMap(t.Context(), createRequest(&fwstatemapfb.CreateMapRequestT{
		Name:             "gauges-v4",
		Kind:             fwstatemapfb.KindV4,
		IndexSize:        1024,
		ExtraBucketCount: 64,
	}))
	require.NoError(t, err)

	collected, err := svc.Metrics()
	require.NoError(t, err)

	gauges := map[string]metrics.Sample{}
	for _, metric := range collected {
		gauges[metric.Name] = metric
	}
	for _, name := range []string{
		"fwstate_index_size",
		"fwstate_extra_bucket_count",
		"fwstate_max_chain_length",
		"fwstate_layer_count",
		"fwstate_total_elements",
		"fwstate_max_deadline_ns",
		"fwstate_memory_bytes",
	} {
		require.Contains(t, gauges, name, "the per-map gauge set must include %s", name)
	}

	labels := map[string]string{}
	for _, label := range gauges["fwstate_total_elements"].Labels {
		labels[label.Name] = label.Value
	}
	require.Equal(t, "gauges-v4", labels["map"])
	require.Equal(t, "ipv4", labels["af"])
}

// Test_FWStateMapService_ReportsRefusalStatuses verifies that a map
// request the real backend refuses reports the status of the refusal's
// kind and leaves the published maps as they were: overflow buckets beyond
// a chunk and a layer the map does not have as an invalid argument, an
// exhausted agent as exhausted resources.
func Test_FWStateMapService_ReportsRefusalStatuses(t *testing.T) {
	svc, _ := newMapServiceSized(t, 4*datasize.MB)
	_, err := svc.CreateMap(t.Context(), createRequest(&fwstatemapfb.CreateMapRequestT{
		Name: "kept", Kind: fwstatemapfb.KindV4, IndexSize: 1024, ExtraBucketCount: 64,
	}))
	require.NoError(t, err)

	cases := []struct {
		name string
		call func() error
		code codes.Code
	}{
		{
			name: "create with overflow buckets beyond a chunk",
			call: func() error {
				_, err := svc.CreateMap(t.Context(), createRequest(&fwstatemapfb.CreateMapRequestT{
					Name: "refused", Kind: fwstatemapfb.KindV4, IndexSize: 1024, ExtraBucketCount: 1<<20 + 1,
				}))
				return err
			},
			code: codes.InvalidArgument,
		},
		{
			name: "create beyond the agent's memory",
			call: func() error {
				_, err := svc.CreateMap(t.Context(), createRequest(&fwstatemapfb.CreateMapRequestT{
					Name: "refused", Kind: fwstatemapfb.KindV6,
				}))
				return err
			},
			code: codes.ResourceExhausted,
		},
		{
			name: "insert with overflow buckets beyond a chunk",
			call: func() error {
				_, err := svc.InsertLayer(t.Context(), insertRequest(&fwstatemapfb.InsertLayerRequestT{
					Name: "kept", IndexSize: 1024, ExtraBucketCount: 1<<20 + 1,
				}))
				return err
			},
			code: codes.InvalidArgument,
		},
		{
			name: "insert beyond the agent's memory",
			call: func() error {
				_, err := svc.InsertLayer(t.Context(), insertRequest(&fwstatemapfb.InsertLayerRequestT{Name: "kept"}))
				return err
			},
			code: codes.ResourceExhausted,
		},
		{
			name: "entries of a layer the map does not have",
			call: func() error {
				_, err := svc.ListEntries(t.Context(), entriesRequest(&fwstatemapfb.ListEntriesRequestT{
					MapName: "kept", Direction: fwstatemapfb.DirectionFORWARD, LayerIndex: 1,
				}))
				return err
			},
			code: codes.InvalidArgument,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.code, status.Code(tc.call()))

			maps, err := svc.ListMaps(t.Context(), fbtest.Receive(fwstatemapfb.NewListMapsRequest()))
			require.NoError(t, err)
			listing := fbtest.Receive(maps)
			require.Equal(t, 1, listing.MapsLength())
			require.Equal(t, "kept", string(listing.Maps(0)))
			stats, err := svc.GetMapStats(t.Context(), fbtest.Receive(fwstatemapfb.NewGetMapStatsRequest("kept")))
			require.NoError(t, err)
			require.Equal(t, uint32(1), fbtest.Receive(stats).Stats(nil).LayerCount())
		})
	}
}

// createMapAsServed creates a map as the gateway does, the request
// validation ahead of the handler, and returns the status the caller would
// see.
func createMapAsServed(
	t *testing.T,
	svc *fwstatemap.FWStateMapService,
	request *fwstatemapfb.CreateMapRequest,
) error {
	t.Helper()

	_, err := xgrpc.ValidateUnaryInterceptor()(
		t.Context(),
		request,
		&grpc.UnaryServerInfo{},
		func(ctx context.Context, message any) (any, error) {
			return svc.CreateMap(ctx, message.(*fwstatemapfb.CreateMapRequest))
		},
	)
	return err
}

// Test_FWStateMapService_CreateMap_NAT64KindPassesRequestValidation
// verifies that a create of a nat64 map reaches the handler through the
// request validation every server chains ahead of it, while a kind outside
// the enum is still refused there.
func Test_FWStateMapService_CreateMap_NAT64KindPassesRequestValidation(t *testing.T) {
	svc, _ := newMapService(t)

	require.NoError(t, createMapAsServed(t, svc, createRequest(&fwstatemapfb.CreateMapRequestT{
		Name:             "sessions",
		Kind:             fwstatemapfb.KindNAT64,
		IndexSize:        1024,
		ExtraBucketCount: 64,
	})))

	err := createMapAsServed(t, svc, createRequest(&fwstatemapfb.CreateMapRequestT{
		Name: "another",
		Kind: fwstatemapfb.Kind(3),
	}))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
}

// Test_FWStateMapService_CreateMap_OutOfMemoryIsResourceExhausted verifies
// that a map the agent's zone has no room for is refused with
// ResourceExhausted, whatever its kind, for a client to tell capacity from
// a defect.
func Test_FWStateMapService_CreateMap_OutOfMemoryIsResourceExhausted(t *testing.T) {
	// An index of so many buckets outgrows the agent's zone.
	svc, _ := newMapServiceSized(t, 16*datasize.MB)

	for _, kind := range []fwstatemapfb.Kind{
		fwstatemapfb.KindV4,
		fwstatemapfb.KindV6,
		fwstatemapfb.KindNAT64,
	} {
		err := createMapAsServed(t, svc, createRequest(&fwstatemapfb.CreateMapRequestT{
			Name:      "huge-" + kind.String(),
			Kind:      kind,
			IndexSize: 1 << 24,
		}))
		require.Equal(t, codes.ResourceExhausted, status.Code(err), "%v", kind)
	}
}

// newNAT64MapService provides a map service with one small nat64 map
// created, on a dataplane that has published a time.
func newNAT64MapService(t *testing.T) (*fwstatemap.FWStateMapService, *nativetest.Dataplane) {
	t.Helper()

	svc, dataplane := newMapService(t)
	require.NoError(t, dataplane.SetTime(time.Unix(1, 0)))
	require.NoError(t, createMapAsServed(t, svc, createRequest(&fwstatemapfb.CreateMapRequestT{
		Name:             "sessions",
		Kind:             fwstatemapfb.KindNAT64,
		IndexSize:        1024,
		ExtraBucketCount: 64,
	})))
	return svc, dataplane
}

// Test_FWStateMapService_GetMapStats_ReportsBothTablesOfANAT64Map verifies
// that the statistics of a nat64 map describe its lan table in stats and
// its wan table in wan_stats, each of the layer a rotation left at their
// head.
//
// The rotation reclaims the drained first layer of both tables, so one
// layer remains in each. The two tables are told apart by their size: the
// lan key carries two IPv6 addresses and the wan key two IPv4 ones.
func Test_FWStateMapService_GetMapStats_ReportsBothTablesOfANAT64Map(t *testing.T) {
	svc, _ := newNAT64MapService(t)

	_, err := svc.InsertLayer(t.Context(), insertRequest(&fwstatemapfb.InsertLayerRequestT{
		Name:             "sessions",
		IndexSize:        2048,
		ExtraBucketCount: 128,
	}))
	require.NoError(t, err)

	resp, err := svc.GetMapStats(t.Context(), fbtest.Receive(fwstatemapfb.NewGetMapStatsRequest("sessions")))
	require.NoError(t, err)
	response := fbtest.Receive(resp)
	for name, stats := range map[string]*fwstatemapfb.MapStats{
		"stats": response.Stats(nil), "wan_stats": response.WanStats(nil),
	} {
		require.Equal(t, uint32(2048), stats.IndexSize(), name)
		require.Equal(t, uint32(1), stats.LayerCount(), name)
	}
	require.Greater(
		t,
		response.Stats(nil).MemoryUsed(),
		response.WanStats(nil).MemoryUsed(),
		"stats must describe the lan table and wan_stats the wan one",
	)
}

// Test_FWStateMapService_GetMapStats_LeavesTheSecondTableUnsetForOneFamily
// verifies that a map of one address family reports no wan table.
func Test_FWStateMapService_GetMapStats_LeavesTheSecondTableUnsetForOneFamily(t *testing.T) {
	svc, _ := newMapService(t)
	_, err := svc.CreateMap(t.Context(), createRequest(&fwstatemapfb.CreateMapRequestT{
		Name:             "states-v4",
		Kind:             fwstatemapfb.KindV4,
		IndexSize:        1024,
		ExtraBucketCount: 64,
	}))
	require.NoError(t, err)

	resp, err := svc.GetMapStats(t.Context(), fbtest.Receive(fwstatemapfb.NewGetMapStatsRequest("states-v4")))
	require.NoError(t, err)
	response := fbtest.Receive(resp)
	stats := response.Stats(nil)
	require.Equal(t, uint32(1024), stats.IndexSize())
	require.Equal(t, uint32(64), stats.ExtraBucketCount())
	require.Equal(t, uint32(1), stats.LayerCount())
	require.Zero(t, stats.StaleLayerCount())
	require.Zero(t, stats.TotalElements())
	require.Zero(t, stats.MaxDeadline())
	require.Positive(t, stats.MemoryUsed())
	require.NotEmpty(t, stats.Note())
	require.Nil(t, response.WanStats(nil))
}

// Test_FWStateMapService_ListEntries_RefusesANAT64Map verifies that the
// entry cursor, which reads firewall state, refuses a nat64 map as a
// failed precondition.
func Test_FWStateMapService_ListEntries_RefusesANAT64Map(t *testing.T) {
	svc, _ := newNAT64MapService(t)

	_, err := svc.ListEntries(t.Context(), entriesRequest(&fwstatemapfb.ListEntriesRequestT{
		MapName:   "sessions",
		Direction: fwstatemapfb.DirectionFORWARD,
		BatchSize: 10,
	}))
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Contains(t, status.Convert(err).Message(), "sessions")
}

// Test_FWStateMapService_ListEntries_RefusesANAT64MapWithoutInstanceTime
// verifies that a nat64 map is refused as a failed precondition while the
// instance has published no time as well.
//
// The refusal is the map's own and needs no clock.
func Test_FWStateMapService_ListEntries_RefusesANAT64MapWithoutInstanceTime(t *testing.T) {
	svc, dataplane := newNAT64MapService(t)
	// Wind the instance back to where a worker that has never run leaves
	// it, which is how it reports having no time at all.
	require.NoError(t, dataplane.SetTime(time.Unix(0, 0)))

	_, err := svc.ListEntries(t.Context(), entriesRequest(&fwstatemapfb.ListEntriesRequestT{
		MapName:   "sessions",
		Direction: fwstatemapfb.DirectionFORWARD,
		BatchSize: 10,
	}))
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
}

// Test_FWStateMapService_ListEntries_UnknownMap verifies that a listing of
// a map the service does not hold is refused as not found, with no clock
// published as well.
func Test_FWStateMapService_ListEntries_UnknownMap(t *testing.T) {
	svc, dataplane := newMapService(t)
	// Wind the instance back to where a worker that has never run leaves
	// it, which is how it reports having no time at all.
	require.NoError(t, dataplane.SetTime(time.Unix(0, 0)))

	_, err := svc.ListEntries(t.Context(), entriesRequest(&fwstatemapfb.ListEntriesRequestT{
		MapName:   "no-such-map",
		Direction: fwstatemapfb.DirectionFORWARD,
		BatchSize: 10,
	}))
	require.Equal(t, codes.NotFound, status.Code(err))
}

// Test_FWStateMapService_MetricsEmitBothTablesOfANAT64Map verifies that a
// nat64 map exports one gauge set per table, each under the address family
// its keys are of.
func Test_FWStateMapService_MetricsEmitBothTablesOfANAT64Map(t *testing.T) {
	svc, _ := newNAT64MapService(t)

	collected, err := svc.Metrics()
	require.NoError(t, err)

	var families []string
	for _, metric := range collected {
		if metric.Name != "fwstate_index_size" {
			continue
		}
		labels := map[string]string{}
		for _, label := range metric.Labels {
			labels[label.Name] = label.Value
		}
		require.Equal(t, "sessions", labels["map"])
		families = append(families, labels["af"])
	}
	require.ElementsMatch(t, []string{"ipv4", "ipv6"}, families)
}

// Test_FWStateMapService_MetricsNameTheFamilyOfAV6Map verifies that a map
// of the IPv6 family exports its gauges under that family.
func Test_FWStateMapService_MetricsNameTheFamilyOfAV6Map(t *testing.T) {
	svc, _ := newMapService(t)
	_, err := svc.CreateMap(t.Context(), createRequest(&fwstatemapfb.CreateMapRequestT{
		Name:             "gauges-v6",
		Kind:             fwstatemapfb.KindV6,
		IndexSize:        1024,
		ExtraBucketCount: 64,
	}))
	require.NoError(t, err)

	collected, err := svc.Metrics()
	require.NoError(t, err)

	var families []string
	for _, metric := range collected {
		if metric.Name != "fwstate_index_size" {
			continue
		}
		labels := map[string]string{}
		for _, label := range metric.Labels {
			labels[label.Name] = label.Value
		}
		require.Equal(t, "gauges-v6", labels["map"])
		families = append(families, labels["af"])
	}
	require.Equal(t, []string{"ipv6"}, families)
}
