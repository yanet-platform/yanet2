package operator

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"go.uber.org/zap"
	"google.golang.org/grpc"

	"github.com/yanet-platform/xnetip"
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	ynpb "github.com/yanet-platform/yanet2/controlplane/ynpb/v1"
	"github.com/yanet-platform/yanet2/modules/route/controlplane/routepb/v1"
	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
	"github.com/yanet-platform/yanet2/operators/route/neigh"
)

// GatewayActuator applies route-operator state to a single Gateway via
// the route module's UpdateFIB unary RPC.
type GatewayActuator struct {
	name             string
	conn             *grpc.ClientConn
	routes           routepb.RouteServiceClient
	function         *ynpb.Function
	functionActuator *operator.FunctionActuator
	devices          neigh.DeviceScope
	module           string
	staticRoutes     map[netip.Prefix]map[neigh.Key]struct{}
	expectBird       bool
	applyMu          sync.Mutex
	publishedBird    map[string]birdPublication
	onFIBBuilt       func(module string, stats FIBBuildStats)
	log              *zap.Logger
}

type birdPublication struct {
	Removals      uint64
	Paths         []birdPath
	PendingStatic map[netip.Prefix]struct{}
}

// NewGatewayActuator dials the Gateway endpoint and returns a
// ready-to-use actuator.
func NewGatewayActuator(
	cfg operator.GatewayConfig,
	options ...GatewayActuatorOption,
) (*GatewayActuator, error) {
	opts := newGatewayActuatorOptions()
	for _, o := range options {
		o(opts)
	}

	if opts.Function.Name.Unwrap() == "" {
		return nil, fmt.Errorf("gateway actuator: function is required")
	}
	staticRoutes := map[netip.Prefix]map[neigh.Key]struct{}{}
	for _, route := range opts.StaticRoutes {
		prefix, err := netip.ParsePrefix(route.Prefix)
		if err != nil {
			return nil, fmt.Errorf("failed to parse static route prefix %q: %w", route.Prefix, err)
		}
		nexthop, err := netip.ParseAddr(route.NexthopAddr)
		if err != nil {
			return nil, fmt.Errorf("failed to parse static route nexthop %q: %w", route.NexthopAddr, err)
		}
		prefix = prefix.Masked()
		if staticRoutes[prefix] == nil {
			staticRoutes[prefix] = map[neigh.Key]struct{}{}
		}
		staticRoutes[prefix][neigh.Key{Addr: nexthop.Unmap(), Ifindex: route.Ifindex}] = struct{}{}
	}

	log := opts.Log.With(zap.String("gateway", cfg.Name))
	conn, err := operator.DialGatewayWith(cfg, opts.DialOptions, xgrpc.WithCertificateStoreLog(log))
	if err != nil {
		return nil, err
	}

	fn := opts.Function
	function := &ynpb.Function{
		Id: &commonpb.FunctionId{Name: fn.Name.Unwrap()},
		Chains: []*ynpb.FunctionChain{{
			Chain: &ynpb.Chain{
				Name: fn.Chain.Unwrap(),
				Modules: []*commonpb.ModuleId{{
					Type: "route",
					Name: fn.Module.Unwrap(),
				}},
			},
			Weight: fn.Weight,
		}},
	}

	actuatorOptions := []operator.FunctionActuatorOption{operator.WithFunctionLog(log)}
	if fn.IgnorePdump {
		actuatorOptions = append(actuatorOptions, operator.WithIgnorePDump())
	}

	return &GatewayActuator{
		name:             cfg.Name,
		conn:             conn,
		routes:           routepb.NewRouteServiceClient(conn),
		function:         function,
		functionActuator: operator.NewFunctionActuator(ynpb.NewFunctionServiceClient(conn), actuatorOptions...),
		devices:          neigh.NewDeviceScope(opts.Devices),
		module:           fn.Module.Unwrap(),
		staticRoutes:     staticRoutes,
		expectBird:       opts.ExpectBird,
		publishedBird:    map[string]birdPublication{},
		onFIBBuilt:       opts.OnFIBBuilt,
		log:              log.With(zap.String("function", fn.Name.Unwrap())),
	}, nil
}

// Close releases the underlying gRPC connection.
func (m *GatewayActuator) Close() error {
	return m.conn.Close()
}

