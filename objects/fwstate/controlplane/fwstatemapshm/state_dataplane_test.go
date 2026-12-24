//go:build linux && (amd64 || arm64)

package fwstatemapshm_test

import (
	"errors"
	"net"
	"testing"
	"time"

	"github.com/c2h5oh/datasize"
	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/sdk"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/acl/controlplane/aclshm"
	"github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstateshm"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
)

// stateDataplane is a one-worker dataplane whose port0 input runs the ACL
// config acl0 and then the fwstate config fw0, both linking the Go-built
// IPv4 map fw4, all published by the agent "owner".
type stateDataplane struct {
	*nativetest.Dataplane
	fwMap *fwstatemapshm.Map
	start time.Time
}

// host returns the /32 network of an IPv4 address.
func host(address string) []xnetip.Contiguous[xnetip.Network4] {
	return []xnetip.Contiguous[xnetip.Network4]{xnetip.MustParseContiguous4(address + "/32")}
}

// newStateDataplane returns a state dataplane whose acl0 creates state for
// UDP from 10.0.0.1 to 10.0.0.2 and checks state for UDP back, denying
// what it finds none for.
func newStateDataplane(t *testing.T) *stateDataplane {
	t.Helper()
	return stateDataplaneWithMemory(t, 32*datasize.MB)
}

func stateDataplaneWithMemory(t *testing.T, memorySize datasize.ByteSize) *stateDataplane {
	t.Helper()
	dataplane := nativetest.NewDataplane(t, nativetest.Config{
		CPMemory:    uint64(memorySize + 96*datasize.MB),
		Devices:     []string{"port0"},
		Modules:     []string{"acl", "fwstate"},
		DeviceTypes: []string{"plain"},
		ObjectTypes: []string{"fwstate_map_v4", "fwstate_map_v6"},
	})
	instance := dataplane.Instance()
	deliver := cpconfig.WithDelivery(dataplane.Deliver)
	owner, err := agent.Attach(instance, "owner", uint64(memorySize))
	require.NoError(t, err)
	memory := &stateDataplane{Dataplane: dataplane, start: time.Unix(1000, 0)}
	require.NoError(t, dataplane.SetTime(memory.start))

	memory.fwMap, err = fwstatemapshm.NewMap(owner, "fw4", fwstatemapshm.KindV4, fwstatemapshm.Config{IndexSize: 1024, ExtraBucketCount: 64, WorkerCount: 1})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateObjects(instance, []*layout.CpObject{memory.fwMap.Object()}, deliver))
	udp := filter.ProtoRanges{{From: 17, To: 17}}
	acl, err := aclshm.NewConfig(owner, "acl0", []aclshm.ACLRule{
		{
			Kind:    aclshm.RuleKindL3,
			Actions: []aclshm.ACLAction{{Kind: aclshm.ActionCreateState}, {Kind: aclshm.ActionAllow}},
			Src4s:   host("10.0.0.1"), Dst4s: host("10.0.0.2"), ProtoRanges: udp,
		},
		{
			Kind:    aclshm.RuleKindL3,
			Actions: []aclshm.ACLAction{{Kind: aclshm.ActionCheckState}, {Kind: aclshm.ActionDeny}},
			Src4s:   host("10.0.0.2"), Dst4s: host("10.0.0.1"), ProtoRanges: udp,
		},
	}, "fw4", "")
	require.NoError(t, err)
	fw0, err := fwstateshm.NewModule(owner, "fw0", nil, "fw4", "")
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(instance, []*layout.CpModule{acl, fw0}, deliver))
	require.NoError(t, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{
		Name: "state",
		Chains: []cpconfig.FunctionChainConfig{{Chain: cpconfig.ChainConfig{Name: "state", Modules: []cpconfig.ChainModuleConfig{
			{Type: "acl", Name: "acl0"}, {Type: "fwstate", Name: "fw0"},
		}}, Weight: 1}},
	}}, deliver))
	require.NoError(t, cpconfig.UpdatePipelines(instance, []cpconfig.PipelineConfig{{Name: "state", Functions: []string{"state"}}}, deliver))
	device, err := cpconfig.NewPlainDevice(owner, cpconfig.DeviceConfig{Name: "port0", Input: []cpconfig.DevicePipelineConfig{{Name: "state", Weight: 1}}})
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateDevices(instance, []*layout.CpDevice{device}, deliver))
	return memory
}

