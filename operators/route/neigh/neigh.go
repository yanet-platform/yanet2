package neigh

import (
	"context"
	"fmt"
	"net"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/vishvananda/netlink"
	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/common/go/rcucache"
)

// NexthopCache is a cache of nexthops that is populated via neighbour
// discovery.
type NexthopCache = rcucache.Cache[Key, NeighbourEntry]

// NexthopCacheView is a read-only view of the nexthop cache.
type NexthopCacheView = rcucache.CacheView[Key, NeighbourEntry]

// Key identifies a neighbour within the route exporter's network namespace.
type Key struct {
	Addr    netip.Addr
	Ifindex uint32
}

// Resolver indexes a snapshot for exact and address-only route lookups.
type Resolver struct {
	view   NexthopCacheView
	unique map[netip.Addr]Key
}

func NewResolver(view NexthopCacheView) Resolver {
	unique := make(map[netip.Addr]Key, view.Len())
	for key := range view.Iter() {
		if _, exists := unique[key.Addr]; exists {
			unique[key.Addr] = Key{}
		} else {
			unique[key.Addr] = key
		}
	}
	return Resolver{view: view, unique: unique}
}

// Resolve reports the selected neighbour, whether it exists and whether
// an address-only lookup was ambiguous.
func (m Resolver) Resolve(address netip.Addr, ifindex uint32) (NeighbourEntry, bool, bool) {
	address = address.Unmap()
	if ifindex != 0 {
		if entry, ok := m.view.Lookup(Key{Addr: address, Ifindex: ifindex}); ok {
			return entry, true, false
		}
	}
	key, exists := m.unique[address]
	if !exists || !key.Addr.IsValid() || (ifindex != 0 && key.Ifindex != 0) {
		return NeighbourEntry{}, false, exists && ifindex == 0
	}
	entry, ok := m.view.Lookup(key)
	return entry, ok, false
}

// FilterByDevices returns a view exposing only the entries whose hardware
// route egresses through one of the named devices.
//
// Empty names are ignored. An effectively empty device list returns the original
// view unchanged, accepting every neighbour regardless of egress device.
func FilterByDevices(view NexthopCacheView, devices []string) NexthopCacheView {
	m := NewDeviceScope(devices)
	return m.filter(view)
}

// Option is a function that configures the neighbour monitor.
type Option func(*options)

// WithUpdateInterval configures the neighbour monitor with an force-update
// interval.
func WithUpdateInterval(interval time.Duration) Option {
	return func(o *options) {
		o.UpdateInterval = interval
	}
}

// WithLinkMap configures the neighbour monitor with a link name mapping.
func WithLinkMap(linkMap map[string]string) Option {
	return func(o *options) {
		o.LinkMap = linkMap
	}
}

// WithLog configures the neighbour monitor with a logger.
func WithLog(log *zap.Logger) Option {
	return func(o *options) {
		o.Log = log
	}
}

// WithOnSynced registers a callback invoked exactly once after the first
// successful neighbour sync.
//
// The synchronous bootstrap in NewNeighMonitor fires it immediately on
// success. A failed bootstrap defers it to the first periodic success.
func WithOnSynced(fn func()) Option {
	return func(o *options) {
		o.OnSynced = fn
	}
}

// WithOnError registers a callback invoked once per degradation episode.
//
// It fires on the first update failure after the initial sync has completed,
// signalling that the neighbour table may be stale. Subsequent failures in the
// same episode do not re-fire. The callback is not called before the first
// successful sync.
func WithOnError(fn func(error)) Option {
	return func(o *options) {
		o.OnError = fn
	}
}

// WithOnResynced registers a callback invoked once when an update succeeds
// after a degradation episode.
//
// It fires on the first successful update following an OnError event, marking
// the transition back to healthy. Subsequent successes in the same healthy
// run do not re-fire.
func WithOnResynced(fn func()) Option {
	return func(o *options) {
		o.OnResynced = fn
	}
}

