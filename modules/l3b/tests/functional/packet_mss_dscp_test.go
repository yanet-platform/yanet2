package l3b_test

import (
	"bytes"
	"encoding/binary"
	"fmt"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/modules/dscp/controlplane/dscpshm"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
)

type mssDSCPHarness struct {
	h     *nativetest.Dataplane
	agent *testAgent
	clamp *layout.CpModule
	l3b   *testModule
	dscp  *layout.CpModule
}

// newMSSDSCHarness clamps MSS before L3B encapsulates traffic to a single
// real, then applies the DSCP policy to the outer header.
func newMSSDSCHarness(t *testing.T, outer4 bool, limit uint16, dscpConfig dscpshm.Config) *mssDSCPHarness {
	t.Helper()
	harness := nativetest.NewDataplane(t, nativetest.Config{
		Devices:     []string{"port0"},
		Modules:     []string{"set_mss", "l3b", "dscp", "forward"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table", "l3b_ownership"},
	})
	agent := attachTestAgent(t, harness, "l3b-mss-dscp", l3bMemSize)
	publishBufferService(t, agent, "svc", outer4, false)

	clamp, err := moduleshm.NewSetMSS(agent.Native, "clamp", limit)
	require.NoError(t, err)
	t.Cleanup(func() { _ = moduleshm.FreeSetMSS(agent.Native.Instance, clamp) })

	l3bModule, err := newTestModule(agent, "test")
	require.NoError(t, err)
	require.NoError(t, l3bModule.Update(bufferRules("svc")))
	t.Cleanup(func() { _ = l3bModule.Free() })

	dscpModule, err := dscpshm.NewConfig(agent.Native, "mark", dscpConfig)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dscpshm.FreeConfig(dscpModule) })

	require.NoError(t, agent.UpdateModules([]*layout.CpModule{
		clamp,
		l3bModule.Module(),
		dscpModule,
	}))

	sinkBackend := newForwardBackend(agent)
	sinkHandle, err := sinkBackend.Update("sink", forward.RuleSet{Compiled: catchAllForwardRules("port0")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sinkHandle.Free() })

	harness.WireInput(t, agent.Native, "port0", "test", []cpconfig.ChainModuleConfig{
		{Type: "set_mss", Name: "clamp"},
		{Type: "l3b", Name: "test"},
		{Type: "dscp", Name: "mark"},
		{Type: "forward", Name: "sink"},
	})
	return &mssDSCPHarness{h: harness, agent: agent, clamp: clamp, l3b: l3bModule, dscp: dscpModule}
}

// setDSCP changes the marking policy without replacing the clamp or L3B.
func (m *mssDSCPHarness) setDSCP(t *testing.T, config dscpshm.Config) {
	t.Helper()
	module, err := dscpshm.NewConfig(m.agent.Native, "mark", config)
	require.NoError(t, err)
	t.Cleanup(func() { _ = dscpshm.FreeConfig(module) })
	require.NoError(t, m.agent.UpdateModules([]*layout.CpModule{
		m.clamp,
		m.l3b.Module(),
		module,
	}))
	m.dscp = module
}

// mssDSCPSnapshot returns packet and byte totals by module and metric
// for the fixture's MSS clamp, load balancer and DSCP marker.
//
// Keys are "clamp" (with malformed-MSS and MSS-buffer counters), "test" and
// "mark"; the three named modules must be present. Receive, transmit and drop
// are common metrics, and each value is a {packets, bytes} pair.
func mssDSCPSnapshot(t *testing.T, harness *mssDSCPHarness) map[string]map[string][2]uint64 {
	t.Helper()
	return map[string]map[string][2]uint64{
		"clamp": bufferModuleCounts(t, harness.h.Instance(), "clamp",
			[]string{"rx", "tx", "drop", "malformed_mss", "mss_buffer"}),
		"test": bufferModuleCounts(t, harness.h.Instance(), "test",
			[]string{"rx", "tx", "drop"}),
		"mark": bufferModuleCounts(t, harness.h.Instance(), "mark",
			[]string{"rx", "tx", "drop"}),
	}
}

