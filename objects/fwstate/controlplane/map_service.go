package fwstatemap

// FWStateMapService.mu is the only lock in this service. Every RPC and
// ReclaimStaleLayers acquires it for the whole operation: CreateMap and
// InsertLayer mutate the in-memory map registry and the shared-memory
// layer chain atomically, and ListEntries runs its cursor read under it
// so a concurrent DeleteMap or layer reclamation cannot free the fwtable
// or a layer mid-read. There are no collaborating services to order
// against in this standalone objects controlplane.

import (
	"context"
	"errors"
	"fmt"
	"math"
	"sync"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/grpcmetrics"
	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	fwstatemappb "github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemappb/v1"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
)

const (
	// DefaultListEntriesBatchSize is the batch size used when the caller
	// sends zero in the request.
	DefaultListEntriesBatchSize uint32 = 100

	// MaxListEntriesBatchSize caps the number of entries fetched per
	// ListEntries round-trip to prevent unbounded allocation under the
	// service mutex.
	MaxListEntriesBatchSize uint32 = 10000
)

// ClampBatchSize returns a batch size that is within the allowed range:
// zero is replaced with DefaultListEntriesBatchSize, and values above
// MaxListEntriesBatchSize are clamped to MaxListEntriesBatchSize.
func ClampBatchSize(n uint32) uint32 {
	if n == 0 {
		return DefaultListEntriesBatchSize
	}
	if n > MaxListEntriesBatchSize {
		return MaxListEntriesBatchSize
	}
	return n
}

// mapStats is the stats shape a map reports.
type mapStats = fwstatemapshm.Stats

// MapLayerReclaimer parks and releases a fwtable's stale layers around
// the generation barrier.
//
// [fwstatemapshm.Map] satisfies this interface; the seam lets unit tests
// record reclamation calls without a live shared-memory handle.
type MapLayerReclaimer interface {
	UnlinkStaleLayers(now uint64)
	FreeStaleLayers()
}

// Compile-time assertion that [fwstatemapshm.Map] satisfies
// [MapLayerReclaimer].
var _ MapLayerReclaimer = (*fwstatemapshm.Map)(nil)

// MapOption configures an FWStateMapService.
type MapOption func(*mapOptions)

type mapOptions struct {
	Metrics       grpcmetrics.Factory
	UpdateOptions []cpconfig.UpdateOption
	Log           *zap.Logger
}

func newMapOptions() *mapOptions {
	return &mapOptions{
		Log: zap.NewNop(),
	}
}

// WithLog sets the map service logger.
func WithLog(log *zap.Logger) MapOption {
	return func(o *mapOptions) {
		o.Log = log
	}
}

// WithUpdateOptions passes the options to every publication and delete of
// a map; a dataplane whose workers take their contexts themselves needs
// none.
func WithUpdateOptions(options ...cpconfig.UpdateOption) MapOption {
	return func(o *mapOptions) {
		o.UpdateOptions = options
	}
}

// WithMetrics enables collection of gRPC call metrics for the map
// service using the supplied factory.
func WithMetrics(factory grpcmetrics.Factory) MapOption {
	return func(o *mapOptions) {
		o.Metrics = factory
	}
}

// NewMetricsFactory returns a [grpcmetrics.Factory] scoped to the
// FWStateMapService.
func NewMetricsFactory(extra ...grpcmetrics.Option) grpcmetrics.Factory {
	opts := make([]grpcmetrics.Option, 0, len(extra)+2)
	opts = append(opts, grpcmetrics.WithLabeler(MapLabeler))
	opts = append(opts, grpcmetrics.WithServiceFilter(
		func(service string) bool {
			return service == ServiceName
		},
	))
	opts = append(opts, extra...)
	return grpcmetrics.NewFactory(opts...)
}

// MapLabeler extracts the map name from map-scoped requests for gRPC
// metrics labeling.
func MapLabeler(fullMethod string, req any) metrics.Labels {
	switch r := req.(type) {
	case *fwstatemappb.CreateMapRequest:
		return metrics.Labels{"map": r.GetName()}
	case *fwstatemappb.DeleteMapRequest:
		return metrics.Labels{"map": r.GetName()}
	case *fwstatemappb.GetMapStatsRequest:
		return metrics.Labels{"map": r.GetName()}
	case *fwstatemappb.ListEntriesRequest:
		return metrics.Labels{"map": r.GetMapName()}
	case *fwstatemappb.InsertLayerRequest:
		return metrics.Labels{"map": r.GetName()}
	default:
		return nil
	}
}

