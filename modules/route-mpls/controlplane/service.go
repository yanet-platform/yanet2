package route_mpls

import (
	"context"
	"fmt"
	"math/bits"
	"net/netip"
	"slices"

	"go.uber.org/zap"

	"github.com/yanet-platform/xnetip"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/maptrie"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	"github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplspb/v1"
	"github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsshm"
)

// RouteMPLSServiceOption configures the RouteMPLSService constructor.
type RouteMPLSServiceOption func(*routeMPLSServiceOptions)

type routeMPLSServiceOptions struct {
	Log *zap.Logger
}

func newRouteMPLSServiceOptions() *routeMPLSServiceOptions {
	return &routeMPLSServiceOptions{
		Log: zap.NewNop(),
	}
}

// WithRouteMPLSServiceLog sets the logger for the RouteMPLSService.
func WithRouteMPLSServiceLog(log *zap.Logger) RouteMPLSServiceOption {
	return func(o *routeMPLSServiceOptions) {
		o.Log = log
	}
}

// RouteMPLSService is the gRPC service implementation for the route-mpls
// module.
type RouteMPLSService struct {
	routemplspb.UnimplementedRouteMPLSServiceServer

	core *crud.Core[*routeMPLSConfig]

	log *zap.Logger
}

// NextHop holds a single MPLS forwarding nexthop in the service's domain
// model.
type NextHop struct {
	// Source is the tunnel source IP address.
	Source netip.Addr
	// Destination is the tunnel destination IP address.
	Destination netip.Addr
	// MPLSLabel is the outgoing MPLS label.
	MPLSLabel uint32
	// Weight is the ECMP load-balancing weight.
	Weight uint64
	// Counter is the counter name for traffic accounting.
	Counter string
}

// NextHopList is a mutable list of nexthops associated with a single prefix.
type NextHopList struct {
	NextHops []NextHop
}

func (m *NextHopList) lookup(destination netip.Addr, mplsLabel uint32) int {
	for idx, known := range m.NextHops {
		if known.MPLSLabel == mplsLabel &&
			known.Destination == destination {
			return idx
		}
	}
	return -1
}

// Insert adds or replaces a nexthop in the list.
func (m *NextHopList) Insert(nextHop NextHop) {
	if idx := m.lookup(nextHop.Destination, nextHop.MPLSLabel); idx != -1 {
		m.NextHops[idx] = nextHop
	} else {
		m.NextHops = append(m.NextHops, nextHop)
	}
}

// Remove removes a nexthop from the list by destination and MPLS label.
func (m *NextHopList) Remove(nextHop NextHop) {
	if idx := m.lookup(nextHop.Destination, nextHop.MPLSLabel); idx != -1 {
		m.NextHops = slices.Delete(m.NextHops, idx, idx+1)
	}
}

// routeMPLSConfig is the published payload: the prefix trie of the
// module's forwarding state.
type routeMPLSConfig struct {
	Prefixes maptrie.MapTrie[netip.Prefix, netip.Addr, NextHopList]
}

// BuildRules iterates the maptrie from longest to shortest prefix and
// assembles the rules, appending default rules without a tunnel for both
// IPv4 and IPv6 at the end.
func (m *routeMPLSConfig) BuildRules() []routemplsshm.Rule {
	rules := make([]routemplsshm.Rule, 0)

	for prefixLen := 128; prefixLen >= 0; prefixLen-- {
		for prefix, nextHopList := range m.Prefixes[prefixLen] {
			nexthops := make([]routemplsshm.Nexthop, 0, len(nextHopList.NextHops))
			for _, nh := range nextHopList.NextHops {
				nexthops = append(nexthops, nh.ToTunnel())
			}
			normalizeWeights(nexthops)

			rule := routemplsshm.Rule{Nexthops: nexthops}
			if net4, ok := xnetip.ContiguousFromPrefix4(prefix); ok {
				rule.Dst4s = []xnetip.Contiguous[xnetip.Network4]{net4}
			} else if net6, ok := xnetip.ContiguousFromPrefix6(prefix); ok {
				rule.Dst6s = []xnetip.BiContiguous{xnetip.BiContiguousFromContiguous(net6)}
			}

			rules = append(rules, rule)
		}
	}

	rules = append(rules, routemplsshm.Rule{
		Dst4s: []xnetip.Contiguous[xnetip.Network4]{filter.UnspecifiedIPv4},
		Nexthops: []routemplsshm.Nexthop{
			{
				Kind:    routemplsshm.KindNone,
				Weight:  1,
				Counter: "no route mpls v4",
			},
		},
	})

	rules = append(rules, routemplsshm.Rule{
		Dst6s: []xnetip.BiContiguous{filter.UnspecifiedIPv6},
		Nexthops: []routemplsshm.Nexthop{
			{
				Kind:    routemplsshm.KindNone,
				Weight:  1,
				Counter: "no route mpls v6",
			},
		},
	})

	return rules
}

