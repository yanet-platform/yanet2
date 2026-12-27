package yanetsnap

import (
	"bytes"
	"context"
	"fmt"
	"net/netip"

	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	routefb "github.com/yanet-platform/yanet2/modules/route/controlplane/routefb/v1"
)

type routeModule struct{}

func (m routeModule) Show(ctx context.Context, connection grpc.ClientConnInterface, name string) ([]byte, error) {
	response, err := routefb.NewRouteServiceClient(connection).ShowFIB(ctx, routefb.NewShowFIBRequest(name))
	if err != nil {
		return nil, err
	}
	if string(response.ModuleName()) != name {
		return nil, fmt.Errorf("received route %q, expected %q", response.ModuleName(), name)
	}
	return response.Table().Bytes, nil
}

func (m routeModule) Load(name string, data []byte) (BinaryConfig, error) {
	var request routefb.UpdateFIBRequest
	if !request.InitFlatBuffer(data) {
		return nil, fmt.Errorf("invalid route FlatBuffer")
	}
	if err := request.Validate(); err != nil {
		return nil, err
	}
	if string(request.ModuleName()) != name {
		return nil, fmt.Errorf("file contains route %q, expected %q", request.ModuleName(), name)
	}
	return RouteConfig{Request: &request}, nil
}

// RouteConfig exposes the verified request so replay can infer whether
// the source gateway had nexthop counters enabled.
type RouteConfig struct {
	Request *routefb.UpdateFIBRequest
}

func (m RouteConfig) Restore(ctx context.Context, connection grpc.ClientConnInterface) error {
	_, err := routefb.NewRouteServiceClient(connection).UpdateFIB(ctx, xgrpc.WrapFlatBuffer[routefb.UpdateFIBRequest](m.Request.Table().Bytes))
	return err
}

// Equal preserves range and ECMP order. Direct hosts are keyed by address
// and may appear in a different order after replay.
func (m RouteConfig) Equal(other BinaryConfig) bool {
	config, ok := other.(RouteConfig)
	if !ok {
		return false
	}
	left, right := m.Request, config.Request
	if bytes.Equal(left.Table().Bytes, right.Table().Bytes) {
		return true
	}
	if !bytes.Equal(left.ModuleName(), right.ModuleName()) || left.EntriesLength() != right.EntriesLength() || left.HostsLength() != right.HostsLength() {
		return false
	}
	var first, second routefb.FIBEntry
	var firstHop, secondHop routefb.FIBNexthop
	for idx := range left.EntriesLength() {
		left.Entries(&first, idx)
		right.Entries(&second, idx)
		start, end, _ := first.Range(nil).ToRange()
		otherStart, otherEnd, _ := second.Range(nil).ToRange()
		if start != otherStart || end != otherEnd || first.NexthopsLength() != second.NexthopsLength() {
			return false
		}
		for member := range first.NexthopsLength() {
			first.Nexthops(&firstHop, member)
			second.Nexthops(&secondHop, member)
			if !sameNexthop(&firstHop, &secondHop) {
				return false
			}
		}
	}
	hosts := make(map[netip.Addr]int, left.HostsLength())
	var host routefb.FIBHost
	for idx := range left.HostsLength() {
		left.Hosts(&host, idx)
		address, _ := host.Address(nil).ToAddr()
		hosts[address] = idx
	}
	for idx := range right.HostsLength() {
		right.Hosts(&host, idx)
		address, _ := host.Address(nil).ToAddr()
		origin, ok := hosts[address]
		if !ok {
			return false
		}
		host.Nexthop(&secondHop)
		left.Hosts(&host, origin)
		if !sameNexthop(host.Nexthop(&firstHop), &secondHop) {
			return false
		}
		delete(hosts, address)
	}
	return true
}

func sameNexthop(left, right *routefb.FIBNexthop) bool {
	return left.SrcMac(nil).Addr() == right.SrcMac(nil).Addr() &&
		left.DstMac(nil).Addr() == right.DstMac(nil).Addr() &&
		bytes.Equal(left.Device(), right.Device()) && bytes.Equal(left.Counter(), right.Counter())
}