// round runs a UDP datagram between the addresses and ports through
// port0 at the given time after the start.
func (m *stateDataplane) round(t *testing.T, after time.Duration, src string, srcPort uint16, dst string, dstPort uint16) {
	t.Helper()
	require.NoError(t, m.SetTime(m.start.Add(after)))
	ip := &layers.IPv4{Version: 4, TTL: 64, Protocol: layers.IPProtocolUDP, SrcIP: net.ParseIP(src), DstIP: net.ParseIP(dst)}
	udp := &layers.UDP{SrcPort: layers.UDPPort(srcPort), DstPort: layers.UDPPort(dstPort)}
	require.NoError(t, udp.SetNetworkLayerForChecksum(ip))
	buffer := gopacket.NewSerializeBuffer()
	options := gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}
	ethernet := &layers.Ethernet{SrcMAC: net.HardwareAddr{2, 0, 0, 0, 0, 1}, DstMAC: net.HardwareAddr{2, 0, 0, 0, 0, 2}, EthernetType: layers.EthernetTypeIPv4}
	require.NoError(t, gopacket.SerializeLayers(buffer, options, ethernet, ip, udp, gopacket.Payload("data")))
	_, err := m.Round(0, 0, buffer.Bytes())
	require.NoError(t, err)
}

// aclCount returns what acl0 counted under the counter's name.
func (m *stateDataplane) aclCount(t *testing.T, name string) uint64 {
	t.Helper()
	pinned, err := m.Instance().Pin()
	require.NoError(t, err)
	defer pinned.Release()
	groups, err := pinned.Counters([]zone.CounterTag{{Key: "module_name", Value: "acl0"}})
	require.NoError(t, err)
	total := uint64(0)
	for _, group := range groups {
		for _, counter := range group.Counters {
			if counter.Name == name {
				for _, values := range counter.Values {
					total += values[0]
				}
			}
		}
	}
	return total
}

// barrier waits for all workers to switch to the current layer chain.
func (m *stateDataplane) barrier(t *testing.T) {
	t.Helper()
	require.NoError(t, cpconfig.RefreshObject(m.Instance(), m.fwMap.Object(), nil, cpconfig.WithDelivery(m.Deliver)))
}

// Test_Map_ServesStateAcrossLayers verifies that ACL finds the state it
// created in a Go-built map: in the layer it was created in, behind a
// newer layer inserted later, and in the newer layer once a refresh moved
// it there and the older layer was reclaimed.
func Test_Map_ServesStateAcrossLayers(t *testing.T) {
	dataplane := newStateDataplane(t)
	reverse := func(after time.Duration) {
		dataplane.round(t, after, "10.0.0.2", 53, "10.0.0.1", 1000)
	}

	reverse(0)
	require.Equal(t, uint64(1), dataplane.aclCount(t, "acl_action_check_miss"), "no state before one is created")

	dataplane.round(t, time.Second, "10.0.0.1", 1000, "10.0.0.2", 53)
	reverse(2 * time.Second)
	require.Equal(t, uint64(1), dataplane.aclCount(t, "acl_action_check_pass"))

	require.NoError(t, dataplane.fwMap.InsertLayer(1024, 64, 1, cpconfig.WithDelivery(dataplane.Deliver)))
	reverse(3 * time.Second)
	require.Equal(t, uint64(2), dataplane.aclCount(t, "acl_action_check_pass"), "the state is found behind the new layer")

	dataplane.round(t, 10*time.Second, "10.0.0.1", 1000, "10.0.0.2", 53)
	expired := uint64(dataplane.start.Add(31 * time.Second).UnixNano())
	require.True(t, dataplane.fwMap.HasReclaimable(expired))
	dataplane.barrier(t)
	dataplane.fwMap.UnlinkStaleLayers(expired)
	dataplane.barrier(t)
	retired := dataplane.fwMap.Table().Stale.Get()
	require.NotNil(t, retired)
	require.Zero(t, retired.DpRefcnt)
	require.Zero(t, retired.Buckets.AbsView)
	require.Zero(t, retired.KeyStore.AbsView)
	require.Zero(t, retired.ValueStore.AbsView)
	dataplane.fwMap.FreeStaleLayers()
	require.Equal(t, uint32(1), dataplane.fwMap.Stats().LayerCount)

	reverse(31 * time.Second)
	require.Equal(t, uint64(3), dataplane.aclCount(t, "acl_action_check_pass"), "the refreshed state is found in the new layer")
	require.Equal(t, uint64(1), dataplane.aclCount(t, "acl_action_check_miss"))
}