// WithOnHealthy registers a callback invoked after every successful neighbour
// table refresh.
//
// It fires after each successful refresh — whether during bootstrap, the
// periodic ticker, or an event-driven update — signalling that the source is
// live. This is distinct from OnSynced and OnResynced, which are
// episode-edged (fire once per initial sync or once per recovery). OnHealthy
// fires on every success regardless of episode state.
func WithOnHealthy(fn func()) Option {
	return func(o *options) {
		o.OnHealthy = fn
	}
}

// WithKernelTable configures the neighbour monitor with the source of the
// kernel's link and neighbour tables.
//
// The default reads them from a live netlink socket.
func WithKernelTable(kernelTable KernelTable) Option {
	return func(o *options) {
		o.KernelTable = kernelTable
	}
}

// DefaultUpdateInterval bounds the expected gap between periodic refreshes.
//
// Event-driven refreshes may update the table sooner, while this period
// defines the freshness contract for the neighbours readiness scope.
const DefaultUpdateInterval = 5 * time.Minute

type options struct {
	UpdateInterval time.Duration
	LinkMap        map[string]string
	OnSynced       func()
	OnError        func(error)
	OnResynced     func()
	OnHealthy      func()
	KernelTable    KernelTable
	Log            *zap.Logger
}

func newOptions() *options {
	return &options{
		UpdateInterval: DefaultUpdateInterval,
		LinkMap:        make(map[string]string),
		OnSynced:       func() {},
		OnError:        func(error) {},
		OnResynced:     func() {},
		OnHealthy:      func() {},
		KernelTable:    netlinkKernelTable{},
		Log:            zap.NewNop(),
	}
}

// KernelTable supplies the kernel's link and neighbour tables.
//
// The default implementation reads them from a live netlink socket.
type KernelTable interface {
	LinkList() ([]netlink.Link, error)
	NeighList() ([]netlink.Neigh, error)
}

// netlinkKernelTable is the default KernelTable backed by the live netlink
// socket.
type netlinkKernelTable struct{}

// LinkList lists the links known to the kernel.
func (m netlinkKernelTable) LinkList() ([]netlink.Link, error) {
	return netlink.LinkList()
}

// NeighList lists the neighbour entries known to the kernel.
func (m netlinkKernelTable) NeighList() ([]netlink.Neigh, error) {
	return netlink.NeighList(0, 0)
}

// NeighMonitor is a monitor of neighbour events.
//
// It populates the nexthop cache with discovered neighbours both
// reactively and periodically. The results are written into the
// kernel source of the NeighTable via SwapSource, which triggers
// a re-merge of the merged cache.
type NeighMonitor struct {
	// mu serializes refreshes so that a dump taken earlier can never
	// replace one taken later.
	mu             sync.Mutex
	neighTable     *NeighTable
	source         *NeighSource
	kernelTable    KernelTable
	updateInterval time.Duration
	linkMap        map[string]string
	onSynced       sync.Once
	onSyncedFn     func()
	onErrorFn      func(error)
	onResyncedFn   func()
	onHealthyFn    func()

	// synced is set to true once the first successful update completes and
	// never reverts.
	synced atomic.Bool

	// degraded is flipped episode-once via CAS: error path sets it
	// false→true (only after synced), success path clears it true→false.
	degraded atomic.Bool

	log *zap.Logger
}

// NewNeighMonitor creates a new neighbour monitor.
func NewNeighMonitor(neighTable *NeighTable, source *NeighSource, options ...Option) *NeighMonitor {
	opts := newOptions()
	for _, o := range options {
		o(opts)
	}

	m := &NeighMonitor{
		neighTable:     neighTable,
		source:         source,
		kernelTable:    opts.KernelTable,
		linkMap:        opts.LinkMap,
		updateInterval: opts.UpdateInterval,
		onSyncedFn:     opts.OnSynced,
		onErrorFn:      opts.OnError,
		onResyncedFn:   opts.OnResynced,
		onHealthyFn:    opts.OnHealthy,
		log:            opts.Log,
	}

	// Bootstrap neighbours synchronously here.
	//
	// If the bootstrap succeeds, fire the onSynced callback immediately so
	// callers can observe the first-sync signal without waiting for the
	// periodic ticker.
	if err := m.updateNeighbours(); err == nil {
		m.onSynced.Do(m.onSyncedFn)
		m.synced.Store(true)
	}

	return m
}

