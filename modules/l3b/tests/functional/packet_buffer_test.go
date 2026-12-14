package l3b_test

import (
	"encoding/binary"
	"fmt"
	"net/netip"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	moduleshm "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bshm"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

func bufferModuleCounts(t *testing.T, instance *zone.Instance, module string, metrics []string) map[string][2]uint64 {
	t.Helper()
	counts := make(map[string][2]uint64, len(metrics))
	for _, metric := range metrics {
		values, err := readCounter(instance, []zone.CounterTag{
			{Key: "kind", Value: "module"},
			{Key: "module_name", Value: module},
		}, metric)
		require.NoError(t, err)
		require.Len(t, values, 2)
		counts[metric] = [2]uint64(values)
	}
	return counts
}

func bufferRequireDelta(
	t *testing.T,
	instance *zone.Instance,
	module string,
	before map[string][2]uint64,
	want map[string][2]uint64,
) {
	t.Helper()
	metrics := make([]string, 0, len(before))
	for metric := range before {
		metrics = append(metrics, metric)
	}
	after := bufferModuleCounts(t, instance, module, metrics)
	for metric, delta := range want {
		got := [2]uint64{
			after[metric][0] - before[metric][0],
			after[metric][1] - before[metric][1],
		}
		require.Equal(t, delta, got, "%s/%s", module, metric)
	}
}

func bufferServiceCounts(t *testing.T, harness *nativetest.Dataplane, service string) map[string][2]uint64 {
	t.Helper()
	counts := make(map[string][2]uint64)
	for _, metric := range []string{"incoming", "forwarded", "drop"} {
		packets, octets := counterOf(t, harness, service, metric)
		counts[metric] = [2]uint64{packets, octets}
	}
	return counts
}

func bufferRequireServiceDelta(
	t *testing.T,
	harness *nativetest.Dataplane,
	service string,
	before map[string][2]uint64,
	want map[string][2]uint64,
) {
	t.Helper()
	after := bufferServiceCounts(t, harness, service)
	for metric, delta := range want {
		got := [2]uint64{
			after[metric][0] - before[metric][0],
			after[metric][1] - before[metric][1],
		}
		require.Equal(t, delta, got, "%s/%s", service, metric)
	}
}

func bufferRules(service string) []moduleshm.DestinationFilterRule {
	return []moduleshm.DestinationFilterRule{{
		Net4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Net6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		ProtoRanges: filter.ProtoRanges{
			filter.NewProtoRange(6, filter.AnySubtype()),
			filter.NewProtoRange(17, filter.AnySubtype()),
			filter.NewProtoRange(1, filter.AnySubtype()),
			filter.NewProtoRange(58, filter.AnySubtype()),
		},
		VirtualService: service,
	}}
}

func publishBufferService(t *testing.T, agent *testAgent, name string, outer4, gre bool) *testService {
	t.Helper()
	real := objectshm.RealServer{
		Type:               objectshm.IPv4,
		DestinationAddress: netip.MustParseAddr("192.0.2.1"),
		SourceNet:          xnetip.MustParseNetwork("192.0.2.0/24"),
	}
	if !outer4 {
		real.Type = objectshm.IPv6
		real.DestinationAddress = netip.MustParseAddr("2001:db8:ffff::1")
		real.SourceNet = xnetip.MustParseNetwork("2001:db8:2::/64")
	}
	var flags uint32
	if gre {
		flags = objectshm.GRE
	}
	service, _ := newVirtualService(t, agent, name, objectshm.VirtualServiceConfig{
		SourceFilterRules: []objectshm.SourceFilterRule{{
			Net4s:      []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
			Net6s:      []xnetip.BiContiguous{filter.UnspecifiedIPv6},
			PortRanges: filter.PortRanges{{From: 1, To: 65535}},
		}},
		RealServers:  []objectshm.RealServer{real},
		RingCapacity: 1000,
		Flags:        flags,
	})
	require.NoError(t, service.UpdateRing([]uint32{0}))
	require.NoError(t, service.Publish())
	return service
}

func publishBufferModule(t *testing.T, agent *testAgent, service string) *testModule {
	t.Helper()
	module, err := newTestModule(agent, "test")
	require.NoError(t, err)
	require.NoError(t, module.Update(bufferRules(service)))
	require.NoError(t, agent.UpdateModules([]*layout.CpModule{module.Module()}))
	t.Cleanup(func() { _ = module.Free() })
	return module
}

func bufferTunnelPrepend(outer4, gre bool) int {
	prepend := 20
	if !outer4 {
		prepend = 40
	}
	if gre {
		prepend += 4
	}
	return prepend
}

func Test_L3b_EncapBuffer_HeadroomBatchAndIndirect(t *testing.T) {
	for _, outer4 := range []bool{true, false} {
		for _, gre := range []bool{false, true} {
			t.Run(fmt.Sprintf("outer4=%v/gre=%v", outer4, gre), func(t *testing.T) {
				harness, agent := setupL3bHarness(t, "port0", "test")
				wirePipeline(t, harness, agent, "port0", "test")
				publishBufferService(t, agent, "svc", outer4, gre)
				publishBufferModule(t, agent, "svc")

				frame := classifyFrame("10.0.0.1", "192.168.1.1", 12345, 80, 17, 0, []byte("data"))
				prepend := bufferTunnelPrepend(outer4, gre)
				outerHeader := prepend
				if gre {
					outerHeader -= 4
				}
				poolBefore, err := harness.PoolCount()
				require.NoError(t, err)
				moduleMetrics := []string{"rx", "tx", "drop", "encap_buffer"}
				moduleBefore := bufferModuleCounts(t, harness.Instance(), "test", moduleMetrics)
				serviceBefore := bufferServiceCounts(t, harness, "svc")

				result, err := harness.SegmentedRoundWithHeadroom(
					0, 0,
					[]uint16{uint16(prepend - 1), uint16(prepend)},
					[][]byte{frame}, [][]byte{frame}, [][]byte{frame},
				)
				require.NoError(t, err)
				require.Equal(t, [][]byte{frame}, result.Drop)
				require.Len(t, result.Output, 2)
				for _, output := range result.Output {
					require.Len(t, output, len(frame)+prepend)
					require.Equal(t, frame[14:], output[14+prepend:])
					if outer4 {
						require.Equal(t, []byte{0x08, 0x00}, output[12:14])
						if gre {
							require.EqualValues(t, 47, output[14+9])
						} else {
							require.EqualValues(t, 4, output[14+9])
						}
					} else {
						require.Equal(t, []byte{0x86, 0xdd}, output[12:14])
						if gre {
							require.EqualValues(t, 47, output[14+6])
						} else {
							require.EqualValues(t, 4, output[14+6])
						}
					}
				}
				require.Len(t, result.OutputDescriptors, 2)
				require.Zero(t, result.OutputDescriptors[0].Headroom)
				require.NotZero(t, result.OutputDescriptors[1].Headroom)
				for _, descriptor := range result.OutputDescriptors {
					require.EqualValues(t, 14, descriptor.NetworkOffset)
					require.EqualValues(t, 14+outerHeader, descriptor.TransportOffset)
					if gre {
						require.EqualValues(t, 47, descriptor.TransportType)
					} else {
						require.EqualValues(t, 4, descriptor.TransportType)
					}
				}
				require.Len(t, result.OutputFlags, 2)
				for _, flags := range result.OutputFlags {
					require.Zero(t, flags&1, "fragmented flag must be cleared")
				}
				require.Equal(t, poolBefore, result.OutstandingMbufs)
				bufferRequireDelta(t, harness.Instance(), "test", moduleBefore, map[string][2]uint64{
					"rx":           {3, uint64(3 * len(frame))},
					"tx":           {2, uint64(2 * (len(frame) + prepend))},
					"drop":         {1, uint64(len(frame))},
					"encap_buffer": {1, uint64(len(frame))},
				})
				bufferRequireServiceDelta(t, harness, "svc", serviceBefore, map[string][2]uint64{
					"incoming":  {3, uint64(3 * len(frame))},
					"forwarded": {2, uint64(2 * (len(frame) + prepend))},
					"drop":      {1, uint64(len(frame))},
				})

				indirectBefore := bufferModuleCounts(t, harness.Instance(), "test", moduleMetrics)
				serviceIndirectBefore := bufferServiceCounts(t, harness, "svc")
				indirect, err := harness.IndirectRound(frame)
				require.NoError(t, err)
				require.Empty(t, indirect.Output)
				require.Equal(t, [][]byte{frame}, indirect.Drop)
				require.Equal(t, poolBefore, indirect.OutstandingMbufs)
				bufferRequireDelta(t, harness.Instance(), "test", indirectBefore, map[string][2]uint64{
					"rx":           {1, uint64(len(frame))},
					"tx":           {0, 0},
					"drop":         {1, uint64(len(frame))},
					"encap_buffer": {1, uint64(len(frame))},
				})
				bufferRequireServiceDelta(t, harness, "svc", serviceIndirectBefore, map[string][2]uint64{
					"incoming":  {1, uint64(len(frame))},
					"forwarded": {0, 0},
					"drop":      {1, uint64(len(frame))},
				})
				poolAfter, err := harness.PoolCount()
				require.NoError(t, err)
				require.Equal(t, poolBefore, poolAfter)
			})
		}
	}
}

func bufferLargeFrame(inner6 bool, total int) []byte {
	if inner6 {
		return classifyFrame(
			"2001:db8::1", "2001:db8::2", 12345, 80, 17, 0,
			make([]byte, total-48),
		)
	}
	return classifyFrame(
		"10.0.0.1", "192.168.1.1", 12345, 80, 17, 0,
		make([]byte, total-28),
	)
}

func Test_L3b_EncapBuffer_DeclaredLengthBoundaries(t *testing.T) {
	for _, outer4 := range []bool{true, false} {
		for _, gre := range []bool{false, true} {
			t.Run(fmt.Sprintf("outer4=%v/gre=%v", outer4, gre), func(t *testing.T) {
				harness, agent := setupL3bHarness(t, "port0", "test")
				wirePipeline(t, harness, agent, "port0", "test")
				publishBufferService(t, agent, "svc", outer4, gre)
				publishBufferModule(t, agent, "svc")

				prepend := bufferTunnelPrepend(outer4, gre)
				outerHeader := prepend
				if gre {
					outerHeader -= 4
				}
				outerAdd := 0
				if outer4 {
					outerAdd = 20
				}
				greAdd := 0
				if gre {
					greAdd = 4
				}
				limit := 65535 - outerAdd - greAdd
				type lengthCase struct {
					name   string
					inner6 bool
					total  int
					drop   bool
				}
				cases := []lengthCase{
					{"max accepted IPv4", false, limit, false},
				}
				if limit < 65535 {
					cases = append(cases, lengthCase{"one over IPv4", false, limit + 1, true})
				}
				if !outer4 {
					cases = append(cases,
						lengthCase{"max accepted IPv6", true, limit, false},
						lengthCase{"one over IPv6", true, limit + 1, true},
					)
				} else {
					cases = append(cases,
						lengthCase{"IPv4 65535", false, 65535, true},
						lengthCase{"IPv6 65535", true, 65535, true},
					)
				}
				if limit+1 < 65536 {
					cases = append(cases, lengthCase{"IPv6 65536", true, 65536, true})
				}

				moduleMetrics := []string{"rx", "tx", "drop", "encap_length", "encap_buffer"}
				for _, tc := range cases {
					t.Run(tc.name, func(t *testing.T) {
						frame := bufferLargeFrame(tc.inner6, tc.total)
						segments := [][]byte{frame}
						if len(frame) > 1400 {
							segments = [][]byte{frame[:1400], frame[1400:]}
						}
						poolBefore, err := harness.PoolCount()
						require.NoError(t, err)
						moduleBefore := bufferModuleCounts(t, harness.Instance(), "test", moduleMetrics)
						serviceBefore := bufferServiceCounts(t, harness, "svc")
						result, err := harness.WholeSegmentedRound(0, 0, segments)
						require.NoError(t, err)
						if tc.drop {
							require.Empty(t, result.Output)
							require.Equal(t, [][]byte{frame}, result.Drop)
							bufferRequireDelta(t, harness.Instance(), "test", moduleBefore, map[string][2]uint64{
								"rx":           {1, uint64(len(frame))},
								"tx":           {0, 0},
								"drop":         {1, uint64(len(frame))},
								"encap_length": {1, uint64(len(frame))},
								"encap_buffer": {0, 0},
							})
							bufferRequireServiceDelta(t, harness, "svc", serviceBefore, map[string][2]uint64{
								"incoming":  {1, uint64(len(frame))},
								"forwarded": {0, 0},
								"drop":      {1, uint64(len(frame))},
							})
							require.Equal(t, poolBefore, result.OutstandingMbufs)

							headroomBefore := bufferModuleCounts(t, harness.Instance(), "test", moduleMetrics)
							short, err := harness.SegmentedRoundWithHeadroom(0, 0, []uint16{0}, segments)
							require.NoError(t, err)
							require.Empty(t, short.Output)
							require.Equal(t, [][]byte{segments[0]}, short.Drop)
							require.Equal(t, poolBefore, short.OutstandingMbufs)
							bufferRequireDelta(t, harness.Instance(), "test", headroomBefore, map[string][2]uint64{
								"rx":           {1, uint64(len(frame))},
								"tx":           {0, 0},
								"drop":         {1, uint64(len(frame))},
								"encap_length": {1, uint64(len(frame))},
								"encap_buffer": {0, 0},
							})
							return
						}
						require.Empty(t, result.Drop)
						require.Len(t, result.Output, 1)
						output := result.Output[0]
						require.Len(t, output, 14+tc.total+prepend)
						require.Equal(t, frame[14:], output[14+prepend:])
						require.Len(t, result.OutputDescriptors, 1)
						descriptor := result.OutputDescriptors[0]
						require.EqualValues(t, 14, descriptor.NetworkOffset)
						require.EqualValues(t, 14+outerHeader, descriptor.TransportOffset)
						if gre {
							require.EqualValues(t, 47, descriptor.TransportType)
						} else if tc.inner6 {
							require.EqualValues(t, 41, descriptor.TransportType)
						} else {
							require.EqualValues(t, 4, descriptor.TransportType)
						}
						require.Len(t, result.OutputFlags, 1)
						require.Zero(t, result.OutputFlags[0]&1)
						require.Equal(t, poolBefore, result.OutstandingMbufs)
						bufferRequireDelta(t, harness.Instance(), "test", moduleBefore, map[string][2]uint64{
							"rx":           {1, uint64(len(frame))},
							"tx":           {1, uint64(len(output))},
							"drop":         {0, 0},
							"encap_length": {0, 0},
							"encap_buffer": {0, 0},
						})
						bufferRequireServiceDelta(t, harness, "svc", serviceBefore, map[string][2]uint64{
							"incoming":  {1, uint64(len(frame))},
							"forwarded": {1, uint64(len(output))},
							"drop":      {0, 0},
						})
					})
				}
			})
		}
	}
}

func Test_L3b_EncapBuffer_SegmentedHeaderAndPayload(t *testing.T) {
	for _, outer4 := range []bool{true, false} {
		for _, gre := range []bool{false, true} {
			t.Run(fmt.Sprintf("outer4=%v/gre=%v", outer4, gre), func(t *testing.T) {
				harness, agent := setupL3bHarness(t, "port0", "test")
				wirePipeline(t, harness, agent, "port0", "test")
				publishBufferService(t, agent, "svc", outer4, gre)
				publishBufferModule(t, agent, "svc")

				frame := classifyFrame("10.0.0.1", "192.168.1.1", 12345, 80, 17, 0, []byte("data"))
				prepend := bufferTunnelPrepend(outer4, gre)
				metrics := []string{"rx", "tx", "drop", "malformed_ip", "encap_buffer"}
				poolBefore, err := harness.PoolCount()
				require.NoError(t, err)

				headerBefore := bufferModuleCounts(t, harness.Instance(), "test", metrics)
				serviceHeaderBefore := bufferServiceCounts(t, harness, "svc")
				header, err := harness.WholeSegmentedRound(0, 0, [][]byte{frame[:24], frame[24:]})
				require.NoError(t, err)
				require.Empty(t, header.Output)
				require.Equal(t, [][]byte{frame}, header.Drop)
				require.Equal(t, poolBefore, header.OutstandingMbufs)
				bufferRequireDelta(t, harness.Instance(), "test", headerBefore, map[string][2]uint64{
					"rx":           {1, uint64(len(frame))},
					"tx":           {0, 0},
					"drop":         {1, uint64(len(frame))},
					"malformed_ip": {1, uint64(len(frame))},
					"encap_buffer": {0, 0},
				})
				bufferRequireServiceDelta(t, harness, "svc", serviceHeaderBefore, map[string][2]uint64{
					"incoming":  {0, 0},
					"forwarded": {0, 0},
					"drop":      {0, 0},
				})

				payloadBefore := bufferModuleCounts(t, harness.Instance(), "test", metrics)
				servicePayloadBefore := bufferServiceCounts(t, harness, "svc")
				payloadSplit := ethHeaderLen + 20 + 8
				payload, err := harness.WholeSegmentedRound(0, 0, [][]byte{frame[:payloadSplit], frame[payloadSplit:]})
				require.NoError(t, err)
				require.Empty(t, payload.Drop)
				require.Len(t, payload.Output, 1)
				require.Len(t, payload.Output[0], len(frame)+prepend)
				require.Equal(t, frame[14:], payload.Output[0][14+prepend:])
				require.Equal(t, poolBefore, payload.OutstandingMbufs)
				bufferRequireDelta(t, harness.Instance(), "test", payloadBefore, map[string][2]uint64{
					"rx":           {1, uint64(len(frame))},
					"tx":           {1, uint64(len(frame) + prepend)},
					"drop":         {0, 0},
					"malformed_ip": {0, 0},
					"encap_buffer": {0, 0},
				})
				bufferRequireServiceDelta(t, harness, "svc", servicePayloadBefore, map[string][2]uint64{
					"incoming":  {1, uint64(len(frame))},
					"forwarded": {1, uint64(len(frame) + prepend)},
					"drop":      {0, 0},
				})
				poolAfter, err := harness.PoolCount()
				require.NoError(t, err)
				require.Equal(t, poolBefore, poolAfter)
			})
		}
	}
}

func Test_L3b_EncapBuffer_EchoPreparationRefusal(t *testing.T) {
	harness, agent := setupL3bHarness(t, "port0", "test")
	wirePipeline(t, harness, agent, "port0", "test")
	wireEcho(t, agent)
	frame := classifyFrame("10.0.0.1", "192.168.1.1", 0, 0, 1, 8, []byte{0xab, 0xcd, 1, 2})
	metrics := []string{"rx", "tx", "drop", "preparation", "echo_replied"}
	poolBefore, err := harness.PoolCount()
	require.NoError(t, err)
	before := bufferModuleCounts(t, harness.Instance(), "test", metrics)
	serviceBefore := bufferServiceCounts(t, harness, "svc")

	result, err := harness.SegmentedRound(0, 0, [][]byte{frame[:36], frame[36:]})
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Equal(t, [][]byte{frame[:36]}, result.Drop)
	require.Equal(t, poolBefore, result.OutstandingMbufs)
	bufferRequireDelta(t, harness.Instance(), "test", before, map[string][2]uint64{
		"rx":           {1, uint64(len(frame))},
		"tx":           {0, 0},
		"drop":         {1, uint64(len(frame))},
		"preparation":  {1, uint64(len(frame))},
		"echo_replied": {0, 0},
	})
	bufferRequireServiceDelta(t, harness, "svc", serviceBefore, map[string][2]uint64{
		"incoming":  {0, 0},
		"forwarded": {0, 0},
		"drop":      {0, 0},
	})

	controlBefore := bufferModuleCounts(t, harness.Instance(), "test", metrics)
	control, err := harness.SegmentedRound(0, 0, [][]byte{frame})
	require.NoError(t, err)
	require.Empty(t, control.Drop)
	require.Len(t, control.Output, 1)
	require.Len(t, control.Output[0], len(frame))
	require.Equal(t, poolBefore, control.OutstandingMbufs)
	bufferRequireDelta(t, harness.Instance(), "test", controlBefore, map[string][2]uint64{
		"rx":           {1, uint64(len(frame))},
		"tx":           {1, uint64(len(frame))},
		"drop":         {0, 0},
		"preparation":  {0, 0},
		"echo_replied": {1, uint64(len(frame))},
	})
	poolAfter, err := harness.PoolCount()
	require.NoError(t, err)
	require.Equal(t, poolBefore, poolAfter)
}

func Test_L3b_EncapBuffer_SetMSSRefusal(t *testing.T) {
	harness := nativetest.NewDataplane(t, nativetest.Config{
		Devices:     []string{"port0"},
		Modules:     []string{"set_mss", "l3b", "forward"},
		DeviceTypes: []string{"plain"},
		ObjectTypes: []string{"l3b_virtual_service", "l3b_session_table"},
	})
	agent := attachTestAgent(t, harness, "l3b-buffer-mss", l3bMemSize)
	clamp, err := moduleshm.NewSetMSS(agent.Native, "clamp", 1220)
	require.NoError(t, err)
	t.Cleanup(func() { _ = moduleshm.FreeSetMSS(clamp) })
	balancer, err := newTestModule(agent, "test")
	require.NoError(t, err)
	t.Cleanup(func() { _ = balancer.Free() })
	require.NoError(t, agent.UpdateModules([]*layout.CpModule{clamp, balancer.Module()}))

	sinkName := "test-sink"
	sinkBackend := newForwardBackend(agent)
	sinkHandle, err := sinkBackend.Update(sinkName, forward.RuleSet{Compiled: catchAllForwardRules("port0")})
	require.NoError(t, err)
	t.Cleanup(func() { _ = sinkHandle.Free() })
	harness.WireInput(t, agent.Native, "port0", "test", []cpconfig.ChainModuleConfig{
		{Type: "set_mss", Name: "clamp"},
		{Type: "l3b", Name: "test"},
		{Type: "forward", Name: sinkName},
	})

	frame := classifyFrame("2001:db8::1", "2001:db8::2", 10001, 443, 6, 2, nil)
	const tcpOffset = 14 + 40
	frame = append(frame, make([]byte, 4)...)
	copy(frame[tcpOffset+20:], []byte{2, 4, 5, 180})
	frame[tcpOffset+12] = 6 << 4
	binary.BigEndian.PutUint16(frame[14+4:14+6], 24)

	clampMetrics := []string{"rx", "tx", "drop", "mss_buffer", "malformed_mss"}
	l3bMetrics := []string{"rx", "tx", "drop", "no_match"}
	poolBefore, err := harness.PoolCount()
	require.NoError(t, err)

	split := tcpOffset + 20 + 3
	clampBefore := bufferModuleCounts(t, harness.Instance(), "clamp", clampMetrics)
	l3bBefore := bufferModuleCounts(t, harness.Instance(), "test", l3bMetrics)
	result, err := harness.SegmentedRound(0, 0, [][]byte{frame[:split], frame[split:]})
	require.NoError(t, err)
	require.Empty(t, result.Output)
	require.Equal(t, [][]byte{frame[:split]}, result.Drop)
	require.Equal(t, poolBefore, result.OutstandingMbufs)
	bufferRequireDelta(t, harness.Instance(), "clamp", clampBefore, map[string][2]uint64{
		"rx":            {1, uint64(len(frame))},
		"tx":            {0, 0},
		"drop":          {1, uint64(len(frame))},
		"mss_buffer":    {1, uint64(len(frame))},
		"malformed_mss": {0, 0},
	})
	bufferRequireDelta(t, harness.Instance(), "test", l3bBefore, map[string][2]uint64{
		"rx":       {0, 0},
		"tx":       {0, 0},
		"drop":     {0, 0},
		"no_match": {0, 0},
	})

	indirectClampBefore := bufferModuleCounts(t, harness.Instance(), "clamp", clampMetrics)
	indirectL3bBefore := bufferModuleCounts(t, harness.Instance(), "test", l3bMetrics)
	indirect, err := harness.IndirectRound(frame)
	require.NoError(t, err)
	require.Empty(t, indirect.Output)
	require.Equal(t, [][]byte{frame}, indirect.Drop)
	require.Equal(t, poolBefore, indirect.OutstandingMbufs)
	bufferRequireDelta(t, harness.Instance(), "clamp", indirectClampBefore, map[string][2]uint64{
		"rx":            {1, uint64(len(frame))},
		"tx":            {0, 0},
		"drop":          {1, uint64(len(frame))},
		"mss_buffer":    {1, uint64(len(frame))},
		"malformed_mss": {0, 0},
	})
	bufferRequireDelta(t, harness.Instance(), "test", indirectL3bBefore, map[string][2]uint64{
		"rx":       {0, 0},
		"tx":       {0, 0},
		"drop":     {0, 0},
		"no_match": {0, 0},
	})

	controlClampBefore := bufferModuleCounts(t, harness.Instance(), "clamp", clampMetrics)
	controlL3bBefore := bufferModuleCounts(t, harness.Instance(), "test", l3bMetrics)
	control, err := harness.WholeSegmentedRound(0, 0, [][]byte{frame})
	require.NoError(t, err)
	require.Empty(t, control.Output)
	require.Len(t, control.Drop, 1)
	require.Len(t, control.Drop[0], len(frame))
	require.Equal(t, uint16(1220), binary.BigEndian.Uint16(control.Drop[0][tcpOffset+20+2:]))
	require.Equal(t, poolBefore, control.OutstandingMbufs)
	bufferRequireDelta(t, harness.Instance(), "clamp", controlClampBefore, map[string][2]uint64{
		"rx":            {1, uint64(len(frame))},
		"tx":            {1, uint64(len(frame))},
		"drop":          {0, 0},
		"mss_buffer":    {0, 0},
		"malformed_mss": {0, 0},
	})
	bufferRequireDelta(t, harness.Instance(), "test", controlL3bBefore, map[string][2]uint64{
		"rx":       {1, uint64(len(frame))},
		"tx":       {0, 0},
		"drop":     {1, uint64(len(frame))},
		"no_match": {1, uint64(len(frame))},
	})
	poolAfter, err := harness.PoolCount()
	require.NoError(t, err)
	require.Equal(t, poolBefore, poolAfter)
}

func Test_L3b_EncapBuffer_MetadataBeforeReparse(t *testing.T) {
	for _, outer4 := range []bool{true, false} {
		for _, gre := range []bool{false, true} {
			t.Run(fmt.Sprintf("outer4=%v/gre=%v", outer4, gre), func(t *testing.T) {
				harness, agent := setupL3bHarness(t, "port0", "test")
				publishBufferService(t, agent, "svc", outer4, gre)
				first, err := newTestModule(agent, "test")
				require.NoError(t, err)
				require.NoError(t, first.Update(bufferRules("svc")))
				probe, err := newTestModule(agent, "probe")
				require.NoError(t, err)
				require.NoError(t, probe.Update(nil))
				t.Cleanup(func() {
					_ = first.Free()
					_ = probe.Free()
				})
				require.NoError(t, agent.UpdateModules([]*layout.CpModule{first.Module(), probe.Module()}))

				sinkName := "test-sink"
				sinkBackend := newForwardBackend(agent)
				sinkHandle, err := sinkBackend.Update(sinkName, forward.RuleSet{Compiled: catchAllForwardRules("port0")})
				require.NoError(t, err)
				t.Cleanup(func() { _ = sinkHandle.Free() })
				harness.WireInput(t, agent.Native, "port0", "test", []cpconfig.ChainModuleConfig{
					{Type: "l3b", Name: "test"},
					{Type: "l3b", Name: "probe"},
					{Type: "forward", Name: sinkName},
				})

				var frame []byte
				if outer4 {
					frame = classifyFrame("2001:db8::1", "2001:db8::2", 12345, 80, 17, 0, []byte("data"))
				} else {
					frame = classifyFrame("10.0.0.1", "192.168.1.1", 12345, 80, 17, 0, []byte("data"))
				}
				prepend := bufferTunnelPrepend(outer4, gre)
				poolBefore, err := harness.PoolCount()
				require.NoError(t, err)
				firstBefore := bufferModuleCounts(t, harness.Instance(), "test", []string{"rx", "tx", "drop"})
				probeBefore := bufferModuleCounts(t, harness.Instance(), "probe", []string{"rx", "tx", "drop", "fragment", "malformed_ip", "no_match", "unsupported_protocol"})
				serviceBefore := bufferServiceCounts(t, harness, "svc")

				result, err := harness.SegmentedRound(0, 0, [][]byte{frame})
				require.NoError(t, err)
				require.Equal(t, poolBefore, result.OutstandingMbufs)
				bufferRequireDelta(t, harness.Instance(), "test", firstBefore, map[string][2]uint64{
					"rx":   {1, uint64(len(frame))},
					"tx":   {1, uint64(len(frame) + prepend)},
					"drop": {0, 0},
				})
				wantProbe := map[string][2]uint64{
					"rx":                   {1, uint64(len(frame) + prepend)},
					"tx":                   {0, 0},
					"drop":                 {0, 0},
					"fragment":             {0, 0},
					"malformed_ip":         {0, 0},
					"no_match":             {0, 0},
					"unsupported_protocol": {0, 0},
				}
				if gre {
					wantProbe["drop"] = [2]uint64{1, uint64(len(frame) + prepend)}
					wantProbe["unsupported_protocol"] = [2]uint64{1, uint64(len(frame) + prepend)}
					require.Empty(t, result.Output)
					require.Len(t, result.Drop, 1)
					require.Len(t, result.Drop[0], len(frame)+prepend)
				} else {
					wantProbe["tx"] = [2]uint64{1, uint64(len(frame) + prepend)}
					require.Empty(t, result.Drop)
					require.Len(t, result.Output, 1)
					require.Len(t, result.Output[0], len(frame)+prepend)
					require.Equal(t, frame[14:], result.Output[0][14+prepend:])
				}
				bufferRequireDelta(t, harness.Instance(), "probe", probeBefore, wantProbe)
				bufferRequireServiceDelta(t, harness, "svc", serviceBefore, map[string][2]uint64{
					"incoming":  {1, uint64(len(frame))},
					"forwarded": {1, uint64(len(frame) + prepend)},
					"drop":      {0, 0},
				})
			})
		}
	}
}
