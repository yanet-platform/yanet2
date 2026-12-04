package l3b_test

import (
	"net/netip"
	"testing"
	"unsafe"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	controlplane "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
)

type testAgent struct {
	*agent.Agent
	dataplane *nativetest.Dataplane
}

func (m *testAgent) Operations() controlplane.SharedMemoryOps {
	return controlplane.NewSharedMemoryOps(m.Agent, cpconfig.WithDelivery(m.dataplane.Deliver))
}

func (m *testAgent) BlockAllocatorFreeSize() uintptr {
	return shmalloc.FreeSize(&m.Agent.Agent.BlockAllocator)
}

func (m *testAgent) ModuleConfigs(t *testing.T) []zone.Module {
	t.Helper()
	generation, err := m.Instance.Pin()
	require.NoError(t, err)
	defer generation.Release()
	return generation.Modules()
}

type testDataplane struct{ *nativetest.Dataplane }

func (m *testDataplane) PublishedExecutionContext(_ uint32) (uintptr, error) {
	generation, err := m.Instance().Pin()
	if err != nil {
		return 0, err
	}
	defer generation.Release()
	return uintptr(unsafe.Pointer(generation.Gen)), nil
}

func (m *testDataplane) PublishedGeneration() uint64 {
	generation, err := m.Instance().Pin()
	if err != nil {
		panic(err)
	}
	defer generation.Release()
	if generation.Gen == nil {
		return 0
	}
	return generation.Gen.Gen
}

type realInfo struct {
	Enabled            bool
	DestinationAddress netip.Addr
	SourceNet          xnetip.Network
}

type serviceInfo struct {
	IndexMask   uint32
	RealServers []realInfo
}

// Inspect decodes the native allocation rather than the backend's Go snapshot.
func (m *capturedService) Inspect() (*serviceInfo, error) {
	value := &(*layout.L3bVirtualServiceObject)(unsafe.Pointer(m.Object())).VirtualService
	info := &serviceInfo{IndexMask: value.SchedulerIndexMask}
	for _, real := range unsafe.Slice(value.RealServers.Get(), value.RealServerCount) {
		item := realInfo{Enabled: real.State == layout.RealState(layout.L3bRealEnabled)}
		if real.Type == layout.IpFamily(layout.L3bIp4) {
			network := (*layout.Net4)(unsafe.Pointer(&real.SourceNet))
			parsed, err := xnetip.Network4From(netip.AddrFrom4(network.Addr), netip.AddrFrom4(network.Mask))
			if err != nil {
				return nil, err
			}
			item.SourceNet = xnetip.NetworkFrom4(parsed)
			item.DestinationAddress = netip.AddrFrom4((*layout.Net4Addr)(unsafe.Pointer(&real.DestinationAddr)).Bytes)
		} else {
			network := (*layout.Net6)(unsafe.Pointer(&real.SourceNet))
			parsed, err := xnetip.Network6From(netip.AddrFrom16(network.Addr), netip.AddrFrom16(network.Mask))
			if err != nil {
				return nil, err
			}
			item.SourceNet = xnetip.NetworkFrom6(parsed)
			item.DestinationAddress = netip.AddrFrom16((*layout.Net6Addr)(unsafe.Pointer(&real.DestinationAddr)).Bytes)
		}
		info.RealServers = append(info.RealServers, item)
	}
	return info, nil
}