// Run runs the neighbour monitor until the specified context is canceled.
func (m *NeighMonitor) Run(ctx context.Context) error {
	m.log.Debug("starting neighbour monitor")

	wg, ctx := errgroup.WithContext(ctx)
	wg.Go(func() error {
		return m.runNeighSubscription(ctx)
	})
	wg.Go(func() error {
		return m.runNeighPeriodicUpdate(ctx)
	})

	err := wg.Wait()
	m.log.Debug("stopped neighbour monitor", zap.Error(err))
	return err
}

func (m *NeighMonitor) runNeighSubscription(ctx context.Context) error {
	txRx := make(chan netlink.NeighUpdate, 1)
	opts := netlink.NeighSubscribeOptions{}
	if err := netlink.NeighSubscribeWithOptions(txRx, ctx.Done(), opts); err != nil {
		return fmt.Errorf("failed to subscribe to neighbor updates: %w", err)
	}

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case update := <-txRx:
			if err := m.processNeighUpdate(update); err != nil {
				m.log.Warn("failed to process neighbour update", zap.Error(err))
			}
		}
	}
}

func (m *NeighMonitor) runNeighPeriodicUpdate(ctx context.Context) error {
	timer := time.NewTicker(m.updateInterval)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-timer.C:
			if err := m.updateNeighbours(); err != nil {
				m.log.Warn("failed to update neighbours", zap.Error(err))
				m.notifyError(err)
			} else {
				m.onSynced.Do(m.onSyncedFn)
				m.synced.Store(true)
				m.notifyResynced()
			}
		}
	}
}

func (m *NeighMonitor) processNeighUpdate(update netlink.NeighUpdate) error {
	m.log.Debug("processing neighbour update",
		zap.Int("link_index", update.LinkIndex),
		zap.Stringer("state", NeighbourState(update.State)),
		zap.Stringer("nexthop_addr", update.IP),
		zap.Stringer("nexthop_hardware_addr", update.HardwareAddr),
	)

	switch update.Type {
	case unix.RTM_NEWNEIGH:
		if err := m.updateNeighbours(); err != nil {
			m.notifyError(err)
			return err
		}

		m.onSynced.Do(m.onSyncedFn)
		m.synced.Store(true)
		m.notifyResynced()
		return nil
	case unix.RTM_DELNEIGH:
		// We don't process neighbour deletion events to avoid flaps.
		//
		// Instead, the entire neighbors table is overwritten on a timer event.
	default:
		m.log.Warn("received unexpected neighbour update type",
			zap.Uint16("type", update.Type),
		)
	}

	return nil
}

// notifyError fires onErrorFn once per degradation episode.
//
// It is a no-op before the first successful sync and when the monitor is
// already in the degraded state for the current episode.
func (m *NeighMonitor) notifyError(err error) {
	if !m.synced.Load() || !m.degraded.CompareAndSwap(false, true) {
		return
	}
	m.onErrorFn(err)
}

// notifyResynced fires onResyncedFn once on recovery from a degradation
// episode. It is a no-op when the monitor is not currently degraded.
func (m *NeighMonitor) notifyResynced() {
	if !m.degraded.CompareAndSwap(true, false) {
		return
	}
	m.onResyncedFn()
}

// isUsableSourceMAC reports whether a link's hardware address can serve as
// the source MAC of a forwarded frame.
//
// An all-zero source MAC is not learnable and is dropped by many switches,
// so it must be rejected rather than emitted. Links without an Ethernet
// address of their own — tunnels and other point-to-point devices — report
// a nil or short HardwareAddr, and the loopback device reports six genuine
// zero bytes. Both fail this check. A true result also guarantees exactly
// six bytes, which the caller relies on: its [6]byte(hardwareAddr) array
// conversion panics on any other length.
func isUsableSourceMAC(hardwareAddr net.HardwareAddr) bool {
	if len(hardwareAddr) != 6 {
		return false
	}
	for _, octet := range hardwareAddr {
		if octet != 0 {
			return true
		}
	}
	return false
}