// mssDSCPRequireForward counts tunnel bytes only from L3B output onward.
func mssDSCPRequireForward(
	t *testing.T,
	harness *mssDSCPHarness,
	before map[string]map[string][2]uint64,
	inputLen, outputLen int,
) {
	t.Helper()
	bufferRequireDelta(t, harness.h.Instance(), "clamp", before["clamp"], map[string][2]uint64{
		"rx":            {1, uint64(inputLen)},
		"tx":            {1, uint64(inputLen)},
		"drop":          {0, 0},
		"malformed_mss": {0, 0},
		"mss_buffer":    {0, 0},
	})
	bufferRequireDelta(t, harness.h.Instance(), "test", before["test"], map[string][2]uint64{
		"rx":   {1, uint64(inputLen)},
		"tx":   {1, uint64(outputLen)},
		"drop": {0, 0},
	})
	bufferRequireDelta(t, harness.h.Instance(), "mark", before["mark"], map[string][2]uint64{
		"rx":   {1, uint64(outputLen)},
		"tx":   {1, uint64(outputLen)},
		"drop": {0, 0},
	})
}

// mssDSCPRequireClampDrop expects only the clamp to count the rejected frame.
func mssDSCPRequireClampDrop(
	t *testing.T,
	harness *mssDSCPHarness,
	before map[string]map[string][2]uint64,
	inputLen int,
	reason string,
) {
	t.Helper()
	clamp := map[string][2]uint64{
		"rx":            {1, uint64(inputLen)},
		"tx":            {0, 0},
		"drop":          {1, uint64(inputLen)},
		"malformed_mss": {0, 0},
		"mss_buffer":    {0, 0},
	}
	clamp[reason] = [2]uint64{1, uint64(inputLen)}
	bufferRequireDelta(t, harness.h.Instance(), "clamp", before["clamp"], clamp)
	for _, module := range []string{"test", "mark"} {
		bufferRequireDelta(t, harness.h.Instance(), module, before[module], map[string][2]uint64{
			"rx":   {0, 0},
			"tx":   {0, 0},
			"drop": {0, 0},
		})
	}
}

// mssDSCPRound checks that processing one frame leaves the pool count intact.
func mssDSCPRound(t *testing.T, harness *mssDSCPHarness, frame []byte) *nativetest.RoundResult {
	t.Helper()
	poolBefore, err := harness.h.PoolCount()
	require.NoError(t, err)
	result, err := harness.h.Round(0, 0, frame)
	require.NoError(t, err)
	require.Equal(t, poolBefore, result.OutstandingMbufs)
	return result
}

// mssDSCPInternetChecksum requires even lengths except for the final chunk.
func mssDSCPInternetChecksum(chunks ...[]byte) uint16 {
	var sum uint32
	for _, chunk := range chunks {
		for idx := 0; idx < len(chunk); idx += 2 {
			word := uint16(chunk[idx]) << 8
			if idx+1 < len(chunk) {
				word |= uint16(chunk[idx+1])
			}
			sum += uint32(word)
		}
	}
	for sum > 0xffff {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return ^uint16(sum)
}

// mssDSCPIPv6TCPChecksum assumes TCP follows the fixed IPv6 header directly.
func mssDSCPIPv6TCPChecksum(ip []byte) uint16 {
	payloadLen := int(binary.BigEndian.Uint16(ip[4:6]))
	var pseudo [40]byte
	copy(pseudo[0:16], ip[8:24])
	copy(pseudo[16:32], ip[24:40])
	binary.BigEndian.PutUint32(pseudo[32:36], uint32(payloadLen))
	pseudo[39] = ip[6]
	return mssDSCPInternetChecksum(pseudo[:], ip[40:40+payloadLen])
}

// mssDSCPIPv4TCPChecksum assumes a 20-byte IPv4 header without options.
func mssDSCPIPv4TCPChecksum(ip []byte) uint16 {
	tcpLen := int(binary.BigEndian.Uint16(ip[2:4])) - 20
	var pseudo [12]byte
	copy(pseudo[0:4], ip[12:16])
	copy(pseudo[4:8], ip[16:20])
	pseudo[9] = ip[9]
	binary.BigEndian.PutUint16(pseudo[10:12], uint16(tcpLen))
	return mssDSCPInternetChecksum(pseudo[:], ip[20:20+tcpLen])
}

// mssDSCPBuildIPv6TCP targets port 443 and requires 4-byte option alignment.
func mssDSCPBuildIPv6TCP(
	t *testing.T,
	sourcePort uint16,
	tcpFlags byte,
	options []byte,
	payload []byte,
	trafficClass byte,
	flowLabel uint32,
) []byte {
	t.Helper()
	require.Zero(t, len(options)%4)
	tcpLen := 20 + len(options) + len(payload)
	frame := make([]byte, 14+40+tcpLen)
	copy(frame[0:6], []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66})
	copy(frame[6:12], []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff})
	binary.BigEndian.PutUint16(frame[12:14], 0x86dd)
	ip := frame[14:]
	binary.BigEndian.PutUint32(ip[0:4], 0x60000000|uint32(trafficClass)<<20|(flowLabel&0xfffff))
	binary.BigEndian.PutUint16(ip[4:6], uint16(tcpLen))
	ip[6], ip[7] = 6, 64
	copy(ip[8:24], netip.MustParseAddr("2001:db8::1").AsSlice())
	copy(ip[24:40], netip.MustParseAddr("2001:db8:1::1").AsSlice())
	tcp := frame[54:]
	binary.BigEndian.PutUint16(tcp[0:2], sourcePort)
	binary.BigEndian.PutUint16(tcp[2:4], 443)
	binary.BigEndian.PutUint32(tcp[4:8], 1)
	if tcpFlags&0x10 != 0 {
		binary.BigEndian.PutUint32(tcp[8:12], 1)
	}
	tcp[12] = byte((20 + len(options)) / 4 << 4)
	tcp[13] = tcpFlags
	binary.BigEndian.PutUint16(tcp[14:16], 1024)
	copy(tcp[20:], options)
	copy(tcp[20+len(options):], payload)
	binary.BigEndian.PutUint16(tcp[16:18], mssDSCPIPv6TCPChecksum(ip))
	return frame
}

