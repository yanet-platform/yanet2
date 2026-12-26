//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"bytes"
	"encoding/binary"
	"slices"
	"testing"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/forward/controlplane/forwardshm"
	"github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
)

// Test_L3BModule_SetMSSWire verifies that only the first eligible MSS and
// the TCP checksum change, even when the value spans two checksum words.
func Test_L3BModule_SetMSSWire(t *testing.T) {
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		Workers:     1,
		CPMemory:    128 << 20,
		Devices:     []string{"port0"},
		DeviceTypes: []string{"plain"},
		Modules:     []string{"set_mss", "forward"},
	})
	owner, err := agent.Attach(dataplane.Instance(), "topology", 16<<20)
	require.NoError(t, err)
	sink, err := forwardshm.NewConfig(owner, "sink", []forwardshm.ForwardRule{{
		VlanRanges: filter.VlanRanges{{To: 4095}},
		Target:     "port0",
		Mode:       forwardshm.ModeOut,
		Src6s:      []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		Dst6s:      []xnetip.BiContiguous{filter.UnspecifiedIPv6},
	}})
	require.NoError(t, err)
	module, err := l3bshm.NewSetMSS(owner, "clamp", 1220)
	require.NoError(t, err)
	err = cpconfig.UpdateModules(owner.Instance, []*layout.CpModule{module, sink}, cpconfig.WithDelivery(dataplane.Deliver))
	if err != nil {
		require.NoError(t, l3bshm.FreeSetMSS(owner.Instance, module))
		t.Fatal(err)
	}
	dataplane.WireInput(t, owner, "port0", "test", []cpconfig.ChainModuleConfig{
		{Type: "set_mss", Name: "clamp"}, {Type: "forward", Name: "sink"},
	})
	path := zone.ModulePosition{
		Device: "port0", Pipeline: "test", Function: "test", Chain: "test_chain",
		ModuleType: "set_mss", ModuleName: "clamp",
	}
	large := []byte{2, 4, 0x05, 0xb4}
	small := []byte{2, 4, 0x03, 0xe8}
	signature := append([]byte{19, 18}, bytes.Repeat([]byte{0x55}, 16)...)
	authentication := []byte{29, 4, 1, 2}
	badTail := []byte{3, 1, 0, 0}
	const syn, synAck = 0x02, 0x12
	var drops, droppedBytes uint64
	for _, tc := range []struct {
		name    string
		flags   byte
		options []byte
		// A positive offset points to the first value byte within the options.
		change int
		drop   bool
	}{
		{"aligned", syn, large, 2, false},
		{"odd value on SYN ACK", synAck, slices.Concat([]byte{1}, large, []byte{0, 0, 0}), 3, false},
		{"first small duplicate", syn, slices.Concat(small, large), 0, false},
		{"first large duplicate", syn, slices.Concat(large, large), 2, false},
		{"equal limit", syn, []byte{2, 4, 4, 0xc4}, 0, false},
		{"no options", syn, nil, 0, false},
		{"padding only", syn, make([]byte, 4), 0, false},
		{"no MSS in 56 byte header", syn, bytes.Repeat([]byte{1}, 36), 0, false},
		{"full header", syn, bytes.Repeat([]byte{1}, 40), 0, false},
		{"MD5 before MSS", syn, slices.Concat(signature, large, []byte{0, 0}), 0, false},
		{"MD5 after MSS", syn, slices.Concat(large, signature, []byte{0, 0}), 0, false},
		{"AO before MSS", syn, slices.Concat(authentication, large), 0, false},
		{"AO after MSS", synAck, slices.Concat(large, authentication), 0, false},
		{"AO after EOL", syn, slices.Concat(large, []byte{0, 0, 0, 0}, authentication), 2, false},
		{"malformed tail after MSS", syn, slices.Concat(large, badTail), 0, true},
		{"malformed tail after AO", syn, slices.Concat(large, authentication, badTail), 0, true},
		{"invalid MD5 length", syn, slices.Concat(large, []byte{19, 4, 1, 2}), 0, true},
		{"invalid AO length", syn, slices.Concat(large, []byte{29, 3, 1, 0}), 0, true},
		{"malformed second MSS", syn, slices.Concat(large, []byte{2, 3, 1, 0}), 0, true},
		{"ACK ignores options", 0x10, slices.Concat(large, badTail), 0, false},
		{"SYN RST ignores options", 0x06, slices.Concat(large, badTail), 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			require.Zero(t, len(tc.options)%4)
			const transport = 14 + 40
			const options = transport + 20
			base := nativeFrame(t, true, layers.IPProtocolTCP, "2001:db8::1", "2001:db8::2", 10001, 443)
			frame := slices.Concat(base[:options], tc.options, []byte{0x80, 0, 1, 2, 4, 5, 0xb4, 0xff, 0x71})
			binary.BigEndian.PutUint16(frame[18:20], uint16(len(frame)-transport))
			frame[transport+12] = byte((20 + len(tc.options)) / 4 << 4)
			frame[transport+13] = tc.flags
			setMSSWireChecksum(frame)
			want := slices.Clone(frame)
			if tc.change != 0 {
				binary.BigEndian.PutUint16(want[options+tc.change:], 1220)
				setMSSWireChecksum(want)
			}
			result, err := dataplane.Round(0, 0, frame)
			require.NoError(t, err)
			if tc.drop {
				drops++
				droppedBytes += uint64(len(frame))
				require.Empty(t, result.Output)
				require.Equal(t, [][]byte{want}, result.Drop)
			} else {
				require.Empty(t, result.Drop)
				require.Equal(t, [][]byte{want}, result.Output)
			}
			dataplane.RequireModuleCounter(t, path, "malformed_mss", drops, droppedBytes)
			dataplane.RequireModuleCounter(t, path, "mss_buffer", 0, 0)
		})
	}
}

// setMSSWireChecksum sums the IPv6 pseudo-header and complete TCP segment
// in network order, padding the last odd byte only for the calculation.
func setMSSWireChecksum(frame []byte) {
	segment := frame[14+40:]
	clear(segment[16:18])
	sum := uint32(len(segment)) + uint32(layers.IPProtocolTCP)
	for idx, value := range frame[14+8:] {
		if idx%2 == 0 {
			sum += uint32(value) << 8
		} else {
			sum += uint32(value)
		}
	}
	for sum > 0xffff {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	binary.BigEndian.PutUint16(segment[16:18], ^uint16(sum))
}
