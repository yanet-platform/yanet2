package operator

import (
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"

	"go.uber.org/zap/zapcore"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"github.com/yanet-platform/yanet2/common/go/debugserver"
	"github.com/yanet-platform/yanet2/common/go/logging"
	"github.com/yanet-platform/yanet2/common/go/operator"
	"github.com/yanet-platform/yanet2/common/go/xcfg"
	"github.com/yanet-platform/yanet2/operators/route/internal/rib"
)

const (
	// defaultRateThreshold is the default RIB update rate (updates/sec) below
	// which the operator considers bulk loading complete.
	defaultRateThreshold = 50.0

	// defaultStabilityWindow is how long the rate must stay below
	// defaultRateThreshold before the RIB scope is marked ready.
	defaultStabilityWindow = 5 * time.Second

	// defaultSampleInterval is the period between rate samples taken by the
	// RIB readiness helper.
	defaultSampleInterval = 1 * time.Second

	// defaultReconnectGrace is the default time after a BIRD session ends
	// before the bird-session reason flips from RECONNECTING to DOWN.
	defaultReconnectGrace = 15 * time.Second
)

const (
	DefaultRIBTTL = 5 * time.Minute
)

// Config is the top-level YAML configuration for yanet-route-operator.
type Config struct {
	Logging   logging.Config            `yaml:"logging"`
	Debug     debugserver.Config        `yaml:"debug"`
	Server    operator.GRPCServerConfig `yaml:"server"`
	Gateways  []operator.GatewayConfig  `yaml:"gateways"`
	Register  operator.RegisterConfig   `yaml:"register"`
	Reconcile operator.ReconcileConfig  `yaml:"reconcile"`
	Static    StaticConfig              `yaml:"static"`
	// Function is the gateway-side network function maintained after forwarding
	// preflight succeeds.
	Function       FunctionConfig       `yaml:"function"`
	LinkMap        map[string]string    `yaml:"link_map"`
	RIBTTL         time.Duration        `yaml:"rib_ttl"`
	NetlinkMonitor NetlinkMonitorConfig `yaml:"netlink_monitor"`
	Readiness      ReadinessConfig      `yaml:"readiness"`
	// GatewayDevices maps each gateway name to the egress device names its
	// dataplane instance owns.
	//
	// A gateway absent from the map or mapped to an empty list owns every
	// device and receives the full FIB unfiltered.
	GatewayDevices map[string][]string `yaml:"gateway_devices"`
	// MPLS configures the tunnels of the VPN routes FeedRIB receives.
	MPLS MPLSConfig `yaml:"mpls"`
}

// MPLSConfig holds the tunnel sources of the published MPLS tables. Set
// both or neither: without them no table is published.
type MPLSConfig struct {
	// SourceV4 is the source address of tunnels to an IPv4 nexthop.
	SourceV4 netip.Addr `yaml:"source_v4"`
	// SourceV6 is the source address of tunnels to an IPv6 nexthop.
	SourceV6 netip.Addr `yaml:"source_v6"`
	// WeightCommunity carries the tunnel weight, 1 when unset.
	WeightCommunity MPLSWeightCommunityConfig `yaml:"weight_community"`
}

// MPLSWeightCommunityConfig selects the large community asn:function:weight.
type MPLSWeightCommunityConfig struct {
	ASN      uint32 `yaml:"asn"`
	Function uint32 `yaml:"function"`
}

// Community returns the large community the config selects.
func (m *MPLSWeightCommunityConfig) Community() rib.WeightCommunity {
	return rib.WeightCommunity{
		GlobalAdministrator: m.ASN,
		LocalDataPart1:      m.Function,
	}
}

// Enabled reports whether the operator publishes MPLS tables.
func (m *MPLSConfig) Enabled() bool {
	return m.SourceV4.IsValid() || m.SourceV6.IsValid()
}

// Validate requires both sources, each of its own family, once either is
// set.
func (m *MPLSConfig) Validate() error {
	if !m.Enabled() {
		return nil
	}
	if !m.SourceV4.Is4() {
		return fmt.Errorf("source_v4 %q is not an IPv4 address", m.SourceV4)
	}
	if !m.SourceV6.Is6() || m.SourceV6.Is4In6() {
		return fmt.Errorf("source_v6 %q is not a pure IPv6 address", m.SourceV6)
	}
	if m.WeightCommunity.ASN == 0 && m.WeightCommunity.Function != 0 {
		return errors.New("weight_community: function is set without an asn")
	}
	return nil
}

