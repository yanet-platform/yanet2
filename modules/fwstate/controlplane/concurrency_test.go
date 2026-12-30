package fwstate_test

import (
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	fwstate "github.com/yanet-platform/yanet2/modules/fwstate/controlplane"
	fwstatefb "github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatefb/v1"
)

const fwstateConcurrencyTimeout = 5 * time.Second

func newAsyncTasks(t *testing.T) *errgroup.Group {
	t.Helper()
	tasks := &errgroup.Group{}
	t.Cleanup(func() { require.NoError(t, tasks.Wait()) })
	return tasks
}

func runAsync[T any](tasks *errgroup.Group, run func() T) <-chan T {
	result := make(chan T, 1)
	tasks.Go(func() error {
		result <- run()
		return nil
	})
	return result
}

type mutationEvent struct{ operation, phase string }

type mutationBlock struct {
	entered chan struct{}
	release chan struct{}
}

// blockingObserver observes mutation lock events and can pause a mutation
// right after it reports acquired, holding the mutation lock until released.
type blockingObserver struct {
	blocks chan mutationBlock
	events chan mutationEvent
}

func newBlockingObserver() *blockingObserver {
	return &blockingObserver{blocks: make(chan mutationBlock, 4)}
}

// blockNextMutation arms the next mutation to pause once it acquires the
// mutation lock. The returned channel closes when the mutation is paused.
func (m *blockingObserver) blockNextMutation() (<-chan struct{}, func()) {
	block := mutationBlock{
		entered: make(chan struct{}),
		release: make(chan struct{}),
	}
	m.blocks <- block

	return block.entered, sync.OnceFunc(func() { close(block.release) })
}

func (m *blockingObserver) ObserveFWStateMutation(operation, phase string) {
	if m.events != nil {
		m.events <- mutationEvent{operation: operation, phase: phase}
	}
	if phase != "acquired" {
		return
	}
	select {
	case block := <-m.blocks:
		close(block.entered)
		<-block.release
	default:
	}
}

// fwstateStateSnapshot identifies the published state readers observe: the
// config name, the linked v4 map object's name, and the sync port.
type fwstateStateSnapshot struct {
	name      string
	mapNameV4 string
	port      uint32
}

func concurrencyUpdateRequest(
	name string,
	maps fwstateTestMaps,
	port uint32,
) *fwstatefb.UpdateConfigRequest {
	return endpointRequest(name, maps.v4Name(), maps.v6Name(), port)
}

// firstEndpointPort reads the port of a snapshot's single sync endpoint.
func firstEndpointPort(settings *fwstatefb.SyncConfig) uint32 {
	var endpoint fwstatefb.SyncEndpoint
	if settings.EndpointsLength() == 0 {
		return 0
	}
	settings.Endpoints(&endpoint, 0)
	return endpoint.Port()
}

func publishConfig(
	t *testing.T,
	service *fwstate.FWStateService,
	request *fwstatefb.UpdateConfigRequest,
) {
	t.Helper()
	_, err := service.UpdateConfig(t.Context(), request)
	require.NoError(t, err)
}

func waitFor[T any](t *testing.T, result <-chan T, message string) T {
	t.Helper()
	select {
	case value := <-result:
		return value
	case <-time.After(fwstateConcurrencyTimeout):
		t.Fatal(message)
	}
	panic("unreachable")
}

func requirePublishedConfig(
	t *testing.T,
	service *fwstate.FWStateService,
	want fwstateStateSnapshot,
) {
	t.Helper()
	response, err := service.ShowConfig(t.Context(), fbtest.Receive(fwstatefb.NewShowConfigRequest(want.name, false)))
	require.NoError(t, err)
	show := fbtest.Receive(response)
	require.Equal(t, want.mapNameV4, string(show.MapNameV4()))
	require.Equal(t, want.port, firstEndpointPort(show.SyncConfig(nil)))
}

