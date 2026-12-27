package route_mpls

import (
	"context"
	"math/bits"
	"net/netip"

	flatbuffers "github.com/google/flatbuffers/go"
	"go.uber.org/zap"

	"github.com/yanet-platform/xnetip"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	commonfb "github.com/yanet-platform/yanet2/common/commonfb/v1"
	"github.com/yanet-platform/yanet2/common/go/filter"
	"github.com/yanet-platform/yanet2/common/go/maptrie"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/classify"
	routemplsfb "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane/routemplsfb/v1"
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
	routemplsfb.UnimplementedRouteMPLSServiceServer

	core *crud.Core[*routeMPLSConfig]

	log *zap.Logger
}

type nextHopList []routemplsshm.Nexthop

// Insert retains a replacement's ECMP position even when its weight changes.
func (m nextHopList) Insert(nextHop routemplsshm.Nexthop) nextHopList {
	for idx, known := range m {
		if known.MPLSLabel == nextHop.MPLSLabel && known.Destination == nextHop.Destination {
			m[idx] = nextHop
			return m
		}
	}
	return append(m, nextHop)
}

// routeMPLSConfig is the published payload: the prefix trie of the
// module's forwarding state.
type routeMPLSConfig struct {
	Prefixes maptrie.MapTrie[netip.Prefix, netip.Addr, nextHopList]
	// Count ECMP paths by prefix family for filtered reads.
	Paths4, Paths6 int
}

// BuildRules iterates the maptrie from longest to shortest prefix and
// assembles the rules, appending default rules without a tunnel for both
// IPv4 and IPv6 at the end.
func (m *routeMPLSConfig) BuildRules() []routemplsshm.Rule {
	rules := make([]routemplsshm.Rule, 0, m.Prefixes.Len()+2)
	storage := make([]routemplsshm.Nexthop, 0, m.Paths4+m.Paths6)

	for prefixLen := len(m.Prefixes) - 1; prefixLen >= 0; prefixLen-- {
		for prefix, paths := range m.Prefixes[prefixLen] {
			// Reads report the original weights even when the selection
			// map needs smaller values.
			start := len(storage)
			storage = append(storage, paths...)
			nexthops := storage[start:len(storage):len(storage)]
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

func (m *RouteMPLSService) ListConfigs(
	ctx context.Context,
	request *routemplsfb.ListConfigsRequest,
) (*xgrpc.FlatBuffer[routemplsfb.ListConfigsResponse], error) {
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&routemplsfb.ListConfigsResponseT{Configs: m.core.List()}).Pack(builder))
	return xgrpc.TakeFlatBuffer[routemplsfb.ListConfigsResponse](builder), nil
}

func (m *RouteMPLSService) ShowConfig(
	ctx context.Context,
	request *routemplsfb.ShowConfigRequest,
) (*xgrpc.FlatBuffer[routemplsfb.ShowConfigResponse], error) {
	name := string(request.Name())
	config, ok := m.core.Get(name)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	ipv4Only, ipv6Only := request.Ipv4Only(), request.Ipv6Only()
	count := config.Paths4 + config.Paths6
	if ipv4Only {
		count = config.Paths4
	} else if ipv6Only {
		count = config.Paths6
	}
	builder := routemplsfb.NewRulesBuilder(count)
	offsets := make([]flatbuffers.UOffsetT, 0, count)
	for _, prefixes := range config.Prefixes {
		for prefix, paths := range prefixes {
			if ipv4Only && !prefix.Addr().Is4() || ipv6Only && !prefix.Addr().Is6() {
				continue
			}
			network, err := commonfb.PutIPPrefix(builder, prefix)
			if err != nil {
				return nil, status.Errorf(codes.Internal, "failed to encode prefix %q: %v", prefix, err)
			}
			for _, path := range paths {
				source := commonfb.PutIPAddress(builder, path.Source)
				offsets = append(offsets, routemplsfb.PutTunnelRule(
					builder, network, source, path.Destination, path.MPLSLabel, path.Weight, path.Counter,
				))
			}
		}
	}
	target := builder.CreateString(name)
	rules := builder.CreateVectorOfTables(offsets)
	routemplsfb.ShowConfigResponseStart(builder)
	routemplsfb.ShowConfigResponseAddName(builder, target)
	routemplsfb.ShowConfigResponseAddRules(builder, rules)
	builder.Finish(routemplsfb.ShowConfigResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[routemplsfb.ShowConfigResponse](builder), nil
}

func (m *RouteMPLSService) DeleteConfig(
	ctx context.Context,
	request *routemplsfb.DeleteConfigRequest,
) (*xgrpc.FlatBuffer[routemplsfb.DeleteConfigResponse], error) {
	name := string(request.Name())
	if err := m.core.Delete(name); err != nil {
		return nil, crud.DeleteError(name, err)
	}
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&routemplsfb.DeleteConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[routemplsfb.DeleteConfigResponse](builder), nil
}

func (m *RouteMPLSService) CreateConfig(
	ctx context.Context,
	request *routemplsfb.CreateConfigRequest,
) (*xgrpc.FlatBuffer[routemplsfb.CreateConfigResponse], error) {
	name := string(request.Name())
	config := &routeMPLSConfig{Prefixes: maptrie.NewMapTrie[netip.Prefix, netip.Addr, nextHopList](0)}
	var rule routemplsfb.Rule
	var network commonfb.IPPrefix
	var nexthop routemplsfb.NextHop
	for idx := range request.RulesLength() {
		request.Rules(&rule, idx)
		prefix, err := rule.Prefix(&network).ToPrefix()
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "rules[%d]: prefix: %v", idx, err)
		}
		rule.Nexthop(&nexthop)
		source, destination, err := nexthop.TunnelEndpoints()
		if err != nil {
			return nil, status.Errorf(codes.InvalidArgument, "rules[%d]: nexthop: %v", idx, err)
		}
		path := routemplsshm.Nexthop{
			Kind: routemplsshm.KindTun, Source: source, Destination: destination,
			MPLSLabel: nexthop.Label(), Weight: nexthop.Weight(), Counter: string(nexthop.Counter()),
		}
		added := 1
		config.Prefixes.InsertOrUpdate(
			prefix,
			func() nextHopList { return nextHopList{path} },
			func(paths nextHopList) nextHopList {
				updated := paths.Insert(path)
				added = len(updated) - len(paths)
				return updated
			},
		)
		if prefix.Addr().Is4() {
			config.Paths4 += added
		} else {
			config.Paths6 += added
		}
	}

	if err := m.core.Replace(name, config); err != nil {
		return nil, crud.PublishError(name, err, routemplsshm.ErrInvalidRule, classify.ErrInvalidRule)
	}
	builder := flatbuffers.NewBuilder(0)
	builder.Finish((&routemplsfb.CreateConfigResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[routemplsfb.CreateConfigResponse](builder), nil
}