// FWStateMap manages a standalone named fwstate-map object in shared
// memory.
type FWStateMap struct {
	name   string
	config *fwstatemapshm.Map
}

// Name returns the map name.
func (m *FWStateMap) Name() string { return m.name }

// Config returns the underlying map object config handle.
func (m *FWStateMap) Config() *fwstatemapshm.Map { return m.config }

// FWStateMapService implements the gRPC service for standalone named
// fwstate-map management.
type FWStateMapService struct {
	fwstatemappb.UnimplementedFWStateMapServiceServer

	mu sync.Mutex
	// deferred holds deleted map objects whose free a live configuration
	// generation refused.
	//
	// This service is their owner and nothing else remembers them: it
	// retries them before every create, delete and layer insert, after a
	// successful delete and on every stale-layer sweep.
	deferred []*fwstatemapshm.Map
	agent    *agent.Agent
	options  []cpconfig.UpdateOption
	maps     map[string]*FWStateMap
	metrics  *grpcmetrics.ServerMetrics

	// barrier advances the dataplane to a new config generation and waits
	// for every worker to observe it, acting as the RCU grace period that
	// must elapse between unlinking stale layers and freeing their memory.
	//
	// Defaults to republishing the published map object, which installs a
	// generation and waits for every worker to run it; tests override it
	// to record barrier calls without a live agent.
	barrier func(*fwstatemapshm.Map) error
	log     *zap.Logger
}

// NewFWStateMapService creates a new FWStateMapService.
func NewFWStateMapService(
	owner *agent.Agent,
	options ...MapOption,
) *FWStateMapService {
	opts := newMapOptions()
	for _, o := range options {
		o(opts)
	}

	m := &FWStateMapService{
		agent:   owner,
		options: opts.UpdateOptions,
		maps:    map[string]*FWStateMap{},
		log:     opts.Log,
	}
	m.barrier = m.publishGeneration

	if opts.Metrics != nil {
		m.metrics = opts.Metrics(m.mapRetention)
	}

	return m
}

// publishGeneration upserts the map object into a new config generation
// and blocks until every dataplane worker has advanced to it.
func (m *FWStateMapService) publishGeneration(fwMap *fwstatemapshm.Map) error {
	err := cpconfig.UpdateObjects(m.agent.Instance, []*layout.CpObject{fwMap.Object()}, m.options...)
	if err != nil {
		return fmt.Errorf("publish fwstate-map %q: %w", fwMap.Name(), crud.NativeError(err))
	}
	return nil
}

// UnaryServerInterceptor returns the service's gRPC metrics interceptor,
// or nil when metrics are not configured.
func (m *FWStateMapService) UnaryServerInterceptor() grpc.UnaryServerInterceptor {
	if m.metrics == nil {
		return nil
	}
	return m.metrics.UnaryServerInterceptor()
}

// Metrics returns the map service's metrics matching tags: gauge series
// derived from each live map's table statistics, plus the gRPC series
// its interceptor records.
//
// The gRPC series carry the map service's own service and method labels;
// the module's metrics RPC aggregates them with the fwstate module metrics so
// map RPC traffic is reachable from a single endpoint.
func (m *FWStateMapService) Metrics(tags ...*commonpb.MetricTag) ([]*commonpb.Metric, error) {
	result := m.collectMapStats()

	if m.metrics != nil {
		result = append(result, m.metrics.Collect()...)
	}
	return metrics.Filter(result, tags), nil
}

// collectMapStats emits the gauge metric set derived from the table
// statistics of every live map, one series set per table.
func (m *FWStateMapService) collectMapStats() []*commonpb.Metric {
	m.mu.Lock()
	defer m.mu.Unlock()

	now, haveNow := m.dataplaneTime()

	result := make([]*commonpb.Metric, 0, len(m.maps)*8)
	for name, fwMap := range m.maps {
		// A nat64 map is one set per table, each under the address family
		// its keys are of.
		for _, table := range fwMap.Config().TablesStats() {
			result = append(
				result,
				mapStatsGauges(name, table.Family, now, haveNow, table.Stats)...,
			)
		}
	}

	return result
}

