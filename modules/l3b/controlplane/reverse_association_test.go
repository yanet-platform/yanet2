//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"net/netip"
	"sync/atomic"
	"testing"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/statemap"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3B_ReverseProjectionMiss verifies that a projected miss is independent of pipeline placement.
func Test_L3B_ReverseProjectionMiss(t *testing.T) {
	client := netip.MustParseAddr("198.51.100.7")
	vip := netip.MustParseAddr("192.0.2.20")
	router := netip.MustParseAddr("203.0.113.9")
	request, message := reverseICMPFrames(t, client, vip, router, layers.IPProtocolTCP, 53001, 443)
	for _, tc := range []struct {
		name            string
		adjacent, owned bool
	}{
		{"UDP only", true, false},
		{"UDP only without adjacent balancer", false, false},
		{"live session without balancer in chain", false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			protocol := layers.IPProtocolUDP
			if tc.owned {
				protocol = layers.IPProtocolTCP
			}
			dp, _, table := reverseDeliveryPipeline(t, sessionConfig(), vip, protocol)
			if tc.owned {
				result, err := dp.Round(0, 0, request)
				require.NoError(t, err)
				require.Len(t, result.Output, 1)
			}
			if !tc.adjacent {
				chain := cpconfig.ChainConfig{Name: "test", Modules: []cpconfig.ChainModuleConfig{
					{Type: "unrdup", Name: "reverse"}, {Type: "forward", Name: "sink"},
				}}
				functions := []cpconfig.FunctionConfig{{Name: "test", Chains: []cpconfig.FunctionChainConfig{{Weight: 1, Chain: chain}}}}
				require.NoError(t, cpconfig.UpdateFunctions(dp.Instance(), functions, cpconfig.WithDelivery(dp.Deliver)))
			}
			generation, err := dp.Instance().Pin()
			require.NoError(t, err)
			defer generation.Release()
			positions := generation.NamedModulePositions("unrdup", "reverse")
			require.Len(t, positions, 1)
			result, err := dp.Round(0, 0, message)
			require.NoError(t, err)
			want := map[string]uint64{"unrdup_unserved": 1, "unrdup_unprovable": 0, "unrdup_owned": 0, "unrdup_not_owned": 0, "unrdup_indeterminate": 0}
			if tc.owned {
				require.Equal(t, [][]byte{message}, result.Output)
				require.Empty(t, result.Drop)
				want["unrdup_unserved"], want["unrdup_owned"] = 0, 1
			} else {
				require.Empty(t, result.Output)
				require.Equal(t, [][]byte{message}, result.Drop)
				require.Zero(t, table.Table.Head.Load().KeyCursor)
			}
			counts, err := generation.ModuleCounters(positions[0], nil)
			require.NoError(t, err)
			for _, counter := range counts {
				if expected, ok := want[counter.Name]; ok {
					require.Equal(t, [][]uint64{{expected}}, counter.Values, counter.Name)
					delete(want, counter.Name)
				}
			}
			require.Empty(t, want)
		})
	}
}