// Apply validates every local forwarding candidate before publishing any
// forwarding table or the operator's network function.
//
// An actual withdrawal or expiry can retire previously published BIRD paths
// even when no alternative remains. Missing input alone cannot clear a table.
// Rejections include missing configured static prefixes for diagnosis.
// After preflight succeeds, every table and the function are attempted despite
// RPC failures. Configured static-path resolution gates success after
// publication.
func (m *GatewayActuator) Apply(ctx context.Context, snapshot RouteSnapshot) error {
	m.applyMu.Lock()
	defer m.applyMu.Unlock()
	var err error
	if snapshot.Neighbours.Len() == 0 {
		err = errors.Join(err, fmt.Errorf("gateway %q module %q has an empty merged neighbour view", m.name, m.module))
	}
	if len(snapshot.RIBs) == 0 {
		err = errors.Join(err, fmt.Errorf("gateway %q module %q has no RIBs", m.name, m.module))
	}

	type candidate struct {
		FIB      FIB
		Withdraw bool
	}
	candidates := make([]candidate, 0, len(snapshot.RIBs))
	for _, name := range slices.Sorted(maps.Keys(snapshot.RIBs)) {
		if name == "" {
			err = errors.Join(err, fmt.Errorf("gateway %q FIB is missing module config name", m.name))
			continue
		}

		fib, stats := BuildFIB(snapshot.RIBs[name], snapshot.Neighbours, m.devices)
		fib.Name = name
		m.onFIBBuilt(name, stats)
		withdraw := len(fib.BirdPaths) == 0 && m.lostBirdPaths(fib, snapshot)
		protected := len(m.publishedBird[name].Paths) != 0
		var rejection error
		switch {
		case stats.TotalRoutes == 0:
			rejection = fmt.Errorf("gateway %q module %q has no route records", m.name, name)
		case len(fib.Entries) == 0:
			rejection = fmt.Errorf(
				"gateway %q module %q has an empty local FIB: %d routes, %d unresolved nexthops, %d device-excluded routes, %d ambiguous nexthops",
				m.name, name, stats.TotalRoutes, stats.NeighbourNotFound, stats.DeviceExcludedRoutes, stats.NeighbourAmbiguous,
			)
		case m.expectBird && stats.BirdRoutes == 0:
			rejection = fmt.Errorf("gateway %q module %q has no BIRD route records", m.name, name)
		case stats.LocalBirdRoutes == 0 && (m.expectBird || protected && !withdraw):
			rejection = fmt.Errorf(
				"gateway %q module %q has no local BIRD forwarding: %d BIRD route records",
				m.name, name, stats.BirdRoutes,
			)
		}
		if rejection != nil {
			err = errors.Join(err, rejection)
		}
		candidates = append(candidates, candidate{
			FIB:      fib,
			Withdraw: withdraw,
		})
	}

	// A rejected update can only retire stale paths. Each failed withdrawal
	// stays retryable even if a sibling module has already been cleared.
	rejected := err != nil
	for _, current := range candidates {
		if rejected && !current.Withdraw {
			continue
		}
		fib := current.FIB
		if e := m.pushFIB(ctx, fib); e != nil {
			err = errors.Join(err, fmt.Errorf("failed to push FIB to gateway %q: %w", m.name, e))
			continue
		}
		if len(fib.BirdPaths) != 0 {
			m.publishedBird[fib.Name] = birdPublication{Removals: snapshot.BirdRemovals[fib.Name], Paths: fib.BirdPaths}
			continue
		}
		previous, tracked := m.publishedBird[fib.Name]
		if !tracked {
			continue
		}
		if previous.PendingStatic != nil {
			maps.DeleteFunc(fib.PendingStatic, func(prefix netip.Prefix, _ struct{}) bool {
				_, pending := previous.PendingStatic[prefix]
				return !pending
			})
		}
		if len(fib.PendingStatic) == 0 {
			delete(m.publishedBird, fib.Name)
		} else {
			m.publishedBird[fib.Name] = birdPublication{PendingStatic: fib.PendingStatic}
		}
	}

	if !rejected {
		err = errors.Join(err, m.applyFunction(ctx))
	}
	return errors.Join(err, m.validateStaticRoutes(snapshot))
}

