//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"encoding/binary"
	"slices"
	"syscall"
	"testing"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
)

// Test_L3BModule_SetMSSSegments verifies that only accepted segments reach
// the empty balancer, which counts every such packet as an unmatched drop.
//
// Unmatched drops apply to the table-driven TCP cases. The balancer
// rejects the UDP fragment before service lookup.
func Test_L3BModule_SetMSSSegments(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     1,
		CPMemory:    128 << 20,
		Devices:     []string{"port0"},
		Modules:     []string{"set_mss", "l3b"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table", "l3b_ownership"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "l3b", 16<<20)
	require.NoError(t, err)
	clamp, err := l3bshm.NewSetMSS(owner, "clamp", 1220)
	require.NoError(t, err)
	balancer, err := l3bshm.NewConfig(owner, "empty", nil)
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{clamp, balancer}, cpconfig.WithDelivery(dataplane.Deliver)))
	dataplane.WireInput(t, owner, "port0", "test", []cpconfig.ChainModuleConfig{
		{Type: "set_mss", Name: "clamp"}, {Type: "l3b", Name: "empty"},
	})
	step := zone.ModulePosition{
		Device: "port0", Pipeline: "test", Function: "test", Chain: "test_chain",
		ModuleType: "set_mss", ModuleName: "clamp",
	}
	next := step
	next.ModuleType, next.ModuleName = "l3b", "empty"
	const hop, destination, fragment = 0, 60, 44
	const rewrite, unchanged, malformed, buffer = "rewrite", "unchanged", "malformed_mss", "mss_buffer"
	large := []byte{2, 4, 5, 180}
	odd := []byte{1, 2, 4, 5, 180, 0, 0, 0}
	var passed, passedBytes, invalid, invalidBytes, blocked, blockedBytes uint64
	for _, tc := range []struct {
		name       string
		extensions []byte
		options    []byte
		headBytes  int
		indirect   bool
		outcome    string
	}{
		{"split value", nil, large, 3, true, buffer},
		{"split odd value after extensions", []byte{hop, destination}, odd, 4, true, buffer},
		{"odd value ends at boundary", []byte{hop, destination}, odd, 5, false, rewrite},
		{"split low value", nil, []byte{2, 4, 3, 232}, 3, true, unchanged},
		{"AO in tail suppresses write", nil, slices.Concat(large, []byte{29, 4, 1, 2}), 3, true, unchanged},
		{"bad tail precedes buffer error", nil, slices.Concat(large, []byte{3, 1, 0, 0}), 3, true, malformed},
		{"bad tail prevents head change", nil, slices.Concat(large, []byte{3, 1, 0, 0}), 4, false, malformed},
		{"atomic fragment", []byte{fragment}, large, 0, false, rewrite},
		{"misplaced hop header", []byte{destination, hop}, large, 0, false, malformed},
		{"eight extensions", slices.Repeat([]byte{destination}, 8), large, 0, false, rewrite},
		{"ninth extension", slices.Repeat([]byte{destination}, 9), large, 0, false, malformed},
		{"contiguous control", nil, large, 0, false, rewrite},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const transport = 14 + 40
			const options = transport + 20
			base := nativeFrame(t, true, layers.IPProtocolTCP, "2001:db8::1", "2001:db8::2", 10001, 443)
			build := func(change bool) []byte {
				frame := slices.Concat(base[:options], tc.options, []byte{1, 2, 3, 4, 5})
				frame[transport+12] = byte((20 + len(tc.options)) / 4 << 4)
				frame[transport+13] = 2
				if change {
					value := options + 2
					if tc.options[0] == 1 {
						value++
					}
					binary.BigEndian.PutUint16(frame[value:], 1220)
				}
				// IPv6 extensions do not contribute to the TCP pseudo-header length.
				setMSSWireChecksum(frame)
				for _, extension := range slices.Backward(tc.extensions) {
					header := []byte{frame[20], 0, 0, 0, 0, 0, 0, 0}
					frame = slices.Concat(frame[:transport], header, frame[transport:])
					frame[20] = extension
				}
				binary.BigEndian.PutUint16(frame[18:20], uint16(len(frame)-transport))
				return frame
			}
			frame := build(false)
			want := build(tc.outcome == rewrite)
			if tc.headBytes > 0 {
				cut := options + 8*len(tc.extensions) + tc.headBytes
				refused, err := dataplane.WholeSegmentedRound(0, 0, [][]byte{frame[:cut], frame[cut:]})
				require.ErrorIs(t, err, nativetest.ErrRefused)
				require.ErrorIs(t, err, syscall.EINVAL)
				require.Nil(t, refused)
			}
			// An indirect frame reaches the write guard without a chain.
			var result *nativetest.RoundResult
			var err error
			if tc.indirect {
				result, err = dataplane.IndirectRound(frame)
			} else {
				result, err = dataplane.WholeSegmentedRound(0, 0, [][]byte{frame})
			}
			require.NoError(t, err)
			length := uint64(len(frame))
			switch tc.outcome {
			case malformed:
				invalid++
				invalidBytes += length
			case buffer:
				blocked++
				blockedBytes += length
			case rewrite, unchanged:
				passed++
				passedBytes += length
			}
			require.Empty(t, result.Output)
			require.Equal(t, [][]byte{want}, result.Drop)
			dataplane.RequireModuleCounter(t, step, malformed, invalid, invalidBytes)
			dataplane.RequireModuleCounter(t, step, buffer, blocked, blockedBytes)
			// The downstream drop does not undo the complete frame handed off by set_mss.
			dataplane.RequireModuleCounter(t, step, "tx", passed, passedBytes)
			dataplane.RequireModuleCounter(t, step, "drop", invalid+blocked, invalidBytes+blockedBytes)
			dataplane.RequireModuleCounter(t, step, "rx", passed+invalid+blocked, passedBytes+invalidBytes+blockedBytes)
			for _, metric := range []string{"rx", "drop", "no_match"} {
				dataplane.RequireModuleCounter(t, next, metric, passed, passedBytes)
			}
		})
	}

	t.Run("only non-initial UDP fragment reaches the balancer", func(t *testing.T) {
		const transport = 14 + 40
		frame := nativeFrame(t, true, layers.IPProtocolUDP, "2001:db8::1", "2001:db8::2", 10001, 443)
		frame[20] = fragment
		copy(frame[transport:], []byte{byte(layers.IPProtocolUDP), 0, 0, 8, 0, 0, 0, 1})
		length := uint64(len(frame))
		result, err := dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		require.Equal(t, [][]byte{frame}, result.Drop)
		dataplane.RequireModuleCounter(t, step, "tx", passed+1, passedBytes+length)
		dataplane.RequireModuleCounter(t, next, "fragment", 1, length)

		copy(frame[transport:], []byte{byte(layers.IPProtocolTCP), 0, 0, 24, 0, 0, 0, 2})
		result, err = dataplane.Round(0, 0, frame)
		require.NoError(t, err)
		require.Equal(t, [][]byte{frame}, result.Drop)
		dataplane.RequireModuleCounter(t, step, malformed, invalid+1, invalidBytes+length)
		dataplane.RequireModuleCounter(t, step, "tx", passed+1, passedBytes+length)
	})
}
