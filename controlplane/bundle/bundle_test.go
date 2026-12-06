package bundle_test

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/c2h5oh/datasize"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/controlplane/bundle"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	blackhole "github.com/yanet-platform/yanet2/modules/blackhole/controlplane"
	decap "github.com/yanet-platform/yanet2/modules/decap/controlplane"
	dscp "github.com/yanet-platform/yanet2/modules/dscp/controlplane"
)

// Test_NewBundle_ReleasedOnLaterFailure verifies that a later constructor
// failure releases the mappings of both previously constructed modules.
func Test_NewBundle_ReleasedOnLaterFailure(t *testing.T) {
	storage := nativetest.NewAgentStorage(t, true)
	decapConfig := decap.DefaultConfig()
	decapConfig.InstanceID = xcfg.NewRequired(uint32(0))
	decapConfig.MemoryPath = xcfg.MustNonEmptyString(storage.Path)
	decapConfig.MemoryRequirements = xcfg.MustNonZero(datasize.MB)
	dscpConfig := dscp.DefaultConfig()
	dscpConfig.AttachConfig = decapConfig.AttachConfig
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

	mapping, err := zone.Attach(storage.Path)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, mapping.Close()) })
	var names []string
	for _, agent := range mapping.Instances[0].Agents() {
		names = append(names, agent.Name)
	}
	require.ElementsMatch(t, []string{"decap", "dscp"}, names)
}
