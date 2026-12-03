package bundle_test

import (
	"io"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
	"gopkg.in/yaml.v3"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/bundle"
	"github.com/yanet-platform/yanet2/controlplane/ffi/ffitest"
	blackhole "github.com/yanet-platform/yanet2/modules/blackhole/controlplane"
	decap "github.com/yanet-platform/yanet2/modules/decap/controlplane"
	dscp "github.com/yanet-platform/yanet2/modules/dscp/controlplane"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	l3bv1 "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v1"
)

// Test_NewBundle_LegacyL3BStaysProxied verifies that the default L3B mode
// contributes only the v1 module to the director's proxy registration path.
func Test_NewBundle_LegacyL3BStaysProxied(t *testing.T) {
	config := l3b.DefaultConfig()
	config.InstanceID = xcfg.NewRequired(uint32(0))
	config.MemoryPath = xcfg.MustNonEmptyString(ffitest.NewStorage(t, ffitest.StorageTypes{}))

	result, err := bundle.NewBundle(bundle.ModulesConfig{
		L3B: xcfg.NewOptional(*config),
	}, bundle.DevicesConfig{})
	require.NoError(t, err)
	services := result.Services()
	for _, service := range services {
		if closer, ok := service.(io.Closer); ok {
			t.Cleanup(func() { require.NoError(t, closer.Close()) })
		}
	}
	require.Len(t, services, 1)
	require.Equal(t, []string{l3bv1.L3BService_ServiceDesc.ServiceName}, services[0].ServicesNames())
	require.Empty(t, result.GatewayOptions())
}

// Test_NewBundle_PublisherV2RefusesLegacy verifies that the constructor
// rejects a decoded v2 selection even when the caller skipped validation.
func Test_NewBundle_PublisherV2RefusesLegacy(t *testing.T) {
	var config bundle.ModulesConfig
	require.NoError(t, yaml.Unmarshal([]byte("l3b:\n  publisher_v2: {}\n"), &config))
	result, err := bundle.NewBundle(config, bundle.DevicesConfig{})
	require.Nil(t, result)
	require.ErrorIs(t, err, bundle.ErrPublisherV2BackendRequired)
}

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