// mapStatsGauges builds the gauge metric set for one table of a map.
//
// The names match the series the fwstate service exported per config
// before the maps became standalone objects, so existing dashboards keep
// working with the map and af labels in place of the config label.
func mapStatsGauges(
	mapName, af string, now uint64, haveNow bool, stats mapStats,
) []*commonpb.Metric {
	labels := []*commonpb.Label{
		{Name: "map", Value: mapName},
		{Name: "af", Value: af},
	}

	gauges := []*commonpb.Metric{
		commonpb.NewMetricGauge("fwstate_index_size", float64(stats.IndexSize), labels...),
		commonpb.NewMetricGauge("fwstate_extra_bucket_count", float64(stats.ExtraBucketCount), labels...),
		commonpb.NewMetricGauge("fwstate_max_chain_length", float64(stats.MaxChainLength), labels...),
		commonpb.NewMetricGauge("fwstate_layer_count", float64(stats.LayerCount), labels...),
		commonpb.NewMetricGauge("fwstate_stale_layer_count", float64(stats.StaleLayerCount), labels...),
		commonpb.NewMetricGauge("fwstate_total_elements", float64(stats.TotalElements), labels...),
		commonpb.NewMetricGauge("fwstate_memory_bytes", float64(stats.MemoryUsed), labels...),
	}

	if haveNow {
		deadlineTTL := uint64(0)
		if stats.MaxDeadline > now {
			deadlineTTL = stats.MaxDeadline - now
		}
		gauges = append(gauges, commonpb.NewMetricGauge(
			"fwstate_max_deadline_ns", float64(deadlineTTL), labels...,
		))
	}

	return gauges
}

func (m *FWStateMapService) mapRetention() func(metrics.MetricID) bool {
	m.mu.Lock()
	names := make(map[string]struct{}, len(m.maps))
	for name := range m.maps {
		names[name] = struct{}{}
	}
	m.mu.Unlock()

	return func(id metrics.MetricID) bool {
		name := id.Labels["map"]
		if name == "" {
			return true
		}
		_, ok := names[name]
		return ok
	}
}

// CreateMap creates a new named fwstate-map for one kind of tables and
// publishes it to the dataplane.
func (m *FWStateMapService) CreateMap(
	ctx context.Context,
	req *fwstatemappb.CreateMapRequest,
) (*fwstatemappb.CreateMapResponse, error) {
	name := req.GetName()
	kind := kindFromProto(req.GetKind())
	workerCount, err := ResolveCreateWorkerCount(
		req.GetWorkerCount(), m.dpWorkerCountOf(),
	)
	if err != nil {
		return nil, err
	}

	m.log.Debug("create fwstate-map",
		zap.String("map", name),
		zap.String("kind", kind.String()),
	)

	m.mu.Lock()
	defer m.mu.Unlock()

	// Releasing the drained deferred objects first leaves their memory to
	// the new map, and a failing create cannot keep them.
	m.reclaimDeferred()

	if _, exists := m.maps[name]; exists {
		return nil, status.Errorf(codes.AlreadyExists, "fwstate-map %q already exists", name)
	}

	mapConfig, err := fwstatemapshm.NewMap(m.agent, name, kind, fwstatemapshm.Config{
		IndexSize:        req.GetIndexSize(),
		ExtraBucketCount: req.GetExtraBucketCount(),
		WorkerCount:      workerCount,
		StashSize:        req.GetStashSize(),
	})
	if err != nil {
		m.log.Error("failed to create fwstate-map",
			zap.String("map", name), zap.Error(err))
		return nil, mapStatus(err, "failed to create fwstate-map")
	}

	if err := m.publishGeneration(mapConfig); err != nil {
		if err := mapConfig.Free(); err != nil {
			m.log.Error("failed to free unpublished fwstate-map",
				zap.String("map", name), zap.Error(err))
		}
		m.log.Error("failed to publish fwstate-map",
			zap.String("map", name), zap.Error(err))
		return nil, mapStatus(err, "failed to publish fwstate-map")
	}

	m.maps[name] = &FWStateMap{name: name, config: mapConfig}

	m.log.Info("successfully created fwstate-map",
		zap.String("map", name),
		zap.String("kind", kind.String()),
	)
	return &fwstatemappb.CreateMapResponse{}, nil
}