// maxSelectionSlots bounds the selection map of one rule, which takes eight
// bytes a slot and one slot per unit of weight.
//
// With its header the map then fits a 32 KiB allocator block; 4096 slots
// would already take a 64 KiB one.
const maxSelectionSlots = 4000

// normalizeWeights shrinks the weights of one rule's nexthops so their
// selection map stays within maxSelectionSlots.
//
// Dividing by their greatest common divisor keeps every share exact. A sum
// still above the bound is scaled down in proportion, each nonzero weight
// keeping at least one slot, and divided again by the new common divisor.
func normalizeWeights(nexthops []routemplsshm.Nexthop) {
	if !divideByCommonDivisor(nexthops) {
		return
	}

	var slots uint64
	var nonzero uint64
	fits := true
	total := 0.0
	for _, nexthop := range nexthops {
		var carry uint64
		slots, carry = bits.Add64(slots, nexthop.Weight, 0)
		fits = fits && carry == 0 && slots <= maxSelectionSlots
		total += float64(nexthop.Weight)
		if nexthop.Weight != 0 {
			nonzero++
		}
	}
	if fits {
		return
	}

	// The slots beyond the scaled shares hold the one-slot floors.
	budget := 0.0
	if nonzero < maxSelectionSlots {
		budget = float64(maxSelectionSlots - nonzero)
	}
	for idx := range nexthops {
		if nexthops[idx].Weight == 0 {
			continue
		}
		share := float64(nexthops[idx].Weight) / total
		nexthops[idx].Weight = max(1, uint64(share*budget))
	}
	divideByCommonDivisor(nexthops)
}

// divideByCommonDivisor divides the weights by their greatest common
// divisor, reporting false when every weight is zero.
func divideByCommonDivisor(nexthops []routemplsshm.Nexthop) bool {
	var divisor uint64
	for _, nexthop := range nexthops {
		divisor = greatestCommonDivisor(divisor, nexthop.Weight)
	}
	if divisor == 0 {
		return false
	}

	for idx := range nexthops {
		nexthops[idx].Weight /= divisor
	}
	return true
}

// greatestCommonDivisor returns the greatest common divisor of two weights,
// zero only when both are zero.
func greatestCommonDivisor(first uint64, second uint64) uint64 {
	for second != 0 {
		first, second = second, first%second
	}
	return first
}

// ToTunnel converts the nexthop into the tunnel nexthop a route-mpls
// configuration is built of.
func (m *NextHop) ToTunnel() routemplsshm.Nexthop {
	return routemplsshm.Nexthop{
		Kind:        routemplsshm.KindTun,
		Source:      m.Source,
		Destination: m.Destination,
		MPLSLabel:   m.MPLSLabel,
		Weight:      m.Weight,
		Counter:     m.Counter,
	}
}

// NewRouteMPLSService builds a RouteMPLSService bound to the supplied backend.
func NewRouteMPLSService(backend Backend, options ...RouteMPLSServiceOption) *RouteMPLSService {
	opts := newRouteMPLSServiceOptions()
	for _, o := range options {
		o(opts)
	}

	return &RouteMPLSService{
		core: crud.NewCore(backend),
		log:  opts.Log,
	}
}

