package modulebase_test

import (
	"context"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/modulebase"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// Test_NewNativeBase_AttachesAgent verifies that attaching registers the
// named agent on the requested instance and closing releases the mapping.
func Test_NewNativeBase_AttachesAgent(t *testing.T) {
	path := nativetest.NewAgentStorage(t, true, true).Path

	config := nativeAttachConfig(path, 1)
	base, err := modulebase.NewNativeBase(config, "decap", "[::1]:0")
	require.NoError(t, err)
	require.NotNil(t, base.NativeAgent())
	require.NoError(t, base.Close())

	storage, err := zone.Attach(path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, storage.Close()) })
	require.Empty(t, storage.Instances[0].Agents())
	agents := storage.Instances[1].Agents()
	require.Len(t, agents, 1)
	require.Equal(t, "decap", agents[0].Name)
	require.Equal(t, uint64(config.MemoryRequirements.Unwrap()), agents[0].MemoryLimit)
}

// Test_NewNativeBase_RefusesMissingInstance verifies that an attach to an
// instance the storage does not hold fails and leaves the storage
// unmapped.
func Test_NewNativeBase_RefusesMissingInstance(t *testing.T) {
	path := nativetest.NewAgentStorage(t, true).Path

	_, err := modulebase.NewNativeBase(nativeAttachConfig(path, 1), "decap", "[::1]:0")

	require.ErrorContains(t, err, "no dataplane instance 1")
}

// Test_NewNativeBase_WaitsForLaterInstance verifies that an attach to a
// ready instance of a storage whose later instance is not ready yet waits
// for it and then attaches, as a module does while the dataplane marks its
// instances ready one after another.
func Test_NewNativeBase_WaitsForLaterInstance(t *testing.T) {
	storage := nativetest.NewAgentStorage(t, true, false)

	synctest.Test(t, func(t *testing.T) {
		start := time.Now()
		time.AfterFunc(time.Second, func() { storage.MarkReady(1) })
		base, err := modulebase.NewNativeBase(nativeAttachConfig(storage.Path, 0), "decap", "[::1]:0")
		require.NoError(t, err)
		t.Cleanup(func() { require.NoError(t, base.Close()) })
		require.GreaterOrEqual(t, time.Since(start), time.Second, "attached before instance 1 was ready")
		require.Equal(t, 0, base.NativeAgent().Instance.Index)
	})
}

// Test_NewNativeBase_GivesUpAtReadyDeadline verifies that an attach to a
// storage whose later instance never becomes ready gives up at the
// deadline it was given, reporting the instance as not ready.
func Test_NewNativeBase_GivesUpAtReadyDeadline(t *testing.T) {
	path := nativetest.NewAgentStorage(t, true, false).Path
	synctest.Test(t, func(t *testing.T) {
		deadline := time.Now().Add(100 * time.Millisecond)
		_, err := modulebase.NewNativeBase(
			nativeAttachConfig(path, 0), "decap", "[::1]:0", modulebase.WithReadyDeadline(deadline),
		)
		require.ErrorIs(t, err, zone.ErrNotReady)
		require.Equal(t, deadline, time.Now())
	})
}

// Test_NewNativeBaseContext_ParentDeadline bounds readiness by the caller's shorter wait.
func Test_NewNativeBaseContext_ParentDeadline(t *testing.T) {
	path := nativetest.NewAgentStorage(t, true, false).Path
	synctest.Test(t, func(t *testing.T) {
		deadline := time.Now().Add(25 * time.Millisecond)
		ctx, cancel := context.WithDeadline(t.Context(), deadline)
		defer cancel()
		_, err := modulebase.NewNativeBaseContext(
			ctx, nativeAttachConfig(path, 0), "decap", "[::1]:0", modulebase.WithReadyDeadline(deadline.Add(time.Second)),
		)
		require.ErrorIs(t, err, context.DeadlineExceeded)
		require.Equal(t, deadline, time.Now())
	})
}
