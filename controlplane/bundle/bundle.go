package bundle

import (
	"errors"
	"fmt"
	"io"
	"time"

	"go.uber.org/zap"

	"github.com/yanet-platform/yanet2/controlplane/gateway"
	plain "github.com/yanet-platform/yanet2/devices/plain/controlplane"
	trafgen "github.com/yanet-platform/yanet2/devices/trafgen/controlplane"
	vlan "github.com/yanet-platform/yanet2/devices/vlan/controlplane"
	vxlan "github.com/yanet-platform/yanet2/devices/vxlan/controlplane"
	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	blackhole "github.com/yanet-platform/yanet2/modules/blackhole/controlplane"
	decap "github.com/yanet-platform/yanet2/modules/decap/controlplane"
	dscp "github.com/yanet-platform/yanet2/modules/dscp/controlplane"
	forward "github.com/yanet-platform/yanet2/modules/forward/controlplane"
	fwstate "github.com/yanet-platform/yanet2/modules/fwstate/controlplane"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	mirror "github.com/yanet-platform/yanet2/modules/mirror/controlplane"
	nat64 "github.com/yanet-platform/yanet2/modules/nat64/controlplane"
	pdump "github.com/yanet-platform/yanet2/modules/pdump/controlplane"
	route_mpls "github.com/yanet-platform/yanet2/modules/route-mpls/controlplane"
	route "github.com/yanet-platform/yanet2/modules/route/controlplane"
	trafgenmodule "github.com/yanet-platform/yanet2/modules/trafgen/controlplane"
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	vlanmodule "github.com/yanet-platform/yanet2/modules/vlan/controlplane"
	vxlanmodule "github.com/yanet-platform/yanet2/modules/vxlan/controlplane"
)

type serviceConstructor func() (gateway.Service, error)

type serviceFactory struct {
	Name string
	// Configured reports whether the corresponding config block was
	// present in the loaded document. A factory with Configured == false
	// is skipped: no service is constructed and no agent is attached.
	Configured bool
	New        serviceConstructor
}

// Bundle is the standard YANET distribution bundle of built-in modules and
// devices.
//
// It instantiates each module/device from config and exposes them uniformly
// as a slice of gateway.Service.
type Bundle struct {
	services []gateway.Service
}

// Option configures the NewBundle constructor.
type Option func(*bundleOptions)

type bundleOptions struct {
	// The zero deadline leaves natively attached modules their default
	// bound.
	ReadyDeadline time.Time
	Log           *zap.Logger
}

func newBundleOptions() *bundleOptions {
	return &bundleOptions{
		Log: zap.NewNop(),
	}
}

// WithLog sets the logger for the bundle.
func WithLog(log *zap.Logger) Option {
	return func(o *bundleOptions) {
		o.Log = log
	}
}

// WithReadyDeadline bounds the wait of natively attached modules for the
// dataplane's instances, so the director's own wait for its instance
// leaves them only what is left of it.
func WithReadyDeadline(deadline time.Time) Option {
	return func(o *bundleOptions) {
		o.ReadyDeadline = deadline
	}
}

// NewBundle constructs every bundled module and device from the given config.
func NewBundle(
	modulesCfg ModulesConfig,
	devicesCfg DevicesConfig,
	options ...Option,
) (*Bundle, error) {
	opts := newBundleOptions()
	for _, o := range options {
		o(opts)
	}

	services, err := buildServices(modulesCfg, devicesCfg, opts)
	if err != nil {
		return nil, err
	}

	return &Bundle{services: services}, nil
}

