package vxlan_test

import (
	"testing"

	"github.com/stretchr/testify/require"

	vxlanfb "github.com/yanet-platform/yanet2/modules/vxlan/controlplane/vxlanfb/v1"
)

// FuzzVXLAN starts with valid tunnels so mutations also exercise inner parsing.
func FuzzVXLAN(f *testing.F) {
	harness, service, _ := setupVXLAN(f, encapsulation())
	seeds, err := harness.Round(0, 0, frames()...)
	require.NoError(f, err)
	require.NotEmpty(f, seeds.Output)
	for _, frame := range seeds.Output {
		f.Add(frame)
	}
	publish(f, service, &vxlanfb.SettingsT{Vni: 0xffffff, DstPort: 4789})
	f.Fuzz(func(t *testing.T, frame []byte) { harness.FuzzRound(t, 0, 0, frame) })
}