// DeleteMap removes a named fwstate-map.
//
// Deletion is refused at the config level while any published module
// config — an fwstate or ACL module of any agent on this instance —
// declares a link to the name: with the object gone, building that
// module's execution context would fail and wedge every later config
// change. Updating or deleting the linking module unpins the map, after
// which deletion succeeds.
func (m *FWStateMapService) DeleteMap(
	ctx context.Context,
	req *fwstatemappb.DeleteMapRequest,
) (*fwstatemappb.DeleteMapResponse, error) {
	name := req.GetName()

	m.mu.Lock()
	defer m.mu.Unlock()

	m.reclaimDeferred()

	fwMap, ok := m.maps[name]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "fwstate-map %q not found", name)
	}

	if err := cpconfig.DeleteObject(
		m.agent.Instance, fwMap.Config().Kind().ObjectType(), name, m.options...,
	); err != nil {
		// The object deletion refuses while a published module links the
		// object: a precondition failure, the linking module goes first.
		if errors.Is(err, cpconfig.ErrObjectLinked) {
			m.log.Warn("fwstate-map deletion refused while a published module links it",
				zap.String("map", name),
				zap.Error(err),
			)
			return nil, status.Errorf(
				codes.FailedPrecondition,
				"fwstate-map %q is linked by a published module config; update or delete the linking module first: %v",
				name, err,
			)
		}
		m.log.Error("failed to delete fwstate-map",
			zap.String("map", name), zap.Error(err))
		return nil, status.Errorf(codes.Internal, "failed to delete fwstate-map: %v", err)
	}

	// The delete retired the generation holding the published object;
	// retry the deferred ones, then retire this one.
	m.reclaimDeferred()
	if err := fwMap.Config().Free(); errors.Is(err, cpconfig.ErrStillReferenced) {
		m.deferred = append(m.deferred, fwMap.Config())
	}
	delete(m.maps, name)

	m.log.Info("successfully deleted fwstate-map", zap.String("map", name))
	return &fwstatemappb.DeleteMapResponse{}, nil
}

// ListMaps returns the names of all registered fwstate-map objects,
// with each map's kind alongside its name.
func (m *FWStateMapService) ListMaps(
	ctx context.Context,
	req *fwstatemappb.ListMapsRequest,
) (*fwstatemappb.ListMapsResponse, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	response := &fwstatemappb.ListMapsResponse{
		Maps:  make([]string, 0, len(m.maps)),
		Kinds: make(map[string]fwstatemappb.Kind, len(m.maps)),
	}
	for name, fwMap := range m.maps {
		response.Maps = append(response.Maps, name)
		response.Kinds[name] = kindToProto(fwMap.Config().Kind())
	}
	return response, nil
}

// GetMapStats returns statistics for the tables of a named fwstate-map.
func (m *FWStateMapService) GetMapStats(
	ctx context.Context,
	req *fwstatemappb.GetMapStatsRequest,
) (*fwstatemappb.GetMapStatsResponse, error) {
	name := req.GetName()

	m.mu.Lock()
	defer m.mu.Unlock()

	fwMap, ok := m.maps[name]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "fwstate-map %q not found", name)
	}

	tables := fwMap.Config().TablesStats()
	response := &fwstatemappb.GetMapStatsResponse{
		Stats: MapStatsToProto(tables[0].Stats),
	}
	// The second table is a nat64 map's wan one.
	if len(tables) == 2 {
		response.WanStats = MapStatsToProto(tables[1].Stats)
	}
	return response, nil
}