func buildServices(
	modulesCfg ModulesConfig,
	devicesCfg DevicesConfig,
	opts *bundleOptions,
) ([]gateway.Service, error) {
	log := opts.Log
	factories := []serviceFactory{
		{
			Name:       "route module",
			Configured: modulesCfg.Route.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return route.NewRouteModule(
					modulesCfg.Route.Unwrap(),
					route.WithLog(log),
					route.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "route mpls module",
			Configured: modulesCfg.RouteMPLS.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return route_mpls.NewRouteMPLSModule(
					modulesCfg.RouteMPLS.Unwrap(),
					route_mpls.WithLog(log),
					route_mpls.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "decap module",
			Configured: modulesCfg.Decap.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return decap.NewDecapModule(
					modulesCfg.Decap.Unwrap(),
					decap.WithLog(log),
					decap.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "dscp module",
			Configured: modulesCfg.DSCP.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return dscp.NewDSCPModule(
					modulesCfg.DSCP.Unwrap(),
					dscp.WithLog(log),
					dscp.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "forward module",
			Configured: modulesCfg.Forward.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return forward.NewForwardModule(
					modulesCfg.Forward.Unwrap(),
					forward.WithLog(log),
					forward.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "mirror module",
			Configured: modulesCfg.Mirror.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return mirror.NewMirrorModule(
					modulesCfg.Mirror.Unwrap(),
					mirror.WithLog(log),
					mirror.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "nat64 module",
			Configured: modulesCfg.NAT64.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return nat64.NewNAT64Module(
					modulesCfg.NAT64.Unwrap(),
					nat64.WithLog(log),
					nat64.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "pdump module",
			Configured: modulesCfg.Pdump.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return pdump.NewPdumpModule(
					modulesCfg.Pdump.Unwrap(),
					pdump.WithLog(log),
					pdump.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "acl module",
			Configured: modulesCfg.ACL.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return acl.NewACLModule(
					modulesCfg.ACL.Unwrap(),
					acl.WithModuleLog(log),
					acl.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "fwstate module",
			Configured: modulesCfg.FWState.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return fwstate.NewFWStateModule(
					modulesCfg.FWState.Unwrap(),
					fwstate.WithModuleLog(log),
					fwstate.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "l3b module",
			Configured: modulesCfg.L3B.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return l3b.NewL3BModule(
					modulesCfg.L3B.Unwrap(),
					l3b.WithLog(log),
					l3b.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "blackhole module",
			Configured: modulesCfg.Blackhole.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return blackhole.NewBlackholeModule(
					modulesCfg.Blackhole.Unwrap(),
					blackhole.WithLog(log),
					blackhole.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "vlan module",
			Configured: modulesCfg.Vlan.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return vlanmodule.NewVlanModule(
					modulesCfg.Vlan.Unwrap(),
					vlanmodule.WithLog(log),
					vlanmodule.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "trafgen module",
			Configured: modulesCfg.Trafgen.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return trafgenmodule.NewTrafgenModule(
					modulesCfg.Trafgen.Unwrap(),
					trafgenmodule.WithLog(log),
					trafgenmodule.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "vxlan module",
			Configured: modulesCfg.Vxlan.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return vxlanmodule.NewVxlanModule(
					modulesCfg.Vxlan.Unwrap(),
					vxlanmodule.WithLog(log),
					vxlanmodule.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "unrdup module",
			Configured: modulesCfg.Unrdup.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return unrdup.NewUnrdupModule(
					modulesCfg.Unrdup.Unwrap(),
					unrdup.WithLog(log),
					unrdup.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "plain device",
			Configured: devicesCfg.Plain.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return plain.NewDevicePlainDevice(
					devicesCfg.Plain.Unwrap(),
					plain.WithLog(log),
					plain.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "vlan device",
			Configured: devicesCfg.Vlan.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return vlan.NewDeviceVlanDevice(
					devicesCfg.Vlan.Unwrap(),
					vlan.WithLog(log),
					vlan.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "trafgen device",
			Configured: devicesCfg.Trafgen.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return trafgen.NewTrafgenDevice(
					devicesCfg.Trafgen.Unwrap(),
					trafgen.WithLog(log),
					trafgen.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
		{
			Name:       "vxlan device",
			Configured: devicesCfg.Vxlan.Unwrap() != nil,
			New: func() (gateway.Service, error) {
				return vxlan.NewDeviceVxlanDevice(
					devicesCfg.Vxlan.Unwrap(),
					vxlan.WithLog(log),
					vxlan.WithReadyDeadline(opts.ReadyDeadline),
				)
			},
		},
	}

	services := make([]gateway.Service, 0, len(factories))

	for _, factory := range factories {
		if !factory.Configured {
			log.Info("skipping service with no config", zap.String("service", factory.Name))
			continue
		}

		service, err := factory.New()
		if err != nil {
			err = fmt.Errorf("failed to initialize %s: %w", factory.Name, err)
			for _, service := range services {
				if closer, ok := service.(io.Closer); ok {
					err = errors.Join(err, closer.Close())
				}
			}
			return nil, err
		}

		services = append(services, service)
	}

	return services, nil
}

// Services returns all services from the bundle, ready to be registered with
// the gateway via gateway.WithService.
func (m *Bundle) Services() []gateway.Service {
	return m.services
}