// ReadinessConfig controls readiness and BIRD forwarding requirements.
type ReadinessConfig struct {
	// ExpectBird requires BIRD connectivity for RIB readiness and local BIRD
	// forwarding in every present module before FIB or function publication.
	//
	// Static routes cannot satisfy the BIRD forwarding requirement, but static
	// neighbours may resolve BIRD nexthops. When false, static-only forwarding
	// is allowed; general empty-input and empty-FIB guards still apply, and RIB
	// readiness depends on route presence alone.
	ExpectBird bool `yaml:"expect_bird"`

	// RateThreshold is the maximum RIB-update rate (updates per second) still
	// considered settled.
	//
	// The rate must stay below this value continuously for StabilityWindow before
	// the bulk-load gate clears. Tune upward in deployments with high
	// steady-state BGP churn.
	RateThreshold float64 `yaml:"rate_threshold"`

	// StabilityWindow is the continuous duration the update rate must remain
	// below RateThreshold before the bulk-load gate is considered cleared.
	StabilityWindow time.Duration `yaml:"stability_window"`

	// SampleInterval is the period at which the rate helper samples the
	// RIB update counter.
	SampleInterval time.Duration `yaml:"sample_interval"`

	// ReconnectGrace is a diagnostics-only duration.
	//
	// After a BIRD session ends, the bird-session scope reason flips from
	// RECONNECTING to DOWN once this grace period elapses without a new
	// session. It never changes the State (bird-session never reaches
	// NOT_READY) and has no correctness coupling with RIBTTL.
	ReconnectGrace time.Duration `yaml:"reconnect_grace"`
}

func (m *Config) Default() {
	*m = *DefaultConfig()
}

// LoggingConfig exposes the embedded logging configuration to the
// generic operator CLI helper.
func (m *Config) LoggingConfig() *logging.Config {
	return &m.Logging
}

// DebugConfig exposes the debug server configuration to the common
// command lifecycle.
func (m *Config) DebugConfig() *debugserver.Config {
	return &m.Debug
}

func (m *Config) Validate() error {
	if len(m.Gateways) == 0 {
		return errors.New("at least one gateway must be configured")
	}
	for key, device := range m.LinkMap {
		if err := commonpb.ValidateDeviceName(fmt.Sprintf("link_map[%q]", key), device); err != nil {
			return err
		}
	}

	return nil
}

// DefaultConfig returns a Config populated with sensible defaults.
func DefaultConfig() *Config {
	return &Config{
		Logging: logging.Config{
			Level: zapcore.InfoLevel,
		},
		Server: operator.GRPCServerConfig{
			Endpoint: xcfg.MustNonEmptyString("[::1]:0"),
		},
		Reconcile: operator.ReconcileConfig{
			Interval:       xcfg.MustNonZero(operator.DefaultReconcileInterval),
			InitialBackoff: xcfg.MustNonZero(operator.DefaultReconcileInitialBackoff),
			MaxBackoff:     xcfg.MustNonZero(operator.DefaultReconcileMaxBackoff),
		},
		Register: operator.RegisterConfig{
			Interval: xcfg.MustNonZero(operator.DefaultRegisterInterval),
		},
		Function: FunctionConfig{
			Name:   xcfg.MustNonEmptyString("fn:route"),
			Chain:  xcfg.MustNonEmptyString("default"),
			Weight: 1,
			Module: xcfg.MustNonEmptyString("route0"),
		},
		RIBTTL:         DefaultRIBTTL,
		LinkMap:        map[string]string{},
		GatewayDevices: map[string][]string{},
		NetlinkMonitor: NetlinkMonitorConfig{
			TableName:       "kernel",
			DefaultPriority: 100,
		},
		Readiness: ReadinessConfig{
			ExpectBird:      true,
			RateThreshold:   defaultRateThreshold,
			StabilityWindow: defaultStabilityWindow,
			SampleInterval:  defaultSampleInterval,
			ReconnectGrace:  defaultReconnectGrace,
		},
	}
}

// FunctionConfig describes the single gateway-side function definition
// this operator publishes.
//
// The architectural invariant is "one operator manages exactly one network
// function with one chain and one module".
//
// TODO: ^^^ - this is not true anymore :(
type FunctionConfig struct {
	// Name is the function identifier (e.g. "fn:route").
	Name xcfg.NonEmptyString `yaml:"name"`
	// Chain is the chain name (e.g. "default").
	Chain xcfg.NonEmptyString `yaml:"chain"`
	// Weight is the chain weight inside the function.
	Weight uint64 `yaml:"weight"`
	// Module is the route module config name this function targets
	// (e.g. "route0").
	Module xcfg.NonEmptyString `yaml:"module"`
	// IgnorePdump skips function updates when the existing "default" chain
	// already matches Modules once every pdump:* module is filtered out.
	IgnorePdump bool `yaml:"ignore_pdump"`
}