func TestFWStateReadsDoNotWaitForUpdate(t *testing.T) {
	const name = "fwstate0"
	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, "fwstate-read-locks")
	tasks := newAsyncTasks(t)
	observer := newBlockingObserver()
	mapsA := newFWStateTestMaps(t, harness, agent, "maps-a", 1024)
	mapsB := newFWStateTestMaps(t, harness, agent, "maps-b", 2048)
	service := newTestService(harness, agent,
		fwstate.WithMutationObserver(observer),
	)

	_, err := service.UpdateConfig(t.Context(), concurrencyUpdateRequest(name, mapsA, 9999))
	require.NoError(t, err)

	updateEntered, releaseUpdate := observer.blockNextMutation()
	t.Cleanup(releaseUpdate)
	updateDone := runAsync(tasks, func() error {
		_, err := service.UpdateConfig(t.Context(), concurrencyUpdateRequest(name, mapsB, 10000))
		return err
	})
	waitFor(t, updateEntered, "UpdateConfig did not acquire the mutation lock")
	readsDone := runAsync(tasks, func() error {
		response, err := service.ShowConfig(t.Context(), fbtest.Receive(fwstatefb.NewShowConfigRequest(name, false)))
		if err != nil {
			return err
		}
		show := fbtest.Receive(response)
		if string(show.MapNameV4()) != mapsA.v4Name() ||
			firstEndpointPort(show.SyncConfig(nil)) != 9999 {
			return fmt.Errorf("ShowConfig did not return the old state: %v", err)
		}
		if _, err = service.ListConfigs(t.Context(), fbtest.Receive(fwstatefb.NewListConfigsRequest())); err != nil {
			return err
		}
		_, err = service.Metrics()
		return err
	})
	require.NoError(t, waitFor(t, readsDone, "reads waited for the in-flight update"))
	releaseUpdate()
	require.NoError(t, waitFor(t, updateDone, "UpdateConfig did not finish after release"))
	requirePublishedConfig(t, service, fwstateStateSnapshot{name: name, mapNameV4: mapsB.v4Name(), port: 10000})
}

func TestFWStateUpdateRollbackKeepsPublishedConfig(t *testing.T) {
	const name = "fwstate0"
	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, "fwstate-rollback")
	service := newTestService(harness, agent)
	mapsA := newFWStateTestMaps(t, harness, agent, "maps-a", 1024)
	mapsB := newFWStateTestMaps(t, harness, agent, "maps-b", 2048)
	publishConfig(t, service, concurrencyUpdateRequest(name, mapsA, 9999))

	// A map name that resolves to no published object fails the update
	// at the generation install with FailedPrecondition naming the map,
	// leaving the previous config in place.
	failing := endpointRequest(name, "no-such-map", mapsB.v6Name(), 10000)
	_, err := service.UpdateConfig(t.Context(), failing)
	require.Equal(t, codes.FailedPrecondition, status.Code(err))
	require.Contains(t, err.Error(), "no-such-map")
	requirePublishedConfig(t, service, fwstateStateSnapshot{name: name, mapNameV4: mapsA.v4Name(), port: 9999})

	publishConfig(t, service, concurrencyUpdateRequest(name, mapsB, 10000))
	requirePublishedConfig(t, service, fwstateStateSnapshot{name: name, mapNameV4: mapsB.v4Name(), port: 10000})
}