// ListConfigs returns the names of all route-mpls module configurations
// currently known to the service.
func (m *RouteMPLSService) ListConfigs(
	ctx context.Context,
	request *routemplspb.ListConfigsRequest,
) (*routemplspb.ListConfigsResponse, error) {
	return &routemplspb.ListConfigsResponse{Configs: m.core.List()}, nil
}

// ShowConfig returns the rules currently stored for the requested configuration.
func (m *RouteMPLSService) ShowConfig(
	ctx context.Context,
	req *routemplspb.ShowConfigRequest,
) (*routemplspb.ShowConfigResponse, error) {
	name := req.GetName()
	config, ok := m.core.Get(name)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	rules := make([]*routemplspb.Rule, 0)
	for _, prefixes := range config.Prefixes {
		for prefix, nexthops := range prefixes {
			network, err := commonpb.NewIPPrefixFromPrefix(prefix)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to encode prefix %q: %v", prefix, err)
			}
			for _, nexthop := range nexthops.NextHops {
				rules = append(rules, &routemplspb.Rule{
					Prefix: network,
					Nexthop: &routemplspb.NextHop{
						Label:         nexthop.MPLSLabel,
						SourceIp:      commonpb.NewIPAddressFromAddr(nexthop.Source),
						DestinationIp: commonpb.NewIPAddressFromAddr(nexthop.Destination),
						Weight:        nexthop.Weight,
						Counter:       nexthop.Counter,
					},
				})
			}
		}
	}

	return &routemplspb.ShowConfigResponse{
		Name:  name,
		Rules: rules,
	}, nil
}

// DeleteConfig removes a route-mpls module configuration from the service and
// the dataplane.
func (m *RouteMPLSService) DeleteConfig(
	ctx context.Context,
	req *routemplspb.DeleteConfigRequest,
) (*routemplspb.DeleteConfigResponse, error) {
	name := req.GetName()
	if err := m.core.Delete(name); err != nil {
		return nil, crud.DeleteError(name, err)
	}

	return &routemplspb.DeleteConfigResponse{}, nil
}

// CreateConfig creates a new route-mpls module configuration and publishes it
// to the dataplane.
func (m *RouteMPLSService) CreateConfig(
	ctx context.Context,
	req *routemplspb.CreateConfigRequest,
) (*routemplspb.CreateConfigResponse, error) {
	name := req.Name
	prefixes := maptrie.NewMapTrie[netip.Prefix, netip.Addr, NextHopList](0)

	for _, rule := range req.Rules {
		prefix, err := rule.GetPrefix().ToPrefix()
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "failed to parse prefix: %v", err)
		}

		nextHop, err := makeNextHop(rule.Nexthop)
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "failed to parse nexthop: %v", err)
		}

		prefixes.InsertOrUpdate(
			prefix,
			func() NextHopList {
				return NextHopList{
					NextHops: append(make([]NextHop, 0, 1), nextHop),
				}
			},
			func(list NextHopList) NextHopList {
				list.Insert(nextHop)
				return list
			},
		)
	}

	config := &routeMPLSConfig{
		Prefixes: prefixes,
	}

	if err := m.core.Replace(name, config); err != nil {
		return nil, crud.PublishError(name, err, routemplsshm.ErrInvalidRule, classify.ErrInvalidRule)
	}

	return &routemplspb.CreateConfigResponse{}, nil
}