// mssDSCPBuildIPv4TCP targets port 443 and requires 4-byte option alignment.
func mssDSCPBuildIPv4TCP(
	t *testing.T,
	sourcePort uint16,
	tcpFlags byte,
	options []byte,
	payload []byte,
	trafficClass byte,
) []byte {
	t.Helper()
	require.Zero(t, len(options)%4)
	tcpLen := 20 + len(options) + len(payload)
	totalLen := 20 + tcpLen
	frame := make([]byte, 14+totalLen)
	copy(frame[0:6], []byte{0x11, 0x22, 0x33, 0x44, 0x55, 0x66})
	copy(frame[6:12], []byte{0xaa, 0xbb, 0xcc, 0xdd, 0xee, 0xff})
	binary.BigEndian.PutUint16(frame[12:14], 0x0800)
	ip := frame[14:]
	ip[0], ip[1] = 0x45, trafficClass
	binary.BigEndian.PutUint16(ip[2:4], uint16(totalLen))
	binary.BigEndian.PutUint16(ip[4:6], 0x1234)
	ip[6], ip[7] = 0x40, 0
	ip[8], ip[9] = 64, 6
	copy(ip[12:16], netip.MustParseAddr("10.0.0.1").AsSlice())
	copy(ip[16:20], netip.MustParseAddr("192.168.1.1").AsSlice())
	binary.BigEndian.PutUint16(ip[10:12], mssDSCPInternetChecksum(ip[:20]))
	tcp := frame[34:]
	binary.BigEndian.PutUint16(tcp[0:2], sourcePort)
	binary.BigEndian.PutUint16(tcp[2:4], 443)
	binary.BigEndian.PutUint32(tcp[4:8], 1)
	if tcpFlags&0x10 != 0 {
		binary.BigEndian.PutUint32(tcp[8:12], 1)
	}
	tcp[12] = byte((20 + len(options)) / 4 << 4)
	tcp[13] = tcpFlags
	binary.BigEndian.PutUint16(tcp[14:16], 1024)
	copy(tcp[20:], options)
	copy(tcp[20+len(options):], payload)
	binary.BigEndian.PutUint16(tcp[16:18], mssDSCPIPv4TCPChecksum(ip))
	return frame
}

// mssDSCPOptionMSS encodes the four-byte MSS option in network order.
func mssDSCPOptionMSS(value uint16) []byte {
	return []byte{2, 4, byte(value >> 8), byte(value)}
}

// mssDSCPRewrittenFrame copies an untagged Ethernet frame, replaces the MSS
// and recomputes the TCP checksum assuming TCP follows the base IP header.
//
// It assumes fixed 14-byte Ethernet and a base IP header (20-byte IPv4 for
// 0x0800, otherwise 40-byte IPv6); the caller supplies the two-byte MSS
// value's absolute byte offset from the start of the Ethernet frame.
func mssDSCPRewrittenFrame(t *testing.T, frame []byte, valueOffset int, newValue uint16) []byte {
	t.Helper()
	want := bytes.Clone(frame)
	binary.BigEndian.PutUint16(want[valueOffset:valueOffset+2], newValue)
	ip := want[14:]
	if binary.BigEndian.Uint16(want[12:14]) == 0x0800 {
		tcp := ip[20:]
		binary.BigEndian.PutUint16(tcp[16:18], 0)
		binary.BigEndian.PutUint16(tcp[16:18], mssDSCPIPv4TCPChecksum(ip))
	} else {
		tcp := ip[40:]
		binary.BigEndian.PutUint16(tcp[16:18], 0)
		binary.BigEndian.PutUint16(tcp[16:18], mssDSCPIPv6TCPChecksum(ip))
	}
	return want
}

