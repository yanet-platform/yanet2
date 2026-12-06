package bundle_test

import (
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/bundle"
	"github.com/yanet-platform/yanet2/controlplane/ffi/ffitest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	blackhole "github.com/yanet-platform/yanet2/modules/blackhole/controlplane"
	decap "github.com/yanet-platform/yanet2/modules/decap/controlplane"
	dscp "github.com/yanet-platform/yanet2/modules/dscp/controlplane"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
)

// Test_NewBundle_ReleasedOnLaterFailure verifies that a later constructor
// failure closes an earlier real module service and releases its mapping.
func Test_NewBundle_ReleasedOnLaterFailure(t *testing.T) {
	decapConfig := decap.DefaultConfig()
	decapConfig.InstanceID = xcfg.NewRequired(uint32(0))
	decapConfig.MemoryPath = xcfg.MustNonEmptyString(ffitest.NewStorage(t, ffitest.StorageTypes{}))
	dscpConfig := dscp.DefaultConfig()
	dscpConfig.InstanceID = xcfg.NewRequired(uint32(0))
	dscpConfig.MemoryPath = decapConfig.MemoryPath
	blackholeConfig := blackhole.DefaultConfig()
	blackholeConfig.InstanceID = xcfg.NewRequired(uint32(0))
	blackholeConfig.MemoryPath = xcfg.MustNonEmptyString(filepath.Join(t.TempDir(), "missing"))

	result, err := bundle.NewBundle(bundle.ModulesConfig{
		Decap:     xcfg.NewOptional(*decapConfig),
		DSCP:      xcfg.NewOptional(*dscpConfig),
		Blackhole: xcfg.NewOptional(*blackholeConfig),
	}, bundle.DevicesConfig{})
	require.Nil(t, result)
	require.ErrorIs(t, err, os.ErrNotExist)
	require.ErrorContains(t, err, "blackhole module")
}

// Test_NewBundle_L3BHonorsReadyDeadline verifies that a later unready instance
// stops bundle startup at the caller's deadline even if L3B's instance is ready.
func Test_NewBundle_L3BHonorsReadyDeadline(t *testing.T) {
	ready := uint32(1)
	config := l3b.DefaultConfig()
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.MemoryPath = xcfg.MustNonEmptyString(ffitest.NewStorage(t, ffitest.StorageTypes{
		InstanceCount:      2,
		ReadyInstanceCount: &ready,
	}))
	deadline := time.Now().Add(100 * time.Millisecond)
	done := make(chan error, 1)
	go func() {
		_, err := bundle.NewBundle(bundle.ModulesConfig{L3B: xcfg.NewOptional(*config)},
			bundle.DevicesConfig{}, bundle.WithReadyDeadline(deadline),
		)
		done <- err
	}()

	select {
	case err := <-done:
		require.ErrorIs(t, err, zone.ErrNotReady)
	case <-time.After(5 * time.Second):
		t.Fatal("L3B attachment waited past the bundle deadline")
	}
}