// StaticConfig holds static RIB and neighbour seed data applied at
// startup before the operator begins serving requests.
type StaticConfig struct {
	Routes     []StaticRouteConfig     `yaml:"routes"`
	Neighbours []StaticNeighbourConfig `yaml:"neighbours"`
}

// Resolve each zone once so seeding and all gateway checks agree on scope.
func resolveStaticZones(static StaticConfig) (StaticConfig, error) {
	indices := map[string]uint32{}
	resolve := func(raw *string, index *uint32) error {
		if !strings.Contains(*raw, "%") {
			return nil
		}
		address, err := netip.ParseAddr(*raw)
		if err != nil {
			return err
		}
		zone := address.Zone()
		ifindex, ok := indices[zone]
		if !ok {
			if numeric, err := strconv.ParseUint(zone, 10, 32); err == nil {
				ifindex = uint32(numeric)
			} else {
				link, err := net.InterfaceByName(zone)
				if err != nil {
					return fmt.Errorf("resolve zone of %q: %w", *raw, err)
				}
				ifindex = uint32(link.Index)
			}
			indices[zone] = ifindex
		}
		if ifindex == 0 || (*index != 0 && *index != ifindex) {
			return fmt.Errorf("invalid scope for %q: zone index %d, configured ifindex %d", *raw, ifindex, *index)
		}
		*raw, *index = address.WithZone("").String(), ifindex
		return nil
	}
	static.Routes = slices.Clone(static.Routes)
	for idx := range static.Routes {
		route := &static.Routes[idx]
		if err := resolve(&route.NexthopAddr, &route.Ifindex); err != nil {
			return StaticConfig{}, fmt.Errorf("static route %s: %w", route.Prefix, err)
		}
	}
	static.Neighbours = slices.Clone(static.Neighbours)
	for idx := range static.Neighbours {
		entry := &static.Neighbours[idx]
		if err := resolve(&entry.NextHop, &entry.Ifindex); err != nil {
			return StaticConfig{}, fmt.Errorf("static neighbour: %w", err)
		}
	}
	return static, nil
}

// StaticRouteConfig describes a static path seeded into the managed module.
//
// Paths with the same canonical exact prefix are alternatives. FIB readiness
// requires one configured static path per prefix to remain in the RIB and
// resolve through a neighbour on the gateway's allowed devices. Deleting a
// seeded path at runtime does not remove that requirement.
type StaticRouteConfig struct {
	// Prefix is the destination prefix in CIDR notation.
	Prefix string `yaml:"prefix"`
	// NexthopAddr is the next-hop IP address.
	NexthopAddr string `yaml:"nexthop_addr"`
	Ifindex     uint32 `yaml:"ifindex"`
}

// StaticNeighbourConfig describes a single static neighbour entry to
// seed.
type StaticNeighbourConfig struct {
	Ifindex uint32 `yaml:"ifindex"`
	// Table is the destination neighbour table name.
	Table string `yaml:"table"`
	// NextHop is the next-hop IP address.
	NextHop string `yaml:"next_hop"`
	// LinkAddr is the destination MAC address.
	LinkAddr string `yaml:"link_addr"`
	// HardwareAddr is the local interface MAC address.
	HardwareAddr string `yaml:"hardware_addr"`
	// Device is the egress interface name.
	Device string `yaml:"device"`
	// Priority overrides the table default priority when non-zero.
	Priority uint32 `yaml:"priority"`
}

func (m *StaticNeighbourConfig) Validate() error {
	return commonpb.ValidateDeviceName("device", m.Device)
}

// NetlinkMonitorConfig configures the kernel neighbour discovery via
// netlink.
type NetlinkMonitorConfig struct {
	// Disabled disables the netlink neighbour monitor entirely.
	Disabled bool `yaml:"disabled"`
	// TableName is the name of the kernel neighbour table.
	TableName string `yaml:"table_name"`
	// DefaultPriority is the default priority for kernel-learned
	// neighbour entries.
	DefaultPriority uint32 `yaml:"default_priority"`
}