// InsertLayer inserts a new layer into every table chain of a named
// fwstate-map.
//
// The insert and the stale-layer reclamation are separate routines
// bracketed by config generation updates: the new layer becomes the
// active head, a first published generation that every worker advanced
// past waits out inserts still targeting the previous head, expired
// tails are unlinked, and a second generation gates the release of the
// unlinked layers. mu stays held across both.
func (m *FWStateMapService) InsertLayer(
	ctx context.Context,
	req *fwstatemappb.InsertLayerRequest,
) (*fwstatemappb.InsertLayerResponse, error) {
	name := req.GetName()
	workerCount, err := ResolveCreateWorkerCount(
		req.GetWorkerCount(), m.dpWorkerCountOf(),
	)
	if err != nil {
		return nil, err
	}

	m.mu.Lock()
	defer m.mu.Unlock()

	m.reclaimDeferred()

	fwMap, ok := m.maps[name]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "fwstate-map %q not found", name)
	}

	if err := fwMap.Config().InsertLayer(
		req.GetIndexSize(),
		req.GetExtraBucketCount(),
		workerCount,
	); err != nil {
		m.log.Error("failed to insert fwstate-map layer",
			zap.String("map", name), zap.Error(err))
		return nil, mapStatus(err, "failed to insert layer")
	}

	if now, ok := m.dataplaneTime(); ok {
		m.ReclaimStaleLayers(fwMap.Config(), fwMap.Config(), now)
	} else {
		m.log.Warn("skipped stale-layer reclamation without a dataplane time",
			zap.String("map", name),
		)
	}

	m.log.Info("successfully inserted fwstate-map layer", zap.String("map", name))
	return &fwstatemappb.InsertLayerResponse{}, nil
}

// ListEntries reads one cursor batch of entries from a named
// fwstate-map's fwtable.
//
// The batch protocol is stateless: the request carries the full cursor,
// and the response's index feeds the next call until has_more is false.
// A nat64 map is refused as a failed precondition: its entries are
// sessions, not firewall state.
func (m *FWStateMapService) ListEntries(
	ctx context.Context,
	req *fwstatemappb.ListEntriesRequest,
) (*fwstatemappb.ListEntriesResponse, error) {
	mapName := req.GetMapName()
	count := ClampBatchSize(req.GetBatchSize())
	backward := req.GetDirection() == fwstatemappb.Direction_BACKWARD
	index := req.GetIndex()
	if backward && index == 0 {
		index = math.MaxInt64
	}

	batch, err := m.readEntries(req, mapName, count, backward, index)
	if err != nil {
		return nil, err
	}

	pbEntries := make([]*fwstatemappb.FwStateEntry, 0, len(batch.Entries))
	for idx := range batch.Entries {
		pbEntries = append(pbEntries, fromCursorEntry(batch.Entries[idx]))
	}

	return &fwstatemappb.ListEntriesResponse{
		Entries:    pbEntries,
		HasMore:    batch.HasMore,
		Index:      batch.NewIndex,
		Generation: batch.Generation,
	}, nil
}

// entriesBatch is one cursor batch as a listing read it.
type entriesBatch struct {
	Entries  []fwstatemapshm.CursorEntry
	NewIndex int64
	HasMore  bool
	// Generation is that of the chain the batch was read from.
	Generation uint64
}