// Test_L3b_MSSBeforeEncap_ClampBehavior verifies that the inner TCP MSS
// is reduced only when it exceeds the limit on an eligible packet.
func Test_L3b_MSSBeforeEncap_ClampBehavior(t *testing.T) {
	payload := []byte("mss-data")
	type clampCase struct {
		name      string
		flags     byte
		options   []byte
		rewrite   bool
		mssOffset int
		mssValue  uint16
		ipv4      bool
	}
	padNOP := []byte{1, 1, 1}
	mssCases := []clampCase{}
	for _, flagCase := range []struct {
		name  string
		flags byte
	}{{"SYN", 0x02}, {"SYN+ACK", 0x12}} {
		for _, mss := range []uint16{1219, 1220, 1221} {
			c := clampCase{
				name:     fmt.Sprintf("%s MSS %d", flagCase.name, mss),
				flags:    flagCase.flags,
				options:  mssDSCPOptionMSS(mss),
				rewrite:  mss > 1220,
				mssValue: 1220,
			}
			if c.rewrite {
				c.mssOffset = 54 + 20 + 2
			}
			mssCases = append(mssCases, c)
		}
	}
	mssCases = append(mssCases,
		clampCase{name: "no MSS option", flags: 0x02},
		clampCase{
			name:      "two MSS first exceeding",
			flags:     0x02,
			options:   append(mssDSCPOptionMSS(1460), mssDSCPOptionMSS(1300)...),
			rewrite:   true,
			mssOffset: 54 + 20 + 2,
			mssValue:  1220,
		},
		clampCase{
			name:    "two MSS first within limit",
			flags:   0x12,
			options: append(mssDSCPOptionMSS(1200), mssDSCPOptionMSS(1460)...),
		},
		clampCase{
			name:      "NOP before MSS",
			flags:     0x02,
			options:   append(append([]byte{1}, mssDSCPOptionMSS(1460)...), padNOP...),
			rewrite:   true,
			mssOffset: 54 + 20 + 1 + 2,
			mssValue:  1220,
		},
		clampCase{
			name:    "MD5 preserves MSS",
			flags:   0x02,
			options: append(append(mssDSCPOptionMSS(1460), append([]byte{19, 18}, make([]byte, 16)...)...), 1, 1),
		},
		clampCase{
			name:    "AO preserves MSS",
			flags:   0x12,
			options: append(mssDSCPOptionMSS(1460), 29, 4, 1, 2),
		},
		clampCase{
			name:    "SYN+RST preserved",
			flags:   0x06,
			options: mssDSCPOptionMSS(1460),
		},
		clampCase{
			name:    "RST preserved",
			flags:   0x04,
			options: mssDSCPOptionMSS(1460),
		},
		clampCase{
			name:    "non-SYN ACK preserved",
			flags:   0x10,
			options: mssDSCPOptionMSS(1460),
		},
		clampCase{
			name:    "non-SYN FIN+ACK preserved",
			flags:   0x11,
			options: mssDSCPOptionMSS(1460),
		},
		clampCase{
			name:    "TCP4 preserved",
			flags:   0x02,
			options: mssDSCPOptionMSS(1460),
			ipv4:    true,
		},
	)

	harness := newMSSDSCHarness(t, true, 1220, dscpshm.Config{})
	port := uint16(10000)
	for _, tc := range mssCases {
		t.Run(tc.name, func(t *testing.T) {
			port++
			var frame []byte
			if tc.ipv4 {
				frame = mssDSCPBuildIPv4TCP(t, port, tc.flags, tc.options, payload, 0)
			} else {
				frame = mssDSCPBuildIPv6TCP(t, port, tc.flags, tc.options, payload, 0, 0)
			}
			before := mssDSCPSnapshot(t, harness)
			result := mssDSCPRound(t, harness, frame)
			require.Empty(t, result.Drop)
			require.Len(t, result.Output, 1)
			output := result.Output[0]
			require.Len(t, output, len(frame)+20)
			mssDSCPRequireForward(t, harness, before, len(frame), len(output))
			inner := output[34:]
			if tc.rewrite {
				want := mssDSCPRewrittenFrame(t, frame, tc.mssOffset, tc.mssValue)
				require.Equal(t, want[14:], inner)
			} else {
				require.Equal(t, frame[14:], inner)
			}
			if tc.ipv4 {
				require.Zero(t, mssDSCPInternetChecksum(output[14:34]))
				require.Zero(t, mssDSCPIPv4TCPChecksum(inner))
			} else {
				require.Zero(t, mssDSCPIPv6TCPChecksum(inner))
			}
		})
	}
}