// UpdateConfig applies incremental prefix updates or withdrawals to an
// existing route-mpls module configuration.
//
// A config this process does not hold reports NotFound, so a client sends
// the whole rule set with CreateConfig first: after a control-plane
// restart the dataplane may still run a full table this process never
// saw, which a set of changes alone would replace.
func (m *RouteMPLSService) UpdateConfig(
	ctx context.Context,
	req *routemplspb.UpdateConfigRequest,
) (*routemplspb.UpdateConfigResponse, error) {
	name := req.Name
	err := m.core.Mutate(name, func(current *routeMPLSConfig, ok bool) (*routeMPLSConfig, error) {
		if !ok {
			return nil, status.Errorf(codes.NotFound,
				"config %q not found; create it first", name,
			)
		}

		// Every mutation below copies the nexthop list it touches, since
		// the trie clone shares the lists with the published config.
		//
		// Readers see the published config without a lock, and a failed
		// publish keeps it live, so an in-place change would both race
		// with them and corrupt what stays published.
		config := &routeMPLSConfig{Prefixes: current.Prefixes.Clone()}

		for _, update := range req.Updates {
			if u := update.GetUpdate(); u != nil {
				prefix, err := u.GetPrefix().ToPrefix()
				if err != nil {
					return nil, status.Errorf(codes.InvalidArgument, "failed to parse prefix: %v", err)
				}

				nextHop, err := makeNextHop(u.Nexthop)
				if err != nil {
					return nil, status.Errorf(codes.InvalidArgument, "failed to parse nexthop: %v", err)
				}

				config.Prefixes.InsertOrUpdate(
					prefix,
					func() NextHopList {
						return NextHopList{
							NextHops: append(make([]NextHop, 0, 1), nextHop),
						}
					},
					func(list NextHopList) NextHopList {
						list.NextHops = slices.Clone(list.NextHops)
						list.Insert(nextHop)
						return list
					},
				)
			}

			if w := update.GetWithdraw(); w != nil {
				prefix, err := w.GetPrefix().ToPrefix()
				if err != nil {
					return nil, status.Errorf(codes.InvalidArgument, "failed to parse prefix: %v", err)
				}

				nextHop, err := makeWithdrawNextHop(w.Nexthop)
				if err != nil {
					return nil, status.Errorf(codes.InvalidArgument, "failed to parse nexthop: %v", err)
				}

				config.Prefixes.UpdateOrDelete(
					prefix,
					func(list NextHopList) (NextHopList, bool) {
						list.NextHops = slices.Clone(list.NextHops)
						list.Remove(nextHop)
						return list, len(list.NextHops) == 0
					},
				)
			}
		}

		return config, nil
	})
	if err != nil {
		return nil, crud.PublishError(name, err, routemplsshm.ErrInvalidRule, classify.ErrInvalidRule)
	}

	return &routemplspb.UpdateConfigResponse{}, nil
}

func makeNextHop(nexthop *routemplspb.NextHop) (NextHop, error) {
	src, err := nexthop.GetSourceIp().ToAddr()
	if err != nil {
		return NextHop{}, fmt.Errorf("invalid source_ip (bytes=%x): %w", nexthop.GetSourceIp().GetAddr(), err)
	}
	dst, err := nexthop.GetDestinationIp().ToAddr()
	if err != nil {
		return NextHop{}, fmt.Errorf("invalid destination_ip (bytes=%x): %w", nexthop.GetDestinationIp().GetAddr(), err)
	}
	// The tunnel's outer header takes the destination's family, which the
	// source must share.
	if src.BitLen() != dst.BitLen() {
		return NextHop{}, fmt.Errorf("source_ip %s and destination_ip %s belong to different address families", src, dst)
	}

	return NextHop{
		Source:      src,
		Destination: dst,
		MPLSLabel:   nexthop.Label,
		Weight:      nexthop.Weight,
		Counter:     nexthop.Counter,
	}, nil
}

// makeWithdrawNextHop parses only the destination and label, the sole
// fields a withdraw is matched by. Other nexthop fields are ignored.
func makeWithdrawNextHop(nexthop *routemplspb.NextHop) (NextHop, error) {
	destination, err := nexthop.GetDestinationIp().ToAddr()
	if err != nil {
		return NextHop{}, fmt.Errorf("invalid destination_ip (bytes=%x): %w", nexthop.GetDestinationIp().GetAddr(), err)
	}

	return NextHop{
		Destination: destination,
		MPLSLabel:   nexthop.GetLabel(),
	}, nil
}
