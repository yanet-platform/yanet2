package l3b_test

import (
	"encoding/binary"
	"encoding/hex"
	"hash/crc32"
	"math"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	decap "github.com/yanet-platform/yanet2/modules/decap/controlplane"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3b_HashVectors observes every bit of the selector through the outer destination.
func Test_L3b_HashVectors(t *testing.T) {
	h := nativetest.NewDataplane(t, nativetest.Config{Devices: []string{"port0"}, DeviceTypes: []string{"plain"}, Modules: []string{"l3b", "forward", "decap"}, ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table", "l3b_ownership"}})
	a := attachTestAgent(t, h, "hash", l3bMemSize)
	env := compatEnv{h: h, agent: a}
	servers := make([]objectshm.RealServer, 2)
	for idx := range servers {
		servers[idx] = objectshm.RealServer{Type: objectshm.IPv4, DestinationAddress: netip.AddrFrom4([4]byte{203, 0, 113, byte(idx + 1)}), SourceNet: xnetip.MustParseNetwork("192.0.2.0/24")}
	}
	create := func(name string, flags uint32) *testService {
		svc, _ := newVirtualService(t, a, name, objectshm.VirtualServiceConfig{SourceFilterRules: []objectshm.SourceFilterRule{{Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4}, Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6}, PortRanges: filter.PortRanges{{From: 0, To: 65535}}}}, RealServers: servers, Flags: flags | objectshm.UDPOps, HashMask: math.MaxUint32, IndexMask: math.MaxUint32, RingCapacity: 113})
		require.NoError(t, svc.Publish())
		return svc
	}
	ordinary := create("ports", 0)
	portless := create("l3", objectshm.PureL3)
	env.compatModule(t, compatRoute{"198.51.100.2", 6, "ports"}, compatRoute{"2001:db8::2", 17, "ports"}, compatRoute{"198.51.100.3", 6, "l3"}, compatRoute{"198.51.100.3", 17, "l3"})
	sink, err := newForwardBackend(a).Update("sink", forward.RuleSet{Compiled: catchAllForwardRules("port0")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sink.Free() })
	var chain []cpconfig.ChainModuleConfig
	for _, name := range []string{"first", "second"} {
		dec, err := decap.NewBackend(a.Native, a.Delivery).Update(name, decap.PrefixSets{Prefixes6: []netip.Prefix{netip.MustParsePrefix("2001:db8:1::2/128")}})
		require.NoError(t, err)
		t.Cleanup(func() { _ = dec.Free() })
		chain = append(chain, cpconfig.ChainModuleConfig{Type: "decap", Name: name})
	}
	h.WireInput(t, a.Native, "port0", "test", append(chain, cpconfig.ChainModuleConfig{Type: "l3b", Name: "test"}, cpconfig.ChainModuleConfig{Type: "forward", Name: "sink"}))
	wrap := func(inner []byte, label uint32) []byte {
		outer := classifyFrame("2001:db8:1::1", "2001:db8:1::2", 0, 0, 41, 0, nil)[:54]
		binary.BigEndian.PutUint32(outer[14:], 0x60000000|label)
		binary.BigEndian.PutUint16(outer[18:], uint16(len(inner)-14))
		return append(outer, inner[14:]...)
	}
	v6 := classifyFrame("2001:db8::1", "2001:db8::2", 12345, 53, 17, 0, nil)
	binary.BigEndian.PutUint32(v6[14:], 0x600abcd0)
	const addr6 = "20010db800000000000000000000000120010db8000000000000000000000002"
	for _, tc := range []struct {
		name    string
		svc     *testService
		frame   []byte
		encoded string
		golden  uint32
	}{
		{"tcp", ordinary, classifyFrame("192.0.2.1", "198.51.100.2", 12345, 443, 6, 2, nil), "06c0000201c6336402303901bb00000000", 0x9fa1ee17},
		{"outer", ordinary, wrap(v6, 0x12345), "11" + addr6 + "3039003545230100", 0xa958a3f6},
		{"nested", ordinary, wrap(wrap(v6, 0x12345), 0x45678), "11" + addr6 + "3039003545230100", 0xa958a3f6},
		{"inner", ordinary, v6, "11" + addr6 + "3039003500000000", 0xbc51c44a},
		{"extension", ordinary, withIPv6Extensions(v6, makeL3bIPv6Extensions(1), 17), "3c" + addr6 + "3039003500000000", 0x4eab48ea},
		{"portless-tcp", portless, classifyFrame("192.0.2.1", "198.51.100.3", 12345, 443, 6, 2, nil), "06c0000201c633640300000000", 0},
		{"portless-udp", portless, classifyFrame("192.0.2.1", "198.51.100.3", 54321, 80, 17, 0, nil), "11c0000201c633640300000000", 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			data, err := hex.DecodeString(tc.encoded)
			require.NoError(t, err)
			want := ^crc32.Update(math.MaxUint32, crc32.MakeTable(crc32.Castagnoli), data)
			if tc.golden != 0 {
				require.Equal(t, tc.golden, want)
			}
			// These coprime lengths have product > 2^32. Only one slot selects server two.
			for _, length := range []uint32{101, 103, 107, 109, 113} {
				ring := make([]uint32, length)
				ring[want%length] = 1
				require.NoError(t, tc.svc.UpdateRing(ring))
				result, err := h.Round(0, 0, tc.frame)
				require.NoError(t, err)
				require.Len(t, result.Output, 1)
				require.Equal(t, []byte{203, 0, 113, 2}, result.Output[0][30:34], "crc=%08x length=%d", want, length)
			}
		})
	}
}