// Test_L3b_MSSBeforeEncap_ExplicitZeroAndMalformed verifies that a zero limit
// remains explicit and malformed TCP options cause a drop before tunnelling.
func Test_L3b_MSSBeforeEncap_ExplicitZeroAndMalformed(t *testing.T) {
	payload := []byte("mss-data")
	t.Run("explicit limit 0", func(t *testing.T) {
		harness := newMSSDSCHarness(t, true, 0, dscpshm.Config{})
		port := uint16(11000)
		for _, tc := range []struct {
			name     string
			flags    byte
			mss      uint16
			rewrite  bool
			mssValue uint16
		}{
			{"SYN MSS 1", 0x02, 1, true, 0},
			{"SYN+ACK MSS 1219", 0x12, 1219, true, 0},
			{"SYN MSS 0", 0x02, 0, false, 0},
		} {
			t.Run(tc.name, func(t *testing.T) {
				port++
				frame := mssDSCPBuildIPv6TCP(t, port, tc.flags, mssDSCPOptionMSS(tc.mss), payload, 0, 0)
				before := mssDSCPSnapshot(t, harness)
				result := mssDSCPRound(t, harness, frame)
				require.Empty(t, result.Drop)
				require.Len(t, result.Output, 1)
				output := result.Output[0]
				require.Len(t, output, len(frame)+20)
				mssDSCPRequireForward(t, harness, before, len(frame), len(output))
				inner := output[34:]
				if tc.rewrite {
					want := mssDSCPRewrittenFrame(t, frame, 54+20+2, tc.mssValue)
					require.Equal(t, want[14:], inner)
				} else {
					require.Equal(t, frame[14:], inner)
				}
				require.Zero(t, mssDSCPIPv6TCPChecksum(inner))
			})
		}
	})

	t.Run("malformed option tail", func(t *testing.T) {
		harness := newMSSDSCHarness(t, true, 1220, dscpshm.Config{})
		port := uint16(12000)
		for _, tc := range []struct {
			name    string
			options []byte
		}{
			{"option length below two", append(mssDSCPOptionMSS(1460), 3, 1, 0, 0)},
			{"option length past header", append(mssDSCPOptionMSS(1460), 3, 5, 0, 0)},
			{"MSS length not four", []byte{2, 3, 0, 0}},
		} {
			t.Run(tc.name, func(t *testing.T) {
				port++
				frame := mssDSCPBuildIPv6TCP(t, port, 0x02, tc.options, payload, 0, 0)
				before := mssDSCPSnapshot(t, harness)
				result := mssDSCPRound(t, harness, frame)
				require.Empty(t, result.Output)
				require.Equal(t, [][]byte{frame}, result.Drop)
				mssDSCPRequireClampDrop(t, harness, before, len(frame), "malformed_mss")
			})
		}
	})
}

// mssDSCPPolicyConfig targets only the tunnel destination with DSCP 40.
func mssDSCPPolicyConfig(mode string, outer4 bool) dscpshm.Config {
	config := dscpshm.Config{Mark: 40}
	switch mode {
	case "always":
		config.Flag = uint8(layout.DscpMarkAlways)
	case "onlyDefault":
		config.Flag = uint8(layout.DscpMarkDefault)
	case "never":
		config.Flag = uint8(layout.DscpMarkNever)
	}
	if outer4 {
		config.DestinationPrefixes4 = []netip.Prefix{netip.MustParsePrefix("192.0.2.1/32")}
	} else {
		config.DestinationPrefixes6 = []netip.Prefix{netip.MustParsePrefix("2001:db8:ffff::1/128")}
	}
	return config
}