// readEntries reads one cursor batch of a firewall-state map under the
// service lock.
//
// A missing map, a kind the cursor does not read, an instance without a
// clock and a failed read come back as status errors.
func (m *FWStateMapService) readEntries(
	req *fwstatemappb.ListEntriesRequest,
	mapName string,
	count uint32,
	backward bool,
	index int64,
) (entriesBatch, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	// The map and its kind come first: a refusal is theirs alone, whatever
	// the clock says.
	fwMap, ok := m.maps[mapName]
	if !ok {
		return entriesBatch{}, status.Errorf(
			codes.NotFound, "fwstate-map %q not found", mapName,
		)
	}

	// The cursor reads firewall state. A nat64 map's entries are sessions,
	// which it does not read.
	if fwMap.Config().Kind() == fwstatemapshm.KindNAT64 {
		return entriesBatch{}, status.Errorf(
			codes.FailedPrecondition,
			"fwstate-map %q is a nat64 session map; "+
				"its entries are sessions, not firewall state",
			mapName,
		)
	}

	// Every entry the walk returns carries whether it has expired, so the
	// read needs the clock those deadlines are on.
	now, haveNow := m.dataplaneTime()
	if !haveNow {
		return entriesBatch{}, status.Error(
			codes.Unavailable,
			"dataplane instance has published no time yet",
		)
	}

	mapCfg := fwMap.Config()
	var batch entriesBatch
	var err error

	if backward {
		batch.Entries, batch.NewIndex, batch.HasMore, err = mapCfg.ReadBackward(
			req.GetLayerIndex(),
			index, req.GetIncludeExpired(),
			now, count,
		)
	} else {
		batch.Entries, batch.NewIndex, batch.HasMore, err = mapCfg.ReadForward(
			req.GetLayerIndex(),
			index, req.GetIncludeExpired(),
			now, count,
		)
	}

	if err == nil && backward && batch.NewIndex == 0 {
		var tail []fwstatemapshm.CursorEntry
		tail, batch.NewIndex, batch.HasMore, err = mapCfg.ReadBackward(
			req.GetLayerIndex(),
			0, req.GetIncludeExpired(),
			now, 1,
		)
		batch.Entries = append(batch.Entries, tail...)
	}

	if backward && len(batch.Entries) == 0 {
		batch.HasMore = false
	}

	// The generation names the chain the batch was read from.
	//
	// It is read under the lock: a DeleteMap racing the unlock could free
	// the object, making any further dereference through the map a
	// use-after-free.
	batch.Generation = mapCfg.Generation()

	if err != nil {
		return entriesBatch{}, mapStatus(err, "cursor read failed")
	}
	return batch, nil
}

// ReclaimStaleLayers waits out in-flight inserts, unlinks expired
// layers, advances every dataplane worker past a new config generation,
// then frees the unlinked layers.
//
// The first barrier is the rotation grace period: a worker that loaded
// the previous head before a layer insert published the new one may
// still be inside fwtable_insert on that layer, before its deadline is
// visible. Deciding expiry while such an insert is in flight can unlink
// the layer as an expired tail; the worker then completes into a layer
// no reader reaches, silently losing the synchronized state. Publishing
// a generation and waiting for every worker to advance proves those
// inserts finished, so the unlink decision sees final deadlines.
//
// UnlinkStaleLayers then atomically moves stale layers from the active
// chain to the fwtable's stale chain so new walks skip them, but a
// worker already mid-chain-walk can still be reading a just-unlinked
// layer. A second barrier proves no in-flight walk can touch the
// unlinked memory; only then does FreeStaleLayers release it.
//
// If either barrier fails the parked layers stay allocated and are
// freed by a later round after a successful barrier — a rare leak,
// never a use-after-free. The caller must hold mu because unlink
// mutates the shared map head chain. now is real-time nanoseconds,
// matching the domain the dataplane stamps layer deadlines in.
func (m *FWStateMapService) ReclaimStaleLayers(
	reclaimer MapLayerReclaimer,
	fwMap *fwstatemapshm.Map,
	now uint64,
) {
	if err := m.barrier(fwMap); err != nil {
		m.log.Error(
			"generation barrier failed before stale-layer unlink; layers left on the active chain",
			zap.Error(err),
		)
		return
	}
	reclaimer.UnlinkStaleLayers(now)
	if err := m.barrier(fwMap); err != nil {
		m.log.Error(
			"generation barrier failed after layer unlink; parked layers retained for a later round",
			zap.Error(err),
		)
		return
	}
	reclaimer.FreeStaleLayers()
}

// DefaultStaleLayerSweepInterval is the default period between stale-layer
// sweeps.
const DefaultStaleLayerSweepInterval = 30 * time.Second

// SweepStaleLayers reclaims every map that has something to reclaim.
//
// A map with nothing parked and no drained layer behind its head is
// skipped without publishing a generation, so a settled table costs a
// pointer test rather than two barriers. The whole round is skipped while
// the instance has published no time, since deciding a layer has drained
// means deciding every deadline in it has passed.
func (m *FWStateMapService) SweepStaleLayers(ctx context.Context) {
	now, haveNow := m.dataplaneTime()
	if !haveNow {
		m.log.Debug("skipped stale-layer sweep without a dataplane time")
		return
	}

	for _, name := range m.mapNames() {
		if ctx.Err() != nil {
			return
		}

		m.sweepNamedMap(name, now)
	}
}

