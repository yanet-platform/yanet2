// Package pdump implements the control plane service for packet dumping.
// This file defines PdumpService, which handles gRPC requests for configuring
// and managing packet capture modules (identified by name).
// It keeps the published configuration of every name. The records of the
// rings configurations capture into belong to the ring service, hosted
// beside this one.
package pdump

import (
	"context"
	"errors"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/internal/cbpf"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumppb/v1"
	"github.com/yanet-platform/yanet2/modules/pdump/controlplane/pdumpshm"
	ring "github.com/yanet-platform/yanet2/objects/ring/controlplane"
)

const moduleType = "pdump"

// Module is a published pdump module config.
//
// It reports cpconfig.ErrStillReferenced from Free while a live generation
// still holds it.
type Module interface {
	// Free releases the module config, reporting
	// cpconfig.ErrStillReferenced while a live generation still holds it.
	Free() error
}

// Backend publishes and removes pdump module configs in shared memory.
type Backend interface {
	// UpdateModule builds a module config from the settings, links its
	// ring by name and publishes it.
	//
	// On error nothing stays allocated.
	UpdateModule(name string, settings Settings) (Module, error)
	// DeleteModule removes the module config from the dataplane. It never
	// touches the ring the config was linked to.
	DeleteModule(name string) error
}

// publishBackend adapts the settings-publishing seam of the pdump backend
// to the single update of the shared core.
//
// The update hands the published module to the capture itself, so the
// capture a mutation built is the handle the store owns.
type publishBackend struct {
	backend Backend
}

func (m *publishBackend) Update(name string, payload *capture) (crud.Handle, error) {
	module, err := m.backend.UpdateModule(name, payload.Settings())
	if err != nil {
		return nil, err
	}
	payload.AdoptModule(module)

	return payload, nil
}

func (m *publishBackend) Delete(name string) error {
	return m.backend.DeleteModule(name)
}

// PdumpService provides packet capture functionality through a gRPC interface.
// It manages packet capture configurations.
type PdumpService struct {
	pdumppb.UnimplementedPdumpServiceServer

	ringOwner RingOwner
	core      *crud.Core[*capture]
	log       *zap.Logger
}

// PdumpServiceOption configures a packet capture service.
type PdumpServiceOption func(*pdumpServiceOptions)

type pdumpServiceOptions struct {
	Log *zap.Logger
}

func newPdumpServiceOptions() *pdumpServiceOptions {
	return &pdumpServiceOptions{
		Log: zap.NewNop(),
	}
}

// WithPdumpServiceLog sets the logger for a packet capture service.
func WithPdumpServiceLog(log *zap.Logger) PdumpServiceOption {
	return func(o *pdumpServiceOptions) {
		o.Log = log
	}
}

// NewPdumpService initializes a new packet capture service.
//
// The ring owner resolves the ring names configs bind to; production
// passes the ring service this agent hosts, a test fakes it.
func NewPdumpService(backend Backend, ringOwner RingOwner, options ...PdumpServiceOption) *PdumpService {
	opts := newPdumpServiceOptions()
	for _, o := range options {
		o(opts)
	}

	return &PdumpService{
		ringOwner: ringOwner,
		core:      crud.NewCore[*capture](&publishBackend{backend: backend}),
		log:       opts.Log,
	}
}

// ListConfigs retrieves all configured packet capture modules.
func (m *PdumpService) ListConfigs(
	ctx context.Context,
	request *pdumppb.ListConfigsRequest,
) (*pdumppb.ListConfigsResponse, error) {
	return &pdumppb.ListConfigsResponse{Configs: m.core.List()}, nil
}

// ShowConfig retrieves the current configuration for a specific packet capture module.
func (m *PdumpService) ShowConfig(
	ctx context.Context,
	request *pdumppb.ShowConfigRequest,
) (*pdumppb.ShowConfigResponse, error) {
	name := request.GetName()

	current, ok := m.core.Get(name)
	if !ok {
		return nil, status.Errorf(codes.NotFound, "config %q not found", name)
	}

	return &pdumppb.ShowConfigResponse{Config: settingsProto(current.Settings())}, nil
}

