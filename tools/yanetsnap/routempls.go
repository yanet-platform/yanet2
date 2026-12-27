package yanetsnap

import (
	"bytes"
	"context"
	"fmt"
	"net/netip"
	"slices"

	"google.golang.org/grpc"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	routemplsfb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsfb/v1"
)

type routeMPLSModule struct{}

func (m routeMPLSModule) Show(ctx context.Context, connection grpc.ClientConnInterface, name string) ([]byte, error) {
	response, err := routemplsfb.NewRouteMPLSServiceClient(connection).ShowConfig(ctx, routemplsfb.NewShowConfigRequest(name))
	if err != nil {
		return nil, err
	}
	if string(response.Name()) != name {
		return nil, fmt.Errorf("received route-mpls %q, expected %q", response.Name(), name)
	}
	return response.Table().Bytes, nil
}

// Reads have the replacement layout. Verify the file once before replay.
func (m routeMPLSModule) Load(name string, data []byte) (BinaryConfig, error) {
	var request routemplsfb.CreateConfigRequest
	if !request.InitFlatBuffer(data) {
		return nil, fmt.Errorf("invalid route-mpls FlatBuffer")
	}
	if err := request.Validate(); err != nil {
		return nil, err
	}
	if string(request.Name()) != name {
		return nil, fmt.Errorf("file contains route-mpls %q, expected %q", request.Name(), name)
	}
	var rule routemplsfb.Rule
	var prefix commonfb.IPPrefix
	var path routemplsfb.NextHop
	for idx := range request.RulesLength() {
		request.Rules(&rule, idx)
		if _, err := rule.Prefix(&prefix).ToPrefix(); err != nil {
			return nil, fmt.Errorf("rules[%d]: prefix: %w", idx, err)
		}
		if _, _, err := rule.Nexthop(&path).TunnelEndpoints(); err != nil {
			return nil, fmt.Errorf("rules[%d]: nexthop: %w", idx, err)
		}
	}
	return routeMPLSConfig(data), nil
}

type routeMPLSConfig []byte

func (m routeMPLSConfig) Restore(ctx context.Context, connection grpc.ClientConnInterface) error {
	_, err := routemplsfb.NewRouteMPLSServiceClient(connection).CreateConfig(
		ctx, xgrpc.WrapFlatBuffer[routemplsfb.CreateConfigRequest](m),
	)
	return err
}

func (m routeMPLSConfig) Equal(other BinaryConfig) bool {
	config, ok := other.(routeMPLSConfig)
	if !ok {
		return false
	}
	if bytes.Equal(m, config) {
		return true
	}
	left := routemplsfb.GetRootAsCreateConfigRequest(m, 0)
	right := routemplsfb.GetRootAsCreateConfigRequest(config, 0)
	if !bytes.Equal(left.Name(), right.Name()) || left.RulesLength() != right.RulesLength() {
		return false
	}
	return slices.EqualFunc(orderedPaths(left), orderedPaths(right), equalPath)
}

type routeMPLSPath struct {
	Prefix  netip.Prefix
	NextHop routemplsfb.NextHop
}

// Prefixes come from a map. The original order within each ECMP group
// determines which tunnel carries a flow.
func orderedPaths(request *routemplsfb.CreateConfigRequest) []routeMPLSPath {
	paths := make([]routeMPLSPath, request.RulesLength())
	var rule routemplsfb.Rule
	var prefix commonfb.IPPrefix
	for idx := range paths {
		request.Rules(&rule, idx)
		paths[idx].Prefix, _ = rule.Prefix(&prefix).ToPrefix()
		rule.Nexthop(&paths[idx].NextHop)
	}
	slices.SortStableFunc(paths, func(left, right routeMPLSPath) int {
		return left.Prefix.Compare(right.Prefix)
	})
	return paths
}

func equalPath(left, right routeMPLSPath) bool {
	var first, second commonfb.IPAddress
	return left.Prefix == right.Prefix &&
		left.NextHop.Kind() == right.NextHop.Kind() &&
		left.NextHop.Label() == right.NextHop.Label() &&
		left.NextHop.Weight() == right.NextHop.Weight() &&
		bytes.Equal(left.NextHop.Counter(), right.NextHop.Counter()) &&
		bytes.Equal(left.NextHop.SourceIp(&first).AddrBytes(), right.NextHop.SourceIp(&second).AddrBytes()) &&
		bytes.Equal(left.NextHop.DestinationIp(&first).AddrBytes(), right.NextHop.DestinationIp(&second).AddrBytes())
}
