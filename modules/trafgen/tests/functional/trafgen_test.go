package trafgen_test

import (
	"bytes"
	"net/netip"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	trafgen "github.com/yanet-platform/yanet2/modules/trafgen/controlplane"
	trafgenfb "github.com/yanet-platform/yanet2/modules/trafgen/controlplane/trafgenfb/v1"
)

func setupTrafgen(t testing.TB, settings *trafgenfb.SettingsT) (*nativetest.Dataplane, *trafgen.TrafgenService) {
	t.Helper()
	harness := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    64 << 20,
		DPMemory:    4 << 20,
		Workers:     2,
		Devices:     []string{"port0"},
		Modules:     []string{"trafgen", "forward"},
		DeviceTypes: []string{"plain"},
	})
	owner, err := agent.Attach(harness.Instance(), "trafgen-module", 8<<20)
	require.NoError(t, err)
	deliver := cpconfig.WithDelivery(harness.Deliver)
	service := trafgen.NewTrafgenService(trafgen.NewBackend(owner, deliver))
	publish(t, service, settings)
	sink, err := forwardshm.NewConfig(owner, "sink", []forwardshm.ForwardRule{{
		VlanRanges: filter.VlanRanges{{To: 4095}},
		Target:     "port0",
		Mode:       forwardshm.ModeOut,
		Counter:    "egress",
		Devices:    filter.Devices{{Name: "port0"}},
	}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{sink}, deliver))
	harness.WireInput(t, owner, "port0", "input", []cpconfig.ChainModuleConfig{
		{Type: "trafgen", Name: "config"},
		{Type: "forward", Name: "sink"},
	})
	return harness, service
}

func frames() [][]byte {
	return nativetest.FuzzSeeds(
		nativetest.FuzzFlow{Source: netip.MustParseAddr("192.0.2.1"), Destination: netip.MustParseAddr("192.0.2.2")},
		nativetest.FuzzFlow{Source: netip.MustParseAddr("2001:db8::1"), Destination: netip.MustParseAddr("2001:db8::2")},
	)
}

func publish(t testing.TB, service *trafgen.TrafgenService, settings *trafgenfb.SettingsT) {
	t.Helper()
	_, err := service.UpdateConfig(t.Context(), fbtest.Receive(trafgenfb.NewUpdateConfigRequest("config", settings)))
	require.NoError(t, err)
}

// Test_Trafgen_IdleWorkers verifies that two workers share the configured
// rate without RX traffic and stop generating after a zero-rate replacement.
func Test_Trafgen_IdleWorkers(t *testing.T) {
	packets := frames()[:2]
	settings := &trafgenfb.SettingsT{RatePps: 1000, Data: bytes.Join(packets, nil), Lengths: []uint32{uint32(len(packets[0])), uint32(len(packets[1]))}}
	harness, service := setupTrafgen(t, settings)
	_, err := service.UpdateConfig(t.Context(), fbtest.Receive(trafgenfb.NewUpdateConfigRequest("config", &trafgenfb.SettingsT{Data: []byte{1}, Lengths: []uint32{2}})))
	require.Equal(t, codes.InvalidArgument, status.Code(err))
	start := time.Unix(1700000000, 0)
	for tick := range 5 {
		require.NoError(t, harness.SetTime(start.Add(time.Duration(tick)*time.Millisecond)))
		for worker := range 2 {
			result, err := harness.Round(worker, 0)
			require.NoError(t, err)
			require.Empty(t, result.Drop)
			if tick == 2 || tick == 4 {
				require.Equal(t, [][]byte{packets[tick/2-1]}, result.Output)
			} else {
				require.Empty(t, result.Output)
			}
		}
	}
	settings.RatePps = 0
	publish(t, service, settings)
	for tick := range 2 {
		require.NoError(t, harness.SetTime(start.Add(time.Duration(tick+1)*time.Second)))
		result, err := harness.Round(0, 0, packets[0])
		require.NoError(t, err)
		require.Equal(t, packets[:1], result.Output)
	}
}
