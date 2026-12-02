package fwstate

import (
	"fmt"

	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstatepb/v1"
	"github.com/yanet-platform/yanet2/modules/fwstate/controlplane/fwstateshm"
)

// FwStateConfig is a service-owned fwstate module config plus the names of
// the fwstate-map objects it links, which the service needs for ShowConfig
// and for stats and entry reads delegated to the map objects.
//
// The exposed snapshot — the map names and the sync settings — is
// captured at construction and never read back from shared memory, so
// readers may hold a config past its retirement: the Go values stay
// valid even after the shared-memory handle is freed.
type FwStateConfig struct {
	module *layout.CpModule

	mapNameV4  string
	mapNameV6  string
	syncConfig *fwstatepb.SyncConfig
}

// Free frees the config once no generation holds it.
//
// A refused free reports the config as still referenced and leaves the
// handle usable for a retry. Repeated calls after a success do nothing.
func (m *FwStateConfig) Free() error {
	if m.module == nil {
		return nil
	}
	if err := fwstateshm.FreeModule(m.module); err != nil {
		return fmt.Errorf("failed to free fwstate config: %w", crud.NativeError(err))
	}
	m.module = nil
	return nil
}

// Module returns the config's module header, as an update publishes it.
func (m *FwStateConfig) Module() *layout.CpModule {
	return m.module
}

// mergedMapNames returns the map object links a replacement config
// should declare.
//
// A request naming a map relinks that family, and an empty name unlinks it.
// A family the request leaves out keeps the link the replaced config had.
func mergedMapNames(
	old *FwStateConfig,
	req *fwstatepb.UpdateConfigRequest,
) (string, string) {
	var mapNameV4, mapNameV6 string
	if old != nil {
		mapNameV4, mapNameV6 = old.MapNameV4(), old.MapNameV6()
	}
	if req.MapNameV4 != nil {
		mapNameV4 = req.GetMapNameV4()
	}
	if req.MapNameV6 != nil {
		mapNameV6 = req.GetMapNameV6()
	}
	return mapNameV4, mapNameV6
}

// mergedSyncConfig returns the sync settings a construction would
// install: the update merged over the values it replaces.
func mergedSyncConfig(
	old *FwStateConfig,
	update *fwstatepb.SyncConfig,
) *fwstatepb.SyncConfig {
	merged := fwstatepb.DefaultSyncConfig()
	if old != nil {
		merged = old.GetSyncConfig()
	}
	merged.Merge(update)
	return merged
}

// MapNameV4 returns the name of the linked IPv4 fwstate-map object.
func (m *FwStateConfig) MapNameV4() string {
	return m.mapNameV4
}

// MapNameV6 returns the name of the linked IPv6 fwstate-map object.
func (m *FwStateConfig) MapNameV6() string {
	return m.mapNameV6
}

// GetSyncConfig returns a copy of the sync settings the config installed.
func (m *FwStateConfig) GetSyncConfig() *fwstatepb.SyncConfig {
	return proto.CloneOf(m.syncConfig)
}

// CounterView is a counter read back from one position at which a fwstate
// config is installed.
type CounterView struct {
	Position zone.ModulePosition
	Counter  zone.Counter
}

// Backend abstracts the shared-memory write path of fwstate configs.
type Backend interface {
	// NewConfig builds a config installing the sync settings verbatim and
	// linking the named maps, an empty name linking none, without
	// publishing it. The names resolve when the config is published.
	NewConfig(name string, syncConfig *fwstatepb.SyncConfig, mapNameV4, mapNameV6 string) (*FwStateConfig, error)
	// Update publishes a built config in place of the one of its name. A
	// refused publish frees the config.
	Update(name string, config *FwStateConfig) (crud.Handle, error)
	// Delete removes a config from the dataplane. The error is tagged
	// not found when the dataplane runs none under the name.
	Delete(name string) error
	// ModuleCounters reads the named counters back from every position of
	// every fwstate config of one generation.
	ModuleCounters(names []string) ([]CounterView, error)
}