// SetConfig updates or creates packet capture configuration.
//
// Only the config fields the request carries change. ring_name is
// required to create a config, keeps the bound ring when absent on an
// update, and is invalid when carried empty. A newly bound ring must
// exist and be at least the pdump minimum capacity, whatever the snaplen;
// an update that keeps the bound ring needs no new check, since a ring's
// capacity never changes. On any failure the published config is left
// exactly as it was.
// An update with unchanged effective settings and the same ring object
// preserves the published config and capture budget.
func (m *PdumpService) SetConfig(
	ctx context.Context,
	request *pdumppb.SetConfigRequest,
) (*pdumppb.SetConfigResponse, error) {
	name := request.GetName()

	// Rings live in this agent's memory too: releasing the drained deleted
	// ones first leaves their memory to the capture's config.
	m.ringOwner.ReclaimDeferred()

	// The lease the mutation takes on a newly bound ring is released once
	// the mutation ended.
	var pending RingLease
	err := m.core.Mutate(name, func(current *capture, ok bool) (*capture, error) {
		settings := defaultSettings()
		if ok {
			settings = current.Settings()
		}
		settings = mergeSettings(settings, request.GetConfig())

		if settings.RingName == "" {
			if !ok {
				return nil, status.Error(codes.InvalidArgument, "ring_name is required to create a config")
			}
			return nil, status.Error(codes.InvalidArgument, "ring_name must not be carried empty on an update; omit it to keep the bound ring")
		}

		handle, found := m.ringOwner.LookupHandle(settings.RingName)
		if !found {
			return nil, status.Errorf(codes.NotFound, "ring %q not found", settings.RingName)
		}

		// Comparing handles, not names, tells a ring kept across the update
		// from a new one: a ring deleted and recreated under the same name
		// gets a new handle.
		//
		// A kept ring needs no lease: the published configuration links it,
		// which alone keeps the ring from a delete.
		if ok && current.Ring() == handle {
			if current.Settings() == settings {
				return nil, crud.ErrUnchanged
			}
			return newCapture(settings, handle), nil
		}

		// A newly linked ring is held until the configuration is published.
		// Without the lease the ring could be deleted in between, leaving a
		// published configuration that links a ring the dataplane no longer
		// has.
		lease, err := m.ringOwner.Acquire(settings.RingName, handle)
		if err != nil {
			// A handle gone between the lookup above and this acquire is
			// the same "ring is gone" case the lookup itself would have
			// reported as NotFound.
			//
			// Any other acquire failure is the owner's own problem, not
			// the caller's request.
			code := codes.Internal
			if errors.Is(err, ring.ErrHandleGone) {
				code = codes.NotFound
			}
			return nil, status.Errorf(code, "ring %q: %v", settings.RingName, err)
		}
		// A ring below the minimum could refuse a large record, and the
		// capture would silently miss that packet.
		if capacity := lease.Capacity(); capacity < pdumpshm.MinRingCapacity {
			lease.Release()
			return nil, status.Errorf(
				codes.InvalidArgument,
				"ring %q capacity %d is below the pdump minimum %d",
				settings.RingName, capacity, pdumpshm.MinRingCapacity,
			)
		}
		pending = lease

		m.log.Debug("update config", zap.String("module", name))
		return newCapture(settings, handle), nil
	})

	// The lease served the publication, or nothing was published: either
	// way the ring needs holding no longer. A published configuration
	// links the ring by name.
	if pending != nil {
		pending.Release()
	}
	if err == nil {
		return &pdumppb.SetConfigResponse{}, nil
	}

	// A status the mutation itself produced passes through; a backend
	// failure reports by its own kind, a rate set before the dataplane
	// published its time as retryable.
	if errors.Is(err, pdumpshm.ErrNoTime) {
		return nil, status.Errorf(codes.Unavailable, "failed to update module config %q: %v", name, err)
	}
	return nil, crud.PublishError(name, err, cbpf.ErrInvalidFilter, pdumpshm.ErrInvalidConfig)
}

// DeleteConfig removes a packet capture configuration.
//
// The ring the config was linked to is never deleted.
func (m *PdumpService) DeleteConfig(
	ctx context.Context,
	request *pdumppb.DeleteConfigRequest,
) (*pdumppb.DeleteConfigResponse, error) {
	name := request.GetName()

	if err := m.core.Delete(name); err != nil {
		return nil, crud.DeleteError(name, err)
	}
	m.log.Info("deleted pdump config", zap.String("name", name))

	return &pdumppb.DeleteConfigResponse{}, nil
}

// defaultSettings are the capture parameters of a config that was never
// updated: every packet on input and the system snapshot length.
//
// The ring name stays unset: a config must carry one to be created.
func defaultSettings() Settings {
	return Settings{
		Mode:    pdumpshm.DefaultMode,
		Snaplen: pdumpshm.DefaultSnaplen,
	}
}

// mergeSettings applies the fields the config carries to the settings.
func mergeSettings(settings Settings, config *pdumppb.Config) Settings {
	if config == nil {
		return settings
	}

	if config.Filter != nil {
		settings.Filter = config.GetFilter()
	}
	if config.Mode != nil {
		mode := config.GetMode()
		if mode == 0 {
			mode = pdumpshm.DefaultMode
		}
		settings.Mode = mode
	}
	if config.Snaplen != nil {
		settings.Snaplen = config.GetSnaplen()
	}
	if config.RingName != nil {
		// An explicitly empty ring name is carried through as-is, so
		// the config update's required-ring-name check reports it
		// rather than silently keeping the old binding.
		settings.RingName = config.GetRingName()
	}
	if config.RatePps != nil {
		settings.RatePPS = config.GetRatePps()
	}

	return settings
}

// settingsProto renders the settings as the configuration a client reads
// back.
func settingsProto(settings Settings) *pdumppb.Config {
	return &pdumppb.Config{
		Filter:   new(settings.Filter),
		Mode:     new(settings.Mode),
		Snaplen:  new(settings.Snaplen),
		RingName: new(settings.RingName),
		RatePps:  new(settings.RatePPS),
	}
}