// Test_L3b_DSCPAfterEncap_MarkingModes verifies that marking changes only
// the outer header and leaves the encapsulated packet intact.
func Test_L3b_DSCPAfterEncap_MarkingModes(t *testing.T) {
	payload := []byte("dscp-data")
	type tcCase struct {
		name      string
		traffic   byte
		always    byte
		defaulted byte
	}
	tcCases := []tcCase{
		{"tc00", 0x00, 0xA0, 0xA0},
		{"tc04", 0x04, 0xA0, 0x04},
		{"tcFC", 0xFC, 0xA0, 0xFC},
		{"tcFF", 0xFF, 0xA3, 0xFF},
		{"ecn01", 0x01, 0xA1, 0xA1},
		{"ecn10", 0x02, 0xA2, 0xA2},
		{"dscp1_ecn01", 0x05, 0xA1, 0x05},
		{"dscp63_ecn10", 0xFE, 0xA2, 0xFE},
	}
	for _, outer4 := range []bool{true, false} {
		t.Run(fmt.Sprintf("outer4=%v", outer4), func(t *testing.T) {
			harness := newMSSDSCHarness(t, outer4, 1220, dscpshm.Config{})
			outerHeader := 20
			if !outer4 {
				outerHeader = 40
			}
			port := uint16(13000)
			type packetCase struct {
				name     string
				frame    []byte
				baseline []byte
				traffic  byte
				always   byte
				def      byte
			}
			packets := make([]*packetCase, 0, 2*len(tcCases))
			for _, inner6 := range []bool{false, true} {
				for _, tc := range tcCases {
					port++
					var frame []byte
					if inner6 {
						frame = mssDSCPBuildIPv6TCP(t, port, 0x12, nil, payload, tc.traffic, 0x12345)
					} else {
						frame = mssDSCPBuildIPv4TCP(t, port, 0x12, nil, payload, tc.traffic)
					}
					packets = append(packets, &packetCase{
						name:    fmt.Sprintf("inner6=%v/%s", inner6, tc.name),
						frame:   frame,
						traffic: tc.traffic,
						always:  tc.always,
						def:     tc.defaulted,
					})
				}
			}

			// Empty policy is the absence baseline.
			for _, tc := range packets {
				before := mssDSCPSnapshot(t, harness)
				result := mssDSCPRound(t, harness, tc.frame)
				require.Empty(t, result.Drop)
				require.Len(t, result.Output, 1)
				output := result.Output[0]
				require.Len(t, output, len(tc.frame)+outerHeader)
				mssDSCPRequireForward(t, harness, before, len(tc.frame), len(output))
				require.Equal(t, tc.frame[14:], output[14+outerHeader:])
				tc.baseline = bytes.Clone(output)
				if outer4 {
					require.EqualValues(t, tc.traffic, output[14+1])
					require.Zero(t, mssDSCPInternetChecksum(output[14:34]))
				} else {
					vtc := binary.BigEndian.Uint32(output[14:18])
					require.EqualValues(t, tc.traffic, (vtc>>20)&0xff)
				}
			}

			for _, mode := range []struct {
				name string
				want func(*packetCase) byte
			}{
				{"always", func(tc *packetCase) byte { return tc.always }},
				{"onlyDefault", func(tc *packetCase) byte { return tc.def }},
				{"never", func(tc *packetCase) byte { return tc.traffic }},
			} {
				t.Run(mode.name, func(t *testing.T) {
					harness.setDSCP(t, mssDSCPPolicyConfig(mode.name, outer4))
					for _, tc := range packets {
						t.Run(tc.name, func(t *testing.T) {
							expectedTC := mode.want(tc)
							before := mssDSCPSnapshot(t, harness)
							result := mssDSCPRound(t, harness, tc.frame)
							require.Empty(t, result.Drop)
							require.Len(t, result.Output, 1)
							output := result.Output[0]
							require.Len(t, output, len(tc.frame)+outerHeader)
							mssDSCPRequireForward(t, harness, before, len(tc.frame), len(output))
							require.Equal(t, tc.frame[14:], output[14+outerHeader:])

							want := bytes.Clone(tc.baseline)
							if outer4 {
								want[14+1] = expectedTC
								want[14+10], want[14+11] = 0, 0
								binary.BigEndian.PutUint16(want[14+10:14+12], mssDSCPInternetChecksum(want[14:34]))
								require.Zero(t, mssDSCPInternetChecksum(output[14:34]))
							} else {
								vtc := binary.BigEndian.Uint32(want[14:18])
								vtc = (vtc &^ uint32(0x0ff00000)) | uint32(expectedTC)<<20
								binary.BigEndian.PutUint32(want[14:18], vtc)
							}
							require.Equal(t, want, output)
						})
					}
				})
			}
		})
	}
}