// Test_Map_ActivatesAfterDelivery sends packets through the incoming
// context on both sides of the control plane's activation.
func Test_Map_ActivatesAfterDelivery(t *testing.T) {
	dp := newStateDataplane(t)
	table := dp.fwMap.Table()
	old := table.Head.Get()
	deliver := cpconfig.WithDelivery(func(config *layout.DpConfig, gen *layout.CpConfigGen) error {
		if err := dp.Deliver(config, gen); err != nil {
			return err
		}
		dp.round(t, time.Second, "10.0.0.1", 1000, "10.0.0.2", 53)
		require.Same(t, old, table.Head.Get())
		require.Equal(t, uint32(1), old.KeyCursor)
		require.Zero(t, table.Pending.Get().KeyCursor)
		return nil
	})
	require.NoError(t, dp.fwMap.InsertLayer(2048, 64, 1, deliver))
	dp.round(t, 2*time.Second, "10.0.0.1", 1001, "10.0.0.2", 53)
	require.Equal(t, uint32(1), old.KeyCursor)
	require.Equal(t, uint32(1), table.Head.Get().KeyCursor)
	dp.round(t, 3*time.Second, "10.0.0.2", 53, "10.0.0.1", 1000)
	dp.round(t, 4*time.Second, "10.0.0.2", 53, "10.0.0.1", 1001)
	require.Equal(t, uint64(2), dp.aclCount(t, "acl_action_check_pass"))
}

// Test_Map_ConcurrentBarrier verifies that a publication started during
// delivery sees the outcome of rotation and never its pending layer.
func Test_Map_ConcurrentBarrier(t *testing.T) {
	for _, outcome := range []string{"accepted", "refused"} {
		t.Run(outcome, func(t *testing.T) {
			dp := newStateDataplane(t)
			m := dp.fwMap
			table := m.Table()
			old := table.Head.Get()
			refused := errors.New("refuse rotation")
			started := make(chan struct{})
			done := make(chan error, 1)
			deliver := cpconfig.WithDelivery(func(config *layout.DpConfig, gen *layout.CpConfigGen) error {
				next := table.Pending.Get()
				require.NotNil(t, next)
				want := next
				if outcome == "refused" {
					want = old
				}
				check := cpconfig.WithGenerationCheck(func(*layout.CpConfigGen, *layout.CpConfigGen) error {
					if !table.Pending.IsNil() || table.Head.Get() != want {
						return errors.New("barrier observed an unfinished rotation")
					}
					return nil
				})
				go func() {
					close(started)
					done <- cpconfig.RefreshObject(dp.Instance(), m.Object(), nil, cpconfig.WithDelivery(dp.Deliver), check)
				}()
				<-started
				if outcome == "refused" {
					return refused
				}
				return dp.Deliver(config, gen)
			})
			err := m.InsertLayer(2048, 64, 1, deliver)
			if outcome == "refused" {
				require.ErrorIs(t, err, refused)
			} else {
				require.NoError(t, err)
			}
			require.NoError(t, <-done)
		})
	}
}

// Test_Map_RefusedLayer verifies that an invalid pending store leaves
// the previous head mounted and usable.
func Test_Map_RefusedLayer(t *testing.T) {
	dataplane := newStateDataplane(t)
	m := dataplane.fwMap
	table := m.Table()
	head := table.Head.Get()
	generation := m.Generation()
	heldBefore := held(objectContext(m))
	dataplane.round(t, time.Second, "10.0.0.1", 1000, "10.0.0.2", 53)
	refuse := cpconfig.WithDelivery(func(dp *layout.DpConfig, gen *layout.CpConfigGen) error {
		require.Same(t, head, table.Head.Get())
		candidate := table.Pending.Get()
		require.NotNil(t, candidate)
		candidate.ValueStore.ElemLen++
		return dataplane.Deliver(dp, gen)
	})
	require.Error(t, m.InsertLayer(2048, 64, 1, refuse))
	require.True(t, table.Pending.IsNil())
	require.Same(t, head, table.Head.Get())
	require.Equal(t, generation, m.Generation())
	require.Equal(t, heldBefore, held(objectContext(m)))
	dataplane.round(t, 2*time.Second, "10.0.0.2", 53, "10.0.0.1", 1000)
	require.Equal(t, uint64(1), dataplane.aclCount(t, "acl_action_check_pass"))
}