func (m *NeighMonitor) updateNeighbours() error {
	m.mu.Lock()
	defer m.mu.Unlock()

	neighs, err := m.kernelTable.NeighList()
	if err != nil {
		return fmt.Errorf("failed to list neighbours: %w", err)
	}

	links, err := m.kernelTable.LinkList()
	if err != nil {
		return fmt.Errorf("failed to list links: %w", err)
	}

	linkIndexToName := map[int]string{}

	// Create a map of link indexes to hardware addresses for quick lookup.
	linkIndexToHardwareAddr := map[int]net.HardwareAddr{}
	for _, link := range links {
		attrs := link.Attrs()

		// TODO: should we filter out loopback links?

		linkIndexToHardwareAddr[attrs.Index] = attrs.HardwareAddr
		linkIndexToName[attrs.Index] = attrs.Name
	}

	view := m.source.Cache.View()

	// Create the new cache map with resolved hardware addresses.
	nexthopCache := map[Key]NeighbourEntry{}
	for _, neigh := range neighs {
		nexthopAddr, ok := netip.AddrFromSlice(neigh.IP)
		if !ok {
			m.log.Warn("failed to parse neighbour IP address",
				zap.String("ip", neigh.IP.String()),
			)
			continue
		}

		// An absent hardware address leaves nothing to forward to and is
		// routine, so it is logged at debug level. A present but non-EUI-48
		// address is rarer and still warrants a warning.
		switch {
		case len(neigh.HardwareAddr) == 0:
			m.log.Debug("skipping entry with no destination MAC address",
				zap.Stringer("state", NeighbourState(neigh.State)),
				zap.Stringer("nexthop_addr", nexthopAddr),
			)
			continue
		case len(neigh.HardwareAddr) != 6:
			m.log.Warn("skipping entry with unsupported MAC address: must be EUI-48",
				zap.Stringer("mac", neigh.HardwareAddr),
			)
			continue
		}

		// Get the hardware address of the interface.
		hardwareAddr, ok := linkIndexToHardwareAddr[neigh.LinkIndex]
		if !ok {
			m.log.Warn("link index not found in link table",
				zap.Int("link_index", neigh.LinkIndex),
			)
			continue
		}
		if !isUsableSourceMAC(hardwareAddr) {
			m.log.Warn("skipping entry with unusable source MAC address",
				zap.String("link_name", linkIndexToName[neigh.LinkIndex]),
				zap.Int("link_index", neigh.LinkIndex),
				zap.Stringer("source_mac", hardwareAddr),
				zap.Stringer("nexthop_addr", nexthopAddr),
			)
			continue
		}

		device, ok := m.linkMap[linkIndexToName[neigh.LinkIndex]]
		if !ok {
			device = linkIndexToName[neigh.LinkIndex]
		}

		// Create the entry with resolved hardware addresses.
		key := Key{Addr: nexthopAddr.Unmap(), Ifindex: uint32(neigh.LinkIndex)}
		entry := NeighbourEntry{
			NextHop: key.Addr,
			Ifindex: key.Ifindex,
			HardwareRoute: HardwareRoute{
				SourceMAC:      [6]byte(hardwareAddr),
				DestinationMAC: [6]byte(neigh.HardwareAddr),
				Device:         device,
			},
			UpdatedAt: time.Now(),
			State:     NeighbourState(neigh.State),
		}

		if e, ok := view.Lookup(key); ok {
			if e.HardwareRoute == entry.HardwareRoute && e.State == entry.State {
				entry.UpdatedAt = e.UpdatedAt
			}
		}

		m.log.Debug("resolved neighbour entry",
			zap.Stringer("nexthop_addr", entry.NextHop),
			zap.Stringer("nexthop_hardware_addr", neigh.HardwareAddr),
			zap.Stringer("iface_hardware_addr", hardwareAddr),
			zap.String("device", device),
			zap.Stringer("state", entry.State),
		)

		nexthopCache[key] = entry
	}

	// Swap the source table and trigger a re-merge of the merged cache.
	if err := m.neighTable.SwapSource(m.source.Name, nexthopCache); err != nil {
		return fmt.Errorf("failed to swap source: %w", err)
	}

	m.log.Info("updated nexthop cache", zap.Int("size", len(nexthopCache)))
	m.onHealthyFn()
	return nil
}
