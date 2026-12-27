package yanetsnap_test

import (
	"context"
	"errors"
	"net/netip"
	"os"
	"path/filepath"
	"testing"

	flatbuffers "github.com/google/flatbuffers/go"
	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/common/go/xgrpc/fbtest"
	ynfb "github.com/yanet-platform/yanet2/controlplane/ynfb/v1"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/hwroute"
	routefb "github.com/yanet-platform/yanet2/modules/route/controlplane/routefb/v1"
	"github.com/yanet-platform/yanet2/tools/yanetsnap"
)

type snapshotRoute struct {
	routefb.UnimplementedRouteServiceServer

	response *xgrpc.FlatBuffer[routefb.ShowFIBResponse]
	writes   chan *routefb.UpdateFIBRequest
}

func (m *snapshotRoute) ShowFIB(
	ctx context.Context,
	request *routefb.ShowFIBRequest,
) (*xgrpc.FlatBuffer[routefb.ShowFIBResponse], error) {
	if string(request.Name()) != "edge" || request.Ipv4Only() || request.Ipv6Only() {
		return nil, errors.New("expected an unfiltered ShowFIB request for edge")
	}
	return m.response, nil
}

func (m *snapshotRoute) UpdateFIB(
	ctx context.Context,
	request *routefb.UpdateFIBRequest,
) (*xgrpc.FlatBuffer[routefb.UpdateFIBResponse], error) {
	m.writes <- request
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&routefb.UpdateFIBResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[routefb.UpdateFIBResponse](builder), nil
}

// Test_FlatBuffers_RouteReplay verifies that an unfiltered ShowFIB can
// replace the entire table without rebuilding its entries or direct hosts.
func Test_FlatBuffers_RouteReplay(t *testing.T) {
	inspected := &ynfb.InspectResponseT{InstanceInfo: &ynfb.InstanceInfoT{
		CpConfigs: []*ynfb.CPConfigInfoT{{Type: "route", Name: "edge"}},
	}}
	hop := hwroute.HardwareRoute{
		SourceMAC: [6]byte{2, 0, 0, 0, 0, 1}, DestinationMAC: [6]byte{2, 0, 0, 0, 0, 2}, Device: "eth0",
	}
	builder := routefb.NewFIBBuilder(1, 1)
	builder.AddNexthop(hop, "nexthop_edge")
	require.NoError(t, builder.AddEntry(netip.MustParseAddr("10.0.0.0"), netip.MustParseAddr("10.0.0.255")))
	builder.AddHost(netip.MustParseAddr("2001:db8::1"), hop)
	route := &snapshotRoute{response: builder.FinishShow("edge"), writes: make(chan *routefb.UpdateFIBRequest, 1)}
	connection := dialFake(t, inspected, func(server *grpc.Server) {
		routefb.RegisterRouteServiceServer(server, route)
	})
	directory := t.TempDir()
	writer, err := yanetsnap.NewWriter(directory, "source")
	require.NoError(t, err)
	require.NoError(t, yanetsnap.Dump(t.Context(), connection, writer, yanetsnap.DumpOptions{}))
	snapshot, err := yanetsnap.Load(directory)
	require.NoError(t, err)
	path := filepath.Join(directory, "configs", "route", "edge.fb")
	data, err := os.ReadFile(path)
	require.NoError(t, err)
	for range 2 {
		report, err := snapshot.Restore(t.Context(), connection, yanetsnap.RestoreOptions{})
		require.NoError(t, err)
		require.Equal(t, 1, report.Applied)
		request := <-route.writes
		require.Equal(t, data, request.Table().Bytes)
		require.Equal(t, "edge", string(request.ModuleName()))
		require.Equal(t, 1, request.EntriesLength())
		require.Equal(t, 1, request.HostsLength())
	}
	require.NoError(t, os.WriteFile(path, data[:len(data)/2], 0o600))
	_, err = yanetsnap.Load(directory)
	require.Error(t, err)
}

// Test_RouteConfig_Equal verifies that only host order is immaterial.
// Both range priority and the positions of ECMP members affect forwarding.
func Test_RouteConfig_Equal(t *testing.T) {
	first := hwroute.HardwareRoute{Device: "eth0"}
	second := hwroute.HardwareRoute{Device: "eth1"}
	ipv4 := netip.MustParseAddr("192.0.2.1")
	ipv6 := netip.MustParseAddr("2001:db8::1")
	build := func(entries, hosts []netip.Addr, hops []hwroute.HardwareRoute, counter string, hostHop hwroute.HardwareRoute) yanetsnap.RouteConfig {
		builder := routefb.NewFIBBuilder(len(entries), len(hosts))
		for _, address := range entries {
			for _, hop := range hops {
				builder.AddNexthop(hop, counter)
			}
			require.NoError(t, builder.AddEntry(address, address))
		}
		for _, address := range hosts {
			builder.AddHost(address, hostHop)
		}
		request := fbtest.Receive(builder.FinishUpdate("edge"))
		return yanetsnap.RouteConfig{Request: request}
	}
	order := []netip.Addr{ipv4, ipv6}
	reversed := []netip.Addr{ipv6, ipv4}
	hops := []hwroute.HardwareRoute{first, second}
	config := build(order, order, hops, "", first)
	require.True(t, config.Equal(build(order, reversed, hops, "", first)))
	require.False(t, config.Equal(build(reversed, order, hops, "", first)))
	require.False(t, config.Equal(build(order, order, []hwroute.HardwareRoute{second, first}, "", first)))
	require.False(t, config.Equal(build(order, order, hops, "nexthop_edge", first)))
	require.False(t, config.Equal(build(order, order, hops, "", second)))
}
