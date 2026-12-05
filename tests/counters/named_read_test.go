package counters_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// Test_DeviceCounters_NameReadSpansEveryWorker verifies that the C API returns
// the device's counters separately for every dataplane worker.
func Test_DeviceCounters_NameReadSpansEveryWorker(t *testing.T) {
	const workerCount = 4
	reader := bulkCopyHarness(t, workerCount)
	workers, err := reader.read([]zone.CounterTag{
		{Key: "device", Value: "port0"},
		{Key: "kind", Value: "device"},
	}, nil)
	require.NoError(t, err)
	require.Len(t, workers, workerCount)
	for _, groups := range workers {
		require.Len(t, groups, 1)
		require.NotEmpty(t, groups[0].Counters)
		for _, counter := range groups[0].Counters {
			require.Len(t, counter.Values, 1)
			require.NotEmpty(t, counter.Values[0])
		}
	}
}

// Test_DeviceCounters_UnknownNameIsEmpty verifies that each worker's C snapshot
// is empty when no storage carries the requested device name.
func Test_DeviceCounters_UnknownNameIsEmpty(t *testing.T) {
	reader := bulkCopyHarness(t, 2)
	workers, err := reader.read([]zone.CounterTag{
		{Key: "device", Value: "no-such-device"},
		{Key: "kind", Value: "device"},
	}, nil)
	require.NoError(t, err)
	require.Len(t, workers, 2)
	for _, groups := range workers {
		require.NotNil(t, groups)
		require.Empty(t, groups)
	}
}
