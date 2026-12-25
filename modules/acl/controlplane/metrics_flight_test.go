package acl_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/metrics"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	aclfb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclfb/v1"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	"github.com/yanet-platform/yanet2/modules/acl/tests/acltest"
)

// waiterContext signals through Parked when the waiter using it enters
// the wait phase of a shared collection.
//
// The wait phase is entered only after the waiter has joined the
// in-flight collection, so a test that releases the collection once
// Parked has fired knows this waiter was served by that collection
// rather than by a fresh one.
type waiterContext struct {
	context.Context

	parkOnce sync.Once
	parked   chan struct{}
}

func newWaiterContext(parent context.Context) *waiterContext {
	return &waiterContext{Context: parent, parked: make(chan struct{})}
}

func (m *waiterContext) Done() <-chan struct{} {
	m.parkOnce.Do(func() { close(m.parked) })
	return m.Context.Done()
}

// Parked closes once the waiter has joined the in-flight collection.
func (m *waiterContext) Parked() <-chan struct{} {
	return m.parked
}

// readBlock gates one shared-memory read: the read announces itself and
// then pauses until released.
type readBlock struct {
	entered chan struct{}
	release chan struct{}
}

// blockingCounterSpyBackend pauses one module counter read of a scrape
// and counts every read, so a test can prove that overlapping scrapes
// shared a single flight of reads.
type blockingCounterSpyBackend struct {
	*fakeBackend

	blockMu   sync.Mutex
	nextBlock *readBlock
	reads     int
}

func newBlockingCounterSpyBackend(instance *zone.Instance) *blockingCounterSpyBackend {
	backend := newFakeBackend()
	backend.instance = instance
	return &blockingCounterSpyBackend{fakeBackend: backend}
}