// Test_L3B_ReverseAssociation rejects an unresolved association or unreadable pin without changing session authority.
func Test_L3B_ReverseAssociation(t *testing.T) {
	client := netip.MustParseAddr("198.51.100.7")
	vip := netip.MustParseAddr("192.0.2.20")
	router := netip.MustParseAddr("203.0.113.9")
	peer := netip.MustParseAddr("2001:db8:e::1")
	local := netip.MustParseAddr("2001:db8:f::2")
	for _, tc := range []struct{ fault, reason string }{
		{"recreated module", "unrdup_stale"},
		{"recreated VS", "unrdup_stale"},
		{"missing projected identity", "unrdup_unprovable"},
		{"missing binding index", ""},
		{"explicit zero port", "unrdup_unserved"},
		{"absent port", ""},
		{"wildcard protocol", ""},
		{"other service port", "unrdup_unserved"},
		{"other binding protocol", "unrdup_unserved"},
		{"other quoted protocol", "unrdup_unserved"},
		{"overlapping bindings", "unrdup_ambiguous"},
		{"incomplete session read", "unrdup_indeterminate"},
		{"mixed protocol miss", "unrdup_clone_miss"},
	} {
		t.Run(tc.fault, func(t *testing.T) {
			config := sessionConfig()
			config.SessionTimeouts.Other = 12345
			dataplane, service, table := reverseDeliveryPipeline(t, config, vip, layers.IPProtocolUDP, func(projected *unrdupconfig.Service) {
				projected.Peers = []netip.Addr{peer}
			})
			request, message := reverseICMPFrames(t, client, vip, router, layers.IPProtocolUDP, 53001, 443)
			first, err := dataplane.Round(0, 0, request)
			require.NoError(t, err)
			require.Empty(t, first.Drop)
			require.Len(t, first.Output, 1)
			require.NoError(t, service.UpdateRing([]uint32{1}))
			generation, err := dataplane.Instance().Pin()
			require.NoError(t, err)
			defer generation.Release()
			distributor := generation.NamedModulePositions("unrdup", "reverse")
			require.Len(t, distributor, 1)
			balancer := generation.NamedModulePositions("l3b", "test")
			require.Len(t, balancer, 1)
			module := (*layout.ModuleConfig)(unsafe.Pointer(generation.LookupModule("l3b", "test")))
			projection := (*layout.UnrdupModuleConfig)(unsafe.Pointer(generation.LookupModule("unrdup", "reverse")))
			virtual := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(service.Object()))
			require.NotNil(t, module)
			require.NotNil(t, projection)
			require.EqualValues(t, 1, module.DestinationFilterRuleCount)
			require.EqualValues(t, 1, projection.Endpoint4Count)
			binding := module.Bindings.Get()
			endpoint := projection.Endpoints4.Get()
			require.NotNil(t, binding)
			require.NotNil(t, endpoint)
			front := table.Table.Head.Load()
			key, pin, err := objectshm.ReadSlot(front, 0)
			require.NoError(t, err)
			require.Equal(t, config.RealServers[0].Incarnation, pin.Incarnation)
			maximum := statemap.MaxDeadline(front)
			attempt := message
			if tc.fault == "other quoted protocol" || tc.fault == "mixed protocol miss" {
				_, attempt = reverseICMPFrames(t, client, vip, router, layers.IPProtocolTCP, 53001, 443)
			}
			clone := reverseICMPClone(t, attempt, peer, local)

			prepare := func() error {
				return cpconfig.UpdatePipelines(dataplane.Instance(), []cpconfig.PipelineConfig{
					{Name: "test", Functions: []string{"test"}}, {Name: "out"},
				}, cpconfig.WithDelivery(dataplane.Deliver))
			}
			// The synchronous harness is idle on both sides of this single round.
			func() {
				moduleID, serviceID := module.Incarnation, virtual.Incarnation
				originalBinding, originalEndpoint := *binding, *endpoint
				defer func() {
					module.Incarnation, virtual.Incarnation = moduleID, serviceID
					*binding, *endpoint = originalBinding, originalEndpoint
				}()
				switch tc.fault {
				case "recreated module":
					module.Incarnation[31] ^= 1
				case "recreated VS":
					virtual.Incarnation[31] ^= 1
				case "missing projected identity":
					endpoint.UdpIncarnation = [32]byte{}
				case "missing binding index":
					defer module.Bindings.Set(binding)
					module.Bindings.Set(nil)
					require.Error(t, prepare())
					published, err := dataplane.Instance().PublishedGeneration()
					require.NoError(t, err)
					require.Equal(t, generation.Gen.Gen, published)
					return
				case "explicit zero port":
					binding.Port = 0
				case "absent port":
					binding.Port, binding.PortPresent = 0, 0
				case "wildcard protocol":
					binding.Protocol = 0
				case "other service port":
					binding.Port++
				case "other binding protocol":
					binding.Protocol = uint8(layers.IPProtocolTCP)
				case "other quoted protocol":
					// The projected endpoint serves UDP only.
				case "overlapping bindings":
					// The reader must reject both candidates before resolving either link.
					context := &module.CpModule.Entity.MemoryContext
					bindings, ok := shmalloc.AllocArray[layout.L3bBinding](context, 2)
					require.True(t, ok)
					defer shmalloc.FreeArray(context, bindings)
					indices, ok := shmalloc.AllocArray[uint64](context, 2)
					require.True(t, ok)
					defer shmalloc.FreeArray(context, indices)
					original := module.RuleObjectLinks.Get()
					defer module.RuleObjectLinks.Set(original)
					indices[0], indices[1] = *original, *original
					module.RuleObjectLinks.Set(&indices[0])
					bindings[0], bindings[1] = *binding, *binding
					bindings[0].Next = 1
					bindings[1].Protocol = 0
					defer func() {
						module.DestinationFilterRuleCount = 1
						module.Bindings.Set(binding)
					}()
					module.Bindings.Set(&bindings[0])
					module.DestinationFilterRuleCount = 2
				case "incomplete session read":
					value := (*layout.L3sValue)(statemap.Value(front, 0))
					defer func() {
						require.Equal(t, pin.Sequence|1, atomic.SwapUint64(&value.Sequence, pin.Sequence))
					}()
					atomic.StoreUint64(&value.Sequence, pin.Sequence|1)
				case "mixed protocol miss":
					binding.Protocol = 0
					endpoint.ProtoMask |= uint32(layout.UnrdupProtoTcpBit)
					endpoint.TcpIncarnation = serviceID
				}
				require.NoError(t, prepare())
				if tc.reason == "" {
					return
				}
				result, err := dataplane.Round(0, 0, clone)
				require.NoError(t, err)
				require.Empty(t, result.Output)
				require.Equal(t, [][]byte{attempt}, result.Drop)
				require.Len(t, result.DropDescriptors, 1)
				descriptor := result.DropDescriptors[0]
				require.EqualValues(t, 14, descriptor.NetworkOffset)
				require.EqualValues(t, 34, descriptor.TransportOffset)
				require.EqualValues(t, layers.IPProtocolICMPv4, descriptor.TransportType)
			}()

			currentKey, current, err := objectshm.ReadSlot(front, 0)
			require.NoError(t, err)
			require.Equal(t, key, currentKey)
			require.Equal(t, pin, current)
			require.Equal(t, maximum, statemap.MaxDeadline(front))
			require.EqualValues(t, 1, front.KeyCursor)
			require.EqualValues(t, 1, atomic.LoadUint64(table.WorkerCursors.Get()))
			if tc.reason != "" {
				want := map[string][]uint64{
					"unrdup_unserved": {0}, "unrdup_unprovable": {0}, "unrdup_stale": {0}, "unrdup_ambiguous": {0},
					"unrdup_owned": {0}, "unrdup_not_owned": {0}, "unrdup_indeterminate": {0}, "unrdup_clone_miss": {0},
					"unrdup_not_ready": {0}, "unrdup_redistributed": {0, 0}, "unrdup_clones_sent": {0, 0},
					"unrdup_misaddressed": {0}, "unrdup_malformed": {0}, "unrdup_tunneled_received": {1, uint64(len(clone))},
				}
				want[tc.reason] = []uint64{1}
				if tc.reason == "unrdup_clone_miss" {
					want["unrdup_not_owned"] = []uint64{1}
				}
				counts, err := generation.ModuleCounters(distributor[0], nil)
				require.NoError(t, err)
				for _, counter := range counts {
					if values, ok := want[counter.Name]; ok {
						require.Equal(t, [][]uint64{values}, counter.Values, counter.Name)
						delete(want, counter.Name)
					}
				}
				require.Empty(t, want)
				dataplane.RequireModuleCounter(t, distributor[0], "drop", 1, uint64(len(clone)))
				dataplane.RequireModuleCounter(t, balancer[0], "rx", 1, uint64(len(request)))
				dataplane.RequireModuleCounter(t, balancer[0], "tx", 1, uint64(len(first.Output[0])))
				dataplane.RequireModuleCounter(t, balancer[0], "drop", 0, 0)

				// Restoring the association must make the original pin usable again.
				require.NoError(t, prepare())
			}
			retry, err := dataplane.Round(0, 0, reverseICMPClone(t, message, peer, local))
			require.NoError(t, err)
			require.Empty(t, retry.Drop)
			require.Len(t, retry.Output, 1)
			require.Len(t, retry.Output[0], len(message)+20)
			require.Equal(t, config.RealServers[0].DestinationAddress.AsSlice(), retry.Output[0][30:34])
			require.Equal(t, message[14:], retry.Output[0][34:])
			require.Len(t, retry.OutputDescriptors, 1)
			require.EqualValues(t, 14, retry.OutputDescriptors[0].NetworkOffset)
			require.EqualValues(t, 34, retry.OutputDescriptors[0].TransportOffset)
			require.EqualValues(t, layers.IPProtocolIPv4, retry.OutputDescriptors[0].TransportType)
			require.Equal(t, []uint16{0}, retry.OutputFlags)
			require.EqualValues(t, 1, atomic.LoadUint64(table.WorkerCursors.Get()))
		})
	}
}