// An unrelated withdrawal must not turn a neighbour outage into a flush.
// A reannouncement retains its identity even when its new next hop is down.
func (m *GatewayActuator) lostBirdPaths(fib FIB, snapshot RouteSnapshot) bool {
	previous, ok := m.publishedBird[fib.Name]
	if !ok {
		return false
	}
	if previous.PendingStatic != nil {
		for _, prefix := range fib.ResolvedStatic {
			if _, pending := previous.PendingStatic[prefix]; pending {
				return true
			}
		}
		return false
	}
	if snapshot.BirdRemovals[fib.Name] <= previous.Removals {
		return false
	}
	published := make(map[birdPath]struct{}, len(previous.Paths))
	for _, path := range previous.Paths {
		published[path] = struct{}{}
	}
	for _, prefixes := range snapshot.RIBs[fib.Name] {
		for prefix, list := range prefixes {
			for _, route := range list.Routes {
				if route.SourceID != rib.RouteSourceBird {
					continue
				}
				path := birdPath{prefix, route.Peer, route.GlobalID}
				if _, confirmed := published[path]; confirmed {
					return false
				}
			}
		}
	}
	return true
}

// validateStaticRoutes keeps configured requirements independent of runtime
// deletion and accepts only configured static paths in the gateway's local view.
func (m *GatewayActuator) validateStaticRoutes(snapshot RouteSnapshot) error {
	if len(m.staticRoutes) == 0 {
		return nil
	}

	dump := snapshot.RIBs[m.module]
	resolver := neigh.NewResolver(snapshot.Neighbours)
	var missing []string
	for prefix, nexthops := range m.staticRoutes {
		resolved := false
		for _, route := range dump[prefix.Bits()][prefix].Routes {
			if route.SourceID != rib.RouteSourceStatic {
				continue
			}
			nexthop := route.NextHop.Unmap()
			if _, ok := nexthops[neigh.Key{Addr: nexthop, Ifindex: route.Ifindex}]; !ok {
				continue
			}
			if entry, ok, _ := resolver.Resolve(nexthop, route.Ifindex); ok && m.devices.Allows(entry.HardwareRoute.Device) {
				resolved = true
				break
			}
		}
		if !resolved {
			missing = append(missing, prefix.String())
		}
	}
	if len(missing) == 0 {
		return nil
	}
	slices.Sort(missing)
	return fmt.Errorf("gateway %q module %q has unresolved configured static prefixes: %s",
		m.name, m.module, strings.Join(missing, ", "),
	)
}

// applyFunction publishes the operator's single network-function definition to
// the gateway.
func (m *GatewayActuator) applyFunction(ctx context.Context) error {
	if err := m.functionActuator.Apply(ctx, m.function); err != nil {
		return fmt.Errorf("failed to update function on gateway %q: %w", m.name, err)
	}

	return nil
}

// pushFIB applies fib to the gateway via the UpdateFIB unary RPC.
func (m *GatewayActuator) pushFIB(ctx context.Context, fib FIB) error {
	entries := make([]*routepb.FIBEntry, len(fib.Entries))
	for idx, entry := range fib.Entries {
		e, err := fibEntryToProto(entry)
		if err != nil {
			return fmt.Errorf("failed to convert FIB entry for prefix %q: %w", entry.Prefix, err)
		}
		entries[idx] = e
	}

	req := &routepb.UpdateFIBRequest{
		ModuleName: fib.Name,
		Entries:    entries,
	}

	if _, err := m.routes.UpdateFIB(ctx, req); err != nil {
		return fmt.Errorf("failed to call UpdateFIB: %w", err)
	}

	m.log.Debug("pushed FIB to gateway", zap.String("name", fib.Name))
	return nil
}

// fibEntryToProto converts an internal FIBEntry to the wire range format.
func fibEntryToProto(entry FIBEntry) (*routepb.FIBEntry, error) {
	network, ok := xnetip.NetworkFromPrefix(entry.Prefix)
	if !ok {
		return nil, fmt.Errorf("invalid prefix %q", entry.Prefix)
	}

	nexthops := make([]*routepb.FIBNexthop, len(entry.Nexthops))
	for idx, nh := range entry.Nexthops {
		nexthops[idx] = &routepb.FIBNexthop{
			SrcMac: commonpb.NewMACAddressEUI48(nh.SourceMAC),
			DstMac: commonpb.NewMACAddressEUI48(nh.DestinationMAC),
			Device: nh.Device,
		}
	}

	ipRange, err := commonpb.NewIPRange(entry.Prefix.Addr(), network.LastAddr())
	if err != nil {
		return nil, err
	}

	return &routepb.FIBEntry{
		Range:    ipRange,
		Nexthops: nexthops,
	}, nil
}