// Test_Map_RefusesUnsplittableLayer verifies that an oversized store
// leaves the mounted map usable when the page cannot be remapped.
func Test_Map_RefusesUnsplittableLayer(t *testing.T) {
	dataplane := stateDataplaneWithMemory(t, 160*datasize.MB)
	m := dataplane.fwMap
	m.Object().Entity.Vmaps.PageSize = 1 << 30
	head, before := m.Table().Head.Get(), held(objectContext(m))
	dataplane.round(t, time.Second, "10.0.0.1", 1000, "10.0.0.2", 53)
	err := m.InsertLayer(1<<21, 64, 1, cpconfig.WithDelivery(dataplane.Deliver))
	require.ErrorIs(t, err, sdk.ErrInvalidArgument)
	require.Same(t, head, m.Table().Head.Get())
	require.Equal(t, before, held(objectContext(m)))
	dataplane.round(t, 2*time.Second, "10.0.0.2", 53, "10.0.0.1", 1000)
	require.Equal(t, uint64(1), dataplane.aclCount(t, "acl_action_check_pass"))
}

// Test_Map_MountsSplitLayer verifies that both processes read and write
// the same record even when it straddles two blocks.
func Test_Map_MountsSplitLayer(t *testing.T) {
	for _, tc := range []struct {
		name     string
		pageSize uint64
	}{
		{name: "mounted"},
		{name: "2 MiB page alignment", pageSize: 2 << 20},
	} {
		t.Run(tc.name, func(t *testing.T) {
			checkSplitLayer(t, tc.pageSize)
		})
	}
}

// checkSplitLayer selects the allocator geometry before building a layer.
func checkSplitLayer(t *testing.T, pageSize uint64) {
	dataplane := stateDataplaneWithMemory(t, 320*datasize.MB)
	m := dataplane.fwMap
	if pageSize != 0 {
		m.Object().Entity.Vmaps.PageSize = pageSize
	}
	require.NoError(t, m.InsertLayer(1<<21, 64, 1, cpconfig.WithDelivery(dataplane.Deliver)))
	head := m.Table().Head.Get()
	require.NotZero(t, head.DpRefcnt)
	require.NotZero(t, head.Buckets.AbsView)
	require.NotZero(t, head.KeyStore.AbsView)
	require.NotZero(t, head.ValueStore.AbsView)
	// The allocator can put the smaller block first. Position the
	// idle harness at the actual split and exercise both neighbours.
	first := head.ValueStore.Extents.Get()
	width := uint32(head.ValueSize)
	require.NotZero(t, first.Bytes%width)
	boundary := first.Bytes / width
	require.Positive(t, boundary)
	require.Less(t, boundary+1, head.IndexSize)
	head.KeyCursor = boundary - 1
	for port := uint16(1000); port <= 1002; port++ {
		after := time.Duration(port-1000) * 2 * time.Second
		dataplane.round(t, after+time.Second, "10.0.0.1", port, "10.0.0.2", 53)
		dataplane.round(t, after+2*time.Second, "10.0.0.2", 53, "10.0.0.1", port)
	}
	require.Equal(t, boundary+2, head.KeyCursor)
	require.Equal(t, uint64(3), dataplane.aclCount(t, "acl_action_check_pass"))
	for range 2 {
		entries, _, _, err := m.ReadForward(0, int64(boundary-1), true, 0, 3)
		require.NoError(t, err)
		require.Len(t, entries, 3)
		for idx, entry := range entries {
			require.Equal(t, uint32(1000+idx), entry.Key.SrcPort)
			require.Equal(t, uint64(1), entry.Value.PacketsBackward)
		}
	}

	// Retire the borrowed mapping through the same barriers as a live map.
	require.NoError(t, m.InsertLayer(1024, 64, 1, cpconfig.WithDelivery(dataplane.Deliver)))
	dataplane.barrier(t)
	m.UnlinkStaleLayers(^uint64(0))
	m.UnlinkStaleLayers(^uint64(0))
	dataplane.barrier(t)
	require.Zero(t, head.DpRefcnt)
	m.FreeStaleLayers()
	require.Equal(t, uint32(1), m.Stats().LayerCount)
}