// mapNames snapshots the registry so a sweep can release the lock between
// maps.
func (m *FWStateMapService) mapNames() []string {
	m.mu.Lock()
	defer m.mu.Unlock()

	names := make([]string, 0, len(m.maps))
	for name := range m.maps {
		names = append(names, name)
	}
	return names
}

// sweepNamedMap reclaims one map, re-resolving it under the lock.
//
// A map named by the snapshot can be deleted before its turn, in which
// case there is nothing left to reclaim and the handle must not be
// touched.
func (m *FWStateMapService) sweepNamedMap(name string, now uint64) {
	m.mu.Lock()
	defer m.mu.Unlock()

	fwMap, ok := m.maps[name]
	if !ok {
		return
	}

	m.SweepMap(name, fwMap.Config(), fwMap.Config(), now)
}

// StaleLayerSource is one map a sweep can consider: what it holds, and
// whether reclaiming it is worth the barriers.
type StaleLayerSource interface {
	MapLayerReclaimer

	HasReclaimable(now uint64) bool
	StaleLayerCount() uint32
}

// Compile-time assertion that [fwstatemapshm.Map] satisfies
// [StaleLayerSource].
var _ StaleLayerSource = (*fwstatemapshm.Map)(nil)

// SweepMap reclaims one map, or declines to.
//
// The precheck is what keeps a periodic sweep affordable: a settled table
// answers it from its own pointers, where reclaiming would publish two
// config generations and wait for every worker to pick them up.
func (m *FWStateMapService) SweepMap(
	name string,
	source StaleLayerSource,
	fwMap *fwstatemapshm.Map,
	now uint64,
) {
	if !source.HasReclaimable(now) {
		return
	}

	before := source.StaleLayerCount()
	m.ReclaimStaleLayers(source, fwMap, now)

	m.log.Debug("swept stale fwstate-map layers",
		zap.String("map", name),
		zap.Uint32("parked_before", before),
		zap.Uint32("parked_after", source.StaleLayerCount()),
	)
}

// RunStaleLayerSweeper reclaims stale layers and retries the deferred map
// objects until the context is cancelled.
func (m *FWStateMapService) RunStaleLayerSweeper(
	ctx context.Context, interval time.Duration,
) {
	if interval <= 0 {
		m.log.Warn("non-positive stale-layer sweep interval, falling back to default",
			zap.Duration("configured", interval),
			zap.Duration("default", DefaultStaleLayerSweepInterval),
		)
		interval = DefaultStaleLayerSweepInterval
	}

	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			m.SweepStaleLayers(ctx)
			m.ReclaimDeferred()
		}
	}
}

// ValidateWorkerCount rejects zero and out-of-range worker_count values.
func ValidateWorkerCount(workerCount uint32) error {
	if workerCount == 0 {
		return status.Error(codes.InvalidArgument, "worker_count must be greater than zero")
	}
	if workerCount > fwstatemappb.MaxWorkerCount {
		return status.Errorf(
			codes.InvalidArgument,
			"worker_count %d exceeds maximum %d",
			workerCount, fwstatemappb.MaxWorkerCount,
		)
	}
	return nil
}

// dataplaneTime reports the instance's current time, and whether the
// instance has one to report.
func (m *FWStateMapService) dataplaneTime() (uint64, bool) {
	if m.agent == nil {
		return 0, false
	}

	return m.agent.Instance.CurrentTime()
}

func (m *FWStateMapService) dpWorkerCountOf() func() uint32 {
	if m.agent == nil {
		return nil
	}
	return func() uint32 { return uint32(m.agent.Instance.Dp.WorkerCount) }
}

// ResolveCreateWorkerCount settles the per-worker sizing for CreateMap and InsertLayer, deriving a zero count from the dataplane's worker count and rejecting an explicit mismatch.
func ResolveCreateWorkerCount(
	workerCount uint32,
	dpWorkerCount func() uint32,
) (uint16, error) {
	if dpWorkerCount != nil {
		dpCount := dpWorkerCount()
		if workerCount == 0 {
			workerCount = dpCount
		} else if workerCount != dpCount {
			return 0, status.Errorf(
				codes.InvalidArgument,
				"worker_count %d does not match the dataplane worker count %d",
				workerCount, dpCount,
			)
		}
	}
	if err := ValidateWorkerCount(workerCount); err != nil {
		return 0, err
	}
	return uint16(workerCount), nil
}