// blockNextRead arms a one-shot pause for the next module counter read,
// returning the read's entry signal and its release.
func (m *blockingCounterSpyBackend) blockNextRead() (<-chan struct{}, func()) {
	m.blockMu.Lock()
	defer m.blockMu.Unlock()

	block := &readBlock{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	m.nextBlock = block

	return block.entered, sync.OnceFunc(func() {
		close(block.release)
	})
}

// ModuleCounters pauses on the armed block, then returns a fixed
// counter set for every position.
func (m *blockingCounterSpyBackend) ModuleCounters(
	generation *zone.Generation,
	position zone.ModulePosition,
	counterNames []string,
) ([]zone.Counter, error) {
	m.blockMu.Lock()
	m.reads++
	block := m.nextBlock
	m.nextBlock = nil
	m.blockMu.Unlock()

	if block != nil {
		close(block.entered)
		<-block.release
	}

	return []zone.Counter{
		{Name: "rx", Values: [][]uint64{{1, 100}, {2, 200}}},
		{Name: "tx", Values: [][]uint64{{3, 300}, {4, 400}}},
		{Name: "drop", Values: [][]uint64{{5, 500}, {6, 600}}},
		{Name: "reschedule", Values: [][]uint64{{7, 700}, {8, 800}}},
	}, nil
}

// Reads returns the number of module counter reads observed so far.
func (m *blockingCounterSpyBackend) Reads() int {
	m.blockMu.Lock()
	defer m.blockMu.Unlock()

	return m.reads
}

// blockingRuleCounterBackend pauses rule-counter reads and feeds each
// read from a test-supplied function of the read's ordinal, so a test
// can pin sharing, freshness, and error delivery of the merged read.
type blockingRuleCounterBackend struct {
	*fakeBackend

	blockMu   sync.Mutex
	nextBlock *readBlock
	reads     int
	read      func(readIdx int) ([]zone.CounterGroup, error)
	lastTags  []zone.CounterTag
}

func newBlockingRuleCounterBackend(
	instance *zone.Instance,
	read func(readIdx int) ([]zone.CounterGroup, error),
) *blockingRuleCounterBackend {
	backend := newFakeBackend()
	backend.instance = instance
	return &blockingRuleCounterBackend{fakeBackend: backend, read: read}
}

// blockNextRead arms a one-shot pause for the next rule-counter read,
// returning the read's entry signal and its release.
func (m *blockingRuleCounterBackend) blockNextRead() (<-chan struct{}, func()) {
	m.blockMu.Lock()
	defer m.blockMu.Unlock()

	block := &readBlock{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	m.nextBlock = block

	return block.entered, sync.OnceFunc(func() {
		close(block.release)
	})
}

// CountersByTags pauses on the armed block, then produces the data the
// test assigned to this read's ordinal.
func (m *blockingRuleCounterBackend) CountersByTags(
	generation *zone.Generation,
	tags []zone.CounterTag,
) ([]zone.CounterGroup, error) {
	m.blockMu.Lock()
	readIdx := m.reads
	m.reads++
	m.lastTags = append([]zone.CounterTag(nil), tags...)
	block := m.nextBlock
	m.nextBlock = nil
	m.blockMu.Unlock()

	if block != nil {
		close(block.entered)
		<-block.release
	}

	return m.read(readIdx)
}

// Reads returns the number of rule-counter reads observed so far.
func (m *blockingRuleCounterBackend) Reads() int {
	m.blockMu.Lock()
	defer m.blockMu.Unlock()

	return m.reads
}

// LastRead returns the tags of the most recent rule-counter read.
func (m *blockingRuleCounterBackend) LastRead() []zone.CounterTag {
	m.blockMu.Lock()
	defer m.blockMu.Unlock()

	return m.lastTags
}

// ruleCounterGroups builds two tagged rule-counter groups, one per
// config name, whose counters carry the given nonzero packet and byte
// totals so zero-suppression keeps every counter.
func ruleCounterGroups(packets uint64) []zone.CounterGroup {
	return []zone.CounterGroup{
		{
			Tags: []zone.CounterTag{
				{Key: "module_name", Value: "acl0"},
				{Key: "device", Value: "port0"},
				{Key: "pipeline", Value: "pipeline0"},
				{Key: "function", Value: "function0"},
				{Key: "chain", Value: "chain0"},
			},
			Counters: []zone.Counter{
				{Name: "rule_a", Values: [][]uint64{{packets, packets * 10}}},
			},
		},
		{
			Tags: []zone.CounterTag{
				{Key: "module_name", Value: "acl1"},
				{Key: "device", Value: "port1"},
				{Key: "pipeline", Value: "pipeline1"},
				{Key: "function", Value: "function1"},
				{Key: "chain", Value: "chain1"},
			},
			Counters: []zone.Counter{
				{Name: "rule_b", Values: [][]uint64{{packets, packets * 10}}},
			},
		},
	}
}

// Test_ACLMetrics_ConcurrentScrapesShareOneCounterRead verifies that two
// scrapes overlapping on the structural counter family share one flight
// of position reads and receive equal metric sets.
func Test_ACLMetrics_ConcurrentScrapesShareOneCounterRead(t *testing.T) {
	instance := newMetricsSnapshotHarness(t)
	backend := newBlockingCounterSpyBackend(instance)
	service := acl.NewACLService(backend)

	entered, release := backend.blockNextRead()
	t.Cleanup(release)

	var group errgroup.Group
	var first, second []metrics.Sample
	group.Go(func() error {
		collected, err := service.Metrics(t.Context())
		first = collected
		return err
	})

	select {
	case <-entered:
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("first scrape did not reach the blocked counter read")
	}

	waiterCtx := newWaiterContext(t.Context())
	group.Go(func() error {
		collected, err := service.Metrics(waiterCtx)
		second = collected
		return err
	})

	select {
	case <-waiterCtx.Parked():
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("second scrape did not join the in-flight collection")
	}

	release()
	require.NoError(t, group.Wait())

	require.Equal(t, first, second)
	require.Equal(t, 5, backend.Reads())
}

// scrapeRules returns the wire metrics from one in-process rule scrape.
func scrapeRules(
	ctx context.Context,
	service *acl.ACLService,
	req *aclpb.GetMetricsRulesRequest,
) ([]*commonpb.Metric, error) {
	response, err := acl.NewMetricsService(service).GetMetricsRules(ctx, req)
	return response.GetMetrics(), err
}

// Test_ACLMetrics_ConcurrentRuleScrapesShareOneCounterRead verifies that
// two rule scrapes with different selectors share one read and each
// receives its own selection of the same values.
func Test_ACLMetrics_ConcurrentRuleScrapesShareOneCounterRead(t *testing.T) {
	instance := newMetricsSnapshotHarness(t)
	backend := newBlockingRuleCounterBackend(instance, func(readIdx int) ([]zone.CounterGroup, error) {
		return ruleCounterGroups(7), nil
	})
	service := acl.NewACLService(backend)

	entered, release := backend.blockNextRead()
	t.Cleanup(release)

	var group errgroup.Group
	var all, selected []*commonpb.Metric
	group.Go(func() error {
		collected, err := scrapeRules(t.Context(), service, &aclpb.GetMetricsRulesRequest{})
		all = collected
		return err
	})

	select {
	case <-entered:
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("first rule scrape did not reach the blocked counter read")
	}

	waiterCtx := newWaiterContext(t.Context())
	group.Go(func() error {
		collected, err := scrapeRules(waiterCtx, service, &aclpb.GetMetricsRulesRequest{Config: "acl0"})
		selected = collected
		return err
	})

	select {
	case <-waiterCtx.Parked():
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("second rule scrape did not join the in-flight collection")
	}

	release()
	require.NoError(t, group.Wait())

	require.Equal(t, 1, backend.Reads())
	require.Equal(t, []zone.CounterTag{
		{Key: "module_type", Value: "acl"},
		{Key: "kind", Value: "runtime"},
	}, backend.LastRead())

	fullPackets := findMetricWithLabels(
		all,
		"acl_rule_packets",
		map[string]string{"config": "acl0", "counter": "rule_a"},
	)
	require.NotNil(t, fullPackets, "unrestricted scrape must carry both configs")
	selectedPackets := findMetricWithLabels(
		selected,
		"acl_rule_packets",
		map[string]string{"config": "acl0", "counter": "rule_a"},
	)
	require.NotNil(t, selectedPackets)
	require.Equal(t, fullPackets.GetCounter(), selectedPackets.GetCounter())
	require.Nil(t, findMetricWithLabels(
		selected,
		"acl_rule_packets",
		map[string]string{"config": "acl1", "counter": "rule_b"},
	), "selected scrape must drop the unselected config")
}

// Test_ACLMetrics_RequestAfterCompletedFlightStartsNewRead verifies that
// a rule scrape arriving after a completed flight starts a fresh read
// instead of reusing the earlier result.
func Test_ACLMetrics_RequestAfterCompletedFlightStartsNewRead(t *testing.T) {
	instance := newMetricsSnapshotHarness(t)
	backend := newBlockingRuleCounterBackend(instance, func(readIdx int) ([]zone.CounterGroup, error) {
		return ruleCounterGroups(uint64(10 * (readIdx + 1))), nil
	})
	service := acl.NewACLService(backend)

	first, err := scrapeRules(t.Context(), service, &aclpb.GetMetricsRulesRequest{})
	require.NoError(t, err)
	second, err := scrapeRules(t.Context(), service, &aclpb.GetMetricsRulesRequest{})
	require.NoError(t, err)

	require.Equal(t, 2, backend.Reads())
	firstPackets := findMetricWithLabels(
		first,
		"acl_rule_packets",
		map[string]string{"config": "acl0", "counter": "rule_a"},
	)
	require.NotNil(t, firstPackets)
	require.Equal(t, uint64(10), firstPackets.GetCounter())
	secondPackets := findMetricWithLabels(
		second,
		"acl_rule_packets",
		map[string]string{"config": "acl0", "counter": "rule_a"},
	)
	require.NotNil(t, secondPackets)
	require.Equal(t, uint64(20), secondPackets.GetCounter())
}

// Test_ACLMetrics_ErrorReachesAllWaiters verifies that a failed merged
// read reaches every overlapping scraper as the same internal error.
func Test_ACLMetrics_ErrorReachesAllWaiters(t *testing.T) {
	instance := newMetricsSnapshotHarness(t)
	backend := newBlockingRuleCounterBackend(instance, func(readIdx int) ([]zone.CounterGroup, error) {
		return nil, errors.New("counter read failed")
	})
	service := acl.NewACLService(backend)

	entered, release := backend.blockNextRead()
	t.Cleanup(release)

	scraper := func(ctx context.Context) func() error {
		return func() error {
			_, err := scrapeRules(ctx, service, &aclpb.GetMetricsRulesRequest{})
			return err
		}
	}

	var group errgroup.Group
	failures := make(chan error, 2)
	group.Go(func() error {
		failures <- scraper(t.Context())()
		return nil
	})

	select {
	case <-entered:
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("first rule scrape did not reach the blocked counter read")
	}

	waiterCtx := newWaiterContext(t.Context())
	group.Go(func() error {
		failures <- scraper(waiterCtx)()
		return nil
	})

	select {
	case <-waiterCtx.Parked():
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("second rule scrape did not join the in-flight collection")
	}

	release()
	require.NoError(t, group.Wait())
	close(failures)

	require.Equal(t, 1, backend.Reads())
	var firstErr, secondErr error
	for failure := range failures {
		if firstErr == nil {
			firstErr = failure
		} else {
			secondErr = failure
		}
	}
	require.Error(t, firstErr)
	require.Error(t, secondErr)
	require.Equal(t, codes.Internal, status.Code(firstErr))
	require.Equal(t, codes.Internal, status.Code(secondErr))
	require.Equal(t, firstErr.Error(), secondErr.Error())
}

// Test_ACLService_DrainMetricsReads_WaitsForInFlightCollection verifies
// that draining blocks until a collection abandoned by a cancelled
// waiter finishes, so the release waiting behind it cannot unmap memory
// under the read.
func Test_ACLService_DrainMetricsReads_WaitsForInFlightCollection(t *testing.T) {
	instance := newMetricsSnapshotHarness(t)
	backend := newBlockingRuleCounterBackend(instance, func(readIdx int) ([]zone.CounterGroup, error) {
		return ruleCounterGroups(7), nil
	})
	service := acl.NewACLService(backend)

	entered, release := backend.blockNextRead()
	t.Cleanup(release)

	type ruleResult struct {
		metrics []*commonpb.Metric
		err     error
	}
	leaderDone := make(chan ruleResult, 1)
	go func() {
		collected, err := scrapeRules(t.Context(), service, &aclpb.GetMetricsRulesRequest{})
		leaderDone <- ruleResult{metrics: collected, err: err}
	}()

	select {
	case <-entered:
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("leader scrape did not reach the blocked counter read")
	}

	waiterParent, cancelWaiter := context.WithCancel(t.Context())
	t.Cleanup(cancelWaiter)
	waiterCtx := newWaiterContext(waiterParent)
	waiterDone := make(chan error, 1)
	go func() {
		_, err := scrapeRules(waiterCtx, service, &aclpb.GetMetricsRulesRequest{})
		waiterDone <- err
	}()

	select {
	case <-waiterCtx.Parked():
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("abandoned scraper did not join the in-flight collection")
	}

	cancelWaiter()
	select {
	case err := <-waiterDone:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("abandoned scraper did not return")
	}

	drainDone := make(chan struct{})
	go func() {
		service.DrainMetricsReads()
		close(drainDone)
	}()

	select {
	case <-drainDone:
		t.Fatal("drain returned while the collection was still blocked")
	case <-time.After(50 * time.Millisecond):
	}

	release()

	select {
	case <-drainDone:
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("drain did not return after the collection finished")
	}

	var leader ruleResult
	select {
	case leader = <-leaderDone:
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("leader scrape did not finish after the release")
	}
	require.NoError(t, leader.err)
	require.Len(t, leader.metrics, 4)
}

// Test_ACLMetrics_CancelledWaiterDoesNotAbortFlight verifies that
// cancelling one waiter neither aborts the shared read nor leaves its
// result behind for the next scraper.
func Test_ACLMetrics_CancelledWaiterDoesNotAbortFlight(t *testing.T) {
	instance := newMetricsSnapshotHarness(t)
	backend := newBlockingRuleCounterBackend(instance, func(readIdx int) ([]zone.CounterGroup, error) {
		return ruleCounterGroups(7), nil
	})
	service := acl.NewACLService(backend)

	entered, release := backend.blockNextRead()
	t.Cleanup(release)

	type ruleResult struct {
		metrics []*commonpb.Metric
		err     error
	}
	leaderDone := make(chan ruleResult, 1)
	go func() {
		collected, err := scrapeRules(t.Context(), service, &aclpb.GetMetricsRulesRequest{})
		leaderDone <- ruleResult{metrics: collected, err: err}
	}()

	select {
	case <-entered:
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("leader scrape did not reach the blocked counter read")
	}

	waiterParent, cancelWaiter := context.WithCancel(t.Context())
	t.Cleanup(cancelWaiter)
	waiterCtx := newWaiterContext(waiterParent)
	waiterDone := make(chan error, 1)
	go func() {
		_, err := scrapeRules(waiterCtx, service, &aclpb.GetMetricsRulesRequest{})
		waiterDone <- err
	}()

	select {
	case <-waiterCtx.Parked():
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("cancellable scraper did not join the in-flight collection")
	}

	cancelWaiter()
	select {
	case err := <-waiterDone:
		require.ErrorIs(t, err, context.Canceled)
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("cancelled scraper did not return")
	}

	release()

	var leader ruleResult
	select {
	case leader = <-leaderDone:
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("leader scrape did not finish after the release")
	}
	require.NoError(t, leader.err)
	require.Len(t, leader.metrics, 4)
	require.NotNil(t, findMetricWithLabels(
		leader.metrics,
		"acl_rule_packets",
		map[string]string{"config": "acl0", "counter": "rule_a"},
	), "leader scrape must receive the full result")

	third, err := scrapeRules(t.Context(), service, &aclpb.GetMetricsRulesRequest{})
	require.NoError(t, err)
	require.Equal(t, 2, backend.Reads())
	require.NotNil(t, findMetricWithLabels(
		third,
		"acl_rule_packets",
		map[string]string{"config": "acl0", "counter": "rule_a"},
	), "post-completion scrape must run a fresh read")
}

// Test_ACLMetrics_RulesCountersShareRuleScrapeRead verifies that a
// rules-counters request overlapping a rule scrape joins its in-flight
// read instead of starting a second one, and filters the shared result
// on its own.
func Test_ACLMetrics_RulesCountersShareRuleScrapeRead(t *testing.T) {
	instance := newMetricsSnapshotHarness(t)
	backend := newBlockingRuleCounterBackend(instance, func(readIdx int) ([]zone.CounterGroup, error) {
		return ruleCounterGroups(7), nil
	})
	service := acl.NewACLService(backend)

	entered, release := backend.blockNextRead()
	t.Cleanup(release)

	var group errgroup.Group
	rulesDone := make(chan []*commonpb.Metric, 1)
	group.Go(func() error {
		collected, err := scrapeRules(t.Context(), service, &aclpb.GetMetricsRulesRequest{})
		rulesDone <- collected
		return err
	})

	select {
	case <-entered:
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("rule scrape did not reach the blocked counter read")
	}

	waiterCtx := newWaiterContext(t.Context())
	countersDone := make(chan *aclfb.GetRulesCountersResponse, 1)
	group.Go(func() error {
		response, err := service.GetRulesCounters(waiterCtx, acltest.Counters(""))
		if err != nil {
			return err
		}
		countersDone <- acltest.Receive(response)
		return nil
	})

	select {
	case <-waiterCtx.Parked():
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("rules-counters request did not join the in-flight read")
	}

	release()
	require.NoError(t, group.Wait())

	require.Equal(t, 1, backend.Reads())
	require.Equal(t, []zone.CounterTag{
		{Key: "module_type", Value: "acl"},
		{Key: "kind", Value: "runtime"},
	}, backend.LastRead())

	rules := <-rulesDone
	require.NotNil(t, findMetricWithLabels(
		rules,
		"acl_rule_packets",
		map[string]string{"config": "acl0", "counter": "rule_a"},
	), "rule scrape must receive the full result")

	counters := <-countersDone
	require.Equal(t, 2, counters.CountersLength())
	var first aclfb.RuleCounter
	require.True(t, counters.Counters(&first, 0))
	require.Equal(t, "acl0", string(first.Config()))
	require.Equal(t, "port0", string(first.Device()))
	require.Equal(t, "pipeline0", string(first.Pipeline()))
	require.Equal(t, "function0", string(first.Function()))
	require.Equal(t, "chain0", string(first.Chain()))
	require.Equal(t, "rule_a", string(first.Counter()))
	require.Equal(t, uint64(7), first.Packets())
	require.Equal(t, uint64(70), first.Bytes())
}

// Test_ACLService_DrainMetricsReads_WaitsForRulesCounters verifies that
// the drain also blocks behind a rules-counters request's shared read,
// so the release waiting behind it cannot unmap memory under the read.
func Test_ACLService_DrainMetricsReads_WaitsForRulesCounters(t *testing.T) {
	instance := newMetricsSnapshotHarness(t)
	backend := newBlockingRuleCounterBackend(instance, func(readIdx int) ([]zone.CounterGroup, error) {
		return ruleCounterGroups(7), nil
	})
	service := acl.NewACLService(backend)

	entered, release := backend.blockNextRead()
	t.Cleanup(release)

	type countersResult struct {
		counters *aclfb.GetRulesCountersResponse
		err      error
	}
	leaderDone := make(chan countersResult, 1)
	go func() {
		response, err := service.GetRulesCounters(t.Context(), acltest.Counters(""))
		var counters *aclfb.GetRulesCountersResponse
		if err == nil {
			counters = acltest.Receive(response)
		}
		leaderDone <- countersResult{counters: counters, err: err}
	}()

	select {
	case <-entered:
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("rules-counters request did not reach the blocked counter read")
	}

	drainDone := make(chan struct{})
	go func() {
		service.DrainMetricsReads()
		close(drainDone)
	}()

	select {
	case <-drainDone:
		t.Fatal("drain returned while the rules-counters read was still blocked")
	case <-time.After(50 * time.Millisecond):
	}

	release()

	select {
	case <-drainDone:
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("drain did not return after the rules-counters read finished")
	}

	select {
	case leader := <-leaderDone:
		require.NoError(t, leader.err)
		require.Equal(t, 2, leader.counters.CountersLength())
	case <-time.After(metricsConcurrencyTestTimeout):
		t.Fatal("rules-counters request did not finish after the release")
	}
}