// backend is the real Backend implementation backed by shared memory,
// which it builds and publishes without cgo.
type backend struct {
	agent   *agent.Agent
	options []cpconfig.UpdateOption
}

// NewBackend creates a backend that operates on real shared memory
// through the agent.
//
// The update options reach every publication and delete; a dataplane
// whose workers take their contexts themselves needs none.
func NewBackend(owner *agent.Agent, options ...cpconfig.UpdateOption) *backend {
	return &backend{
		agent:   owner,
		options: options,
	}
}

func (m *backend) NewConfig(
	name string,
	syncConfig *fwstatepb.SyncConfig,
	mapNameV4, mapNameV6 string,
) (*FwStateConfig, error) {
	settings := syncSettings(syncConfig)
	module, err := fwstateshm.NewModule(m.agent, name, &settings, mapNameV4, mapNameV6)
	if err != nil {
		return nil, fmt.Errorf("failed to build fwstate config: %w", crud.NativeError(err, fwstateshm.ErrInvalidConfig))
	}
	return &FwStateConfig{
		module:     module,
		mapNameV4:  mapNameV4,
		mapNameV6:  mapNameV6,
		syncConfig: proto.CloneOf(syncConfig),
	}, nil
}

// syncSettings returns the settings the builder takes for requested sync
// settings, copied without defaults or validation.
func syncSettings(syncConfig *fwstatepb.SyncConfig) fwstateshm.SyncConfig {
	var settings fwstateshm.SyncConfig
	for _, endpoint := range syncConfig.GetEndpoints() {
		settings.Endpoints = append(settings.Endpoints, fwstateshm.SyncEndpoint{
			SrcAddr: endpoint.GetSrcAddr().ToAddr().As16(),
			DstAddr: endpoint.GetDstAddr().ToAddr().As16(),
			Port:    uint16(endpoint.GetPort()),
		})
	}
	for _, listener := range syncConfig.GetListeners() {
		settings.Listeners = append(settings.Listeners, fwstateshm.SyncListenEndpoint{
			DstAddr: listener.GetDstAddr().ToAddr().As16(),
			Port:    uint16(listener.GetPort()),
		})
	}
	settings.TcpSynAck = syncConfig.GetTcpSynAck()
	settings.TcpSyn = syncConfig.GetTcpSyn()
	settings.TcpFin = syncConfig.GetTcpFin()
	settings.Tcp = syncConfig.GetTcp()
	settings.Udp = syncConfig.GetUdp()
	settings.Default = syncConfig.GetDefault()
	settings.SyncSuppressTimeout = syncConfig.GetSyncSuppressTimeout()
	settings.SyncMTU = uint16(syncConfig.GetSyncMtu())
	return settings
}

func (m *backend) Update(name string, config *FwStateConfig) (crud.Handle, error) {
	err := cpconfig.UpdateModules(m.agent.Instance, []*layout.CpModule{config.Module()}, m.options...)
	if err != nil {
		err = fmt.Errorf("failed to publish fwstate config: %w", crud.NativeError(err))
		if freeErr := config.Free(); freeErr != nil {
			return nil, fmt.Errorf("%w; also failed to free the abandoned config: %w", err, freeErr)
		}
		return nil, err
	}
	return config, nil
}

func (m *backend) Delete(name string) error {
	if err := cpconfig.DeleteModule(m.agent.Instance, moduleType, name, m.options...); err != nil {
		return fmt.Errorf("failed to delete fwstate config %q: %w", name, crud.NativeError(err))
	}
	return nil
}

func (m *backend) ModuleCounters(names []string) ([]CounterView, error) {
	generation, err := m.agent.Instance.Pin()
	if err != nil {
		return nil, err
	}
	defer generation.Release()

	var views []CounterView
	for position := range generation.ModulePositions(moduleType) {
		counters, err := generation.ModuleCounters(position, names)
		if err != nil {
			return nil, err
		}
		for _, counter := range counters {
			views = append(views, CounterView{Position: position, Counter: counter})
		}
	}
	return views, nil
}