// MapStatsToProto converts one table's stats into the proto form.
//
// The values here describe the active head layer only (one layer is
// walked for them; only the layer count spans the chain), so the note
// says so — they must not be presented as map totals after a rotation.
// The count of layers parked awaiting a release belongs to neither, and
// is carried through unchanged.
func MapStatsToProto(stats mapStats) *fwstatemappb.MapStats {
	return &fwstatemappb.MapStats{
		IndexSize:        stats.IndexSize,
		ExtraBucketCount: stats.ExtraBucketCount,
		MaxChainLength:   stats.MaxChainLength,
		LayerCount:       stats.LayerCount,
		TotalElements:    stats.TotalElements,
		MaxDeadline:      stats.MaxDeadline,
		MemoryUsed:       stats.MemoryUsed,
		StaleLayerCount:  stats.StaleLayerCount,
		Note:             "Statistics are currently shown for the first layer only",
	}
}

// kindFromProto converts a validated proto Kind to the map's kind.
func kindFromProto(kind fwstatemappb.Kind) fwstatemapshm.Kind {
	switch kind {
	case fwstatemappb.Kind_V6:
		return fwstatemapshm.KindV6
	case fwstatemappb.Kind_NAT64:
		return fwstatemapshm.KindNAT64
	default:
		return fwstatemapshm.KindV4
	}
}

// kindToProto converts a map's kind to its wire form.
func kindToProto(kind fwstatemapshm.Kind) fwstatemappb.Kind {
	switch kind {
	case fwstatemapshm.KindV6:
		return fwstatemappb.Kind_V6
	case fwstatemapshm.KindNAT64:
		return fwstatemappb.Kind_NAT64
	default:
		return fwstatemappb.Kind_V4
	}
}

// mapStatus returns the status a failed map operation reports: a map the
// request asks for wrongly reports InvalidArgument, an exhausted agent
// ResourceExhausted, a publication the dataplane refuses in its current
// state FailedPrecondition and anything else Internal.
func mapStatus(err error, message string) error {
	err = crud.NativeError(err, fwstatemapshm.ErrInvalidMap)
	code := codes.Internal
	switch {
	case errors.Is(err, cerrors.InvalidArgument):
		code = codes.InvalidArgument
	case errors.Is(err, cerrors.ResourceExhausted):
		code = codes.ResourceExhausted
	case errors.Is(err, cerrors.FailedPrecondition):
		code = codes.FailedPrecondition
	}
	return status.Errorf(code, "%s: %v", message, err)
}

// NewFWStateMapServiceForTest creates an FWStateMapService without a live
// agent, for exercising stale-layer reclamation and the in-memory map
// registry.
//
// barrier may be nil when the test does not exercise stale-layer
// reclamation. A logger is supplied via the options pattern (WithLog); it
// defaults to a no-op logger when omitted.
func NewFWStateMapServiceForTest(
	barrier func(*fwstatemapshm.Map) error,
	options ...MapOption,
) *FWStateMapService {
	opts := newMapOptions()
	for _, option := range options {
		option(opts)
	}
	m := &FWStateMapService{
		maps: map[string]*FWStateMap{},
		log:  opts.Log,
	}
	if barrier != nil {
		m.barrier = barrier
	}
	return m
}

// ReclaimDeferred retries every deferred map object, dropping the ones
// whose generations have drained and keeping the rest deferred.
//
// The service runs it before every create, delete and layer insert, after
// a successful delete and on every stale-layer sweep; anything else may
// call it at any time.
func (m *FWStateMapService) ReclaimDeferred() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reclaimDeferred()
}

// reclaimDeferred is ReclaimDeferred without the lock. The caller must
// hold m.mu.
func (m *FWStateMapService) reclaimDeferred() {
	kept := m.deferred[:0]
	for _, config := range m.deferred {
		if err := config.Free(); errors.Is(err, cpconfig.ErrStillReferenced) {
			kept = append(kept, config)
		}
	}
	clear(m.deferred[len(kept):])
	m.deferred = kept
}