// Test_Map_RefusesUnusedLayer verifies that a generation check can
// refuse a layer even before any module links to the object.
func Test_Map_RefusesUnusedLayer(t *testing.T) {
	dp := nativetest.NewDataplane(t, nativetest.Config{Workers: 2, Modules: []string{"blackhole"}, ObjectTypes: []string{"fwstate_map_v4"}})
	owner := dp.AttachAgent(t, "owner", 16<<20)
	m, err := fwstatemapshm.NewMap(owner, "unused", fwstatemapshm.KindV4, smallConfig(2))
	require.NoError(t, err)
	deliver := cpconfig.WithDelivery(dp.Deliver)
	require.NoError(t, cpconfig.UpdateObjects(dp.Instance(), []*layout.CpObject{m.Object()}, deliver))
	require.Zero(t, m.Object().Entity.DpRefcnt)
	before, head, generation := held(objectContext(m)), m.Table().Head.Get(), m.Generation()
	refused := errors.New("refuse layer")
	check := cpconfig.WithGenerationCheck(func(*layout.CpConfigGen, *layout.CpConfigGen) error {
		require.True(t, m.Table().Pending.IsNil())
		return refused
	})
	require.ErrorIs(t, m.InsertLayer(2048, 64, 2, deliver, check), refused)
	require.Same(t, head, m.Table().Head.Get())
	require.True(t, m.Table().Pending.IsNil())
	require.Equal(t, generation, m.Generation())
	require.Equal(t, before, held(objectContext(m)))
}

// Test_Map_RefusedNAT64Layer verifies that refusing the second table
// also releases the first candidate and leaves both heads unchanged.
func Test_Map_RefusedNAT64Layer(t *testing.T) {
	dp := nativetest.NewDataplane(t, nativetest.Config{Workers: 2, Modules: []string{"blackhole"}, ObjectTypes: []string{"nat64state_map"}})
	owner := dp.AttachAgent(t, "owner", 16<<20)
	m, err := fwstatemapshm.NewMap(owner, "nat", fwstatemapshm.KindNAT64, smallConfig(2))
	require.NoError(t, err)
	deliver := cpconfig.WithDelivery(dp.Deliver)
	require.NoError(t, cpconfig.UpdateObjects(dp.Instance(), []*layout.CpObject{m.Object()}, deliver))
	module, err := cpconfig.NewBlackhole(owner, "link")
	require.NoError(t, err)
	_, err = cpconfig.LinkObject(module, m.Kind().ObjectType(), m.Name())
	require.NoError(t, err)
	require.NoError(t, cpconfig.UpdateModules(dp.Instance(), []*layout.CpModule{module}, deliver))
	tables := m.Tables()
	heads := []*layout.Fwmap{tables[0].Head.Get(), tables[1].Head.Get()}
	mount := func(layer *layout.Fwmap) [4]uint64 {
		return [4]uint64{layer.DpRefcnt, uint64(layer.Buckets.AbsView), uint64(layer.KeyStore.AbsView), uint64(layer.ValueStore.AbsView)}
	}
	mounted := [2][4]uint64{mount(heads[0]), mount(heads[1])}
	for _, values := range mounted {
		for _, value := range values {
			require.NotZero(t, value)
		}
	}
	before := held(objectContext(m))
	generation := m.Generation()
	refuse := cpconfig.WithDelivery(func(config *layout.DpConfig, gen *layout.CpConfigGen) error {
		lan := tables[0].Pending.Get()
		wan := tables[1].Pending.Get()
		require.NotNil(t, lan)
		require.NotNil(t, wan)
		wan.KeyStore.ElemLen++
		err := dp.Deliver(config, gen)
		require.Zero(t, mount(lan))
		require.Zero(t, mount(wan))
		return err
	})
	require.Error(t, m.InsertLayer(2048, 64, 2, refuse))
	require.Equal(t, generation, m.Generation())
	require.Equal(t, before, held(objectContext(m)))
	for idx, table := range tables {
		require.Same(t, heads[idx], table.Head.Get())
		require.True(t, table.Pending.IsNil())
		require.Equal(t, mounted[idx], mount(heads[idx]))
	}
	require.NoError(t, m.InsertLayer(2048, 64, 2, deliver))
	require.Equal(t, generation+2, m.Generation())
	for idx, table := range tables {
		require.Same(t, heads[idx], table.Head.Get().Next.Get())
		require.NotZero(t, table.Head.Get().KeyStore.AbsView)
	}
}