func TestFWStateMutationsRemainSerialized(t *testing.T) {
	const name = "fwstate0"
	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, "fwstate-mutations")
	tasks := newAsyncTasks(t)
	observer := newBlockingObserver()
	service := newTestService(harness, agent, fwstate.WithMutationObserver(observer))
	mapsA := newFWStateTestMaps(t, harness, agent, "maps-a", 1024)
	mapsB := newFWStateTestMaps(t, harness, agent, "maps-b", 2048)
	publishConfig(t, service, concurrencyUpdateRequest(name, mapsA, 9999))
	observer.events = make(chan mutationEvent, 16)
	requireEvent := func(operation, phase string) {
		require.Equal(t, mutationEvent{operation: operation, phase: phase},
			waitFor(t, observer.events, operation+" did not reach "+phase))
	}

	updateEntered, release := observer.blockNextMutation()
	updateDone := runAsync(tasks, func() error {
		_, err := service.UpdateConfig(t.Context(), concurrencyUpdateRequest(name, mapsB, 10000))
		return err
	})
	requireEvent("update", "waiting")
	requireEvent("update", "acquired")
	waitFor(t, updateEntered, "UpdateConfig did not reach its pause point")

	deleteDone := runAsync(tasks, func() error {
		_, err := service.DeleteConfig(t.Context(), fbtest.Receive(fwstatefb.NewDeleteConfigRequest(name)))
		return err
	})
	requireEvent("delete", "waiting")
	release()
	requireEvent("update", "releasing")
	requireEvent("delete", "acquired")
	require.NoError(t, waitFor(t, updateDone, "UpdateConfig did not finish"))
	require.NoError(t, waitFor(t, deleteDone, "DeleteConfig did not finish"))
	requireEvent("delete", "releasing")
}

func TestFWStateConcurrentReadersUpdateAndDelete(t *testing.T) {
	const name = "fwstate0"
	harness, agent := newDeleteTestHarness(t, []string{"fwstate"}, "fwstate-lifetime")
	mapsA := newFWStateTestMaps(t, harness, agent, "maps-a", 1024)
	mapsB := newFWStateTestMaps(t, harness, agent, "maps-b", 2048)
	service := newTestService(harness, agent)
	publishConfig(t, service, concurrencyUpdateRequest(name, mapsA, 9999))
	allowedSnapshots := map[fwstateStateSnapshot]struct{}{
		{mapNameV4: mapsA.v4Name(), port: 9999}: {},
	}
	updateMaps := []fwstateTestMaps{mapsB, mapsA}
	for idx := range 6 {
		allowedSnapshots[fwstateStateSnapshot{
			mapNameV4: updateMaps[idx%2].v4Name(),
			port:      10000 + uint32(idx),
		}] = struct{}{}
	}

	start := make(chan struct{})
	var group errgroup.Group
	for range 3 {
		group.Go(func() error {
			<-start
			for range 20 {
				response, err := service.ShowConfig(t.Context(), fbtest.Receive(fwstatefb.NewShowConfigRequest(name, false)))
				if err == nil {
					show := fbtest.Receive(response)
					snapshot := fwstateStateSnapshot{
						mapNameV4: string(show.MapNameV4()),
						port:      firstEndpointPort(show.SyncConfig(nil)),
					}
					if _, ok := allowedSnapshots[snapshot]; !ok {
						return fmt.Errorf("ShowConfig returned invalid snapshot %v", snapshot)
					}
				} else if status.Code(err) != codes.NotFound {
					return err
				}
				// The updates may overtake every attempt of one scrape.
				if _, err := service.Metrics(); err != nil && status.Code(err) != codes.Aborted {
					return err
				}
			}
			return nil
		})
	}
	group.Go(func() error {
		<-start
		for idx := range 6 {
			if _, err := service.UpdateConfig(t.Context(), concurrencyUpdateRequest(
				name, updateMaps[idx%2], 10000+uint32(idx),
			)); err != nil {
				return err
			}
		}
		_, err := service.DeleteConfig(t.Context(), fbtest.Receive(fwstatefb.NewDeleteConfigRequest(name)))
		return err
	})
	close(start)
	require.NoError(t, group.Wait())
	_, err := service.Metrics()
	require.NoError(t, err)
	_, err = service.ShowConfig(t.Context(), fbtest.Receive(fwstatefb.NewShowConfigRequest(name, false)))
	require.Equal(t, codes.NotFound, status.Code(err))
}
