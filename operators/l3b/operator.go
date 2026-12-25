package l3boperator

import (
	"bytes"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"maps"
	"math"
	"net"
	"net/netip"
	"os"
	"sync"
	"sync/atomic"
	"time"

	"go.uber.org/zap"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/common/go/logging"
	"github.com/yanet-platform/yanet2/common/go/operator"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Config keeps the restart withdrawal inventory independent of current intent.
type Config struct {
	Logging              logging.Config             `yaml:"logging"`
	ManageInventory      bool                       `yaml:"manage_inventory"`
	ManageParents        bool                       `yaml:"manage_parents"`
	Gateway              operator.GatewayConfig     `yaml:"gateway"`
	Owner                uint64                     `yaml:"owner"`
	Services             string                     `yaml:"services"`
	Socket               string                     `yaml:"socket"`
	Managed              map[string]string          `yaml:"managed"`
	Bindings             map[string]BindingIdentity `yaml:"bindings"`
	Quorum               QuorumPolicy               `yaml:"quorum"`
	Interval             time.Duration              `yaml:"interval"`
	Timeout              time.Duration              `yaml:"timeout"`
	Lease                time.Duration              `yaml:"lease"`
	GrowPercent          uint32                     `yaml:"grow_percent"`
	ConfigMaxExportBytes uint32                     `yaml:"config_max_export_bytes"`
}

type exportBudgetKey struct{}

func WithExportBudget(ctx context.Context, limit uint32) context.Context {
	if limit == 0 {
		return ctx
	}
	return context.WithValue(ctx, exportBudgetKey{}, limit)
}

func (m *process) readContext(parent context.Context, timeout time.Duration) (context.Context, context.CancelFunc) {
	return context.WithTimeout(WithExportBudget(parent, m.config.ConfigMaxExportBytes), timeout)
}

func exportBudget(ctx context.Context) uint64 {
	limit, ok := ctx.Value(exportBudgetKey{}).(uint32)
	if !ok {
		return 4 << 20
	}
	return uint64(limit)
}

func (m *Config) LoggingConfig() *logging.Config { return &m.Logging }

// Only the ordered prefixes of an immutable snapshot survive a timeout.
type inventoryProgress struct {
	Stamp                   intent
	RetiredThrough          string
	Parent, Module, Virtual int
	Unaffected              int
}

type process struct {
	progress    inventoryProgress
	witnessFile *os.File
	ownerFile   *os.File
	checksum    [32]byte
	failed      bool
	checkpoint  chan struct{}
	state       Checkpoint
	writers     map[string]*moduleWriter
	routesMu    sync.Mutex
	advertised  map[netip.Addr]bool
	config      *Config
	connection  *grpc.ClientConn
	client      pb.L3BServiceClient
	log         *zap.Logger
}

// NewProcess uses a caller-owned gateway client. Run needs a client for
// managed VIPs or parents. Current and retired VIPs need a withdrawal socket
// and a positive timeout.
// Use NewOperator for daemon configuration and TLS.
func NewProcess(config *Config, client pb.L3BServiceClient, opts ...Option) *process {
	var settings options
	for _, apply := range opts {
		apply(&settings)
	}
	if settings.Log == nil {
		settings.Log = zap.NewNop()
	}
	return &process{checkpoint: make(chan struct{}, 1), config: config, client: client, log: settings.Log}
}

type moduleWriter struct {
	Virtual   map[string]*moduleWriter
	Mutations chan struct{}
	Gate      chan struct{}
	Epoch     atomic.Uint64
}

func (m *moduleWriter) Changed() {
	m.Epoch.Add(1)
	<-m.Gate
}

func newWriters(managed map[string]string, state *Checkpoint) map[string]*moduleWriter {
	writers := map[string]*moduleWriter{}
	add := func(module string) {
		if writers[module] == nil {
			writers[module] = &moduleWriter{Gate: make(chan struct{}, 1), Mutations: make(chan struct{}, 1), Virtual: map[string]*moduleWriter{}}
		}
	}
	for vip, module := range managed {
		add(module)
		writers[module].Virtual[vip] = &moduleWriter{Gate: make(chan struct{}, 1)}
	}
	// Retired modules still need a writer until inventory removes them.
	for module := range state.Modules {
		add(module)
	}
	// A lost create reply can restore ownership after the last VIP is gone.
	if pending := state.CreatePending; pending != nil && pending.Kind == pb.Kind_KIND_MODULE_CONFIG {
		add(pending.Name)
	}
	return writers
}

func (m *process) NewVIPLoop(vip netip.Addr, module string, route *RouteController) *vipLoop {
	return &vipLoop{process: m, vip: vip, module: module, route: route}
}

type options struct{ Log *zap.Logger }

type Option func(*options)

func WithLog(log *zap.Logger) Option {
	return func(opts *options) { opts.Log = log }
}

func validateManaged(config *Config) error {
	if config == nil || config.Services == "" || config.Owner == 0 {
		return errors.New("invalid L3B operator configuration")
	}
	for address, module := range config.Managed {
		vip, err := netip.ParseAddr(address)
		if err != nil || vip.Is4In6() || vip.Zone() != "" || vip.String() != address {
			return fmt.Errorf("invalid managed VIP %q", address)
		}
		if pb.ValidateModuleName(module) != nil {
			return fmt.Errorf("invalid module %q for managed VIP %q", module, address)
		}
	}
	return nil
}

// NewOperator uses the local gateway's boot clock and mutual TLS.
func NewOperator(config *Config, opts ...Option) (operator.Runnable, error) {
	if err := validateManaged(config); err != nil {
		return nil, err
	}
	needsSocket := config.ManageInventory || len(config.Managed) != 0
	if !config.ManageParents {
		return nil, errors.New("managed VIPs require manage_parents for policy confirmation")
	}
	if needsSocket && config.Socket == "" || config.Gateway.TLS == nil || len(config.Gateway.TLS.KeyPairs) == 0 ||
		config.GrowPercent == 0 || config.GrowPercent > 100 || config.Interval < time.Millisecond || config.Timeout < time.Millisecond || config.Lease > time.Hour || config.Lease <= config.Interval || config.Timeout >= config.Lease-config.Interval {
		return nil, errors.New("invalid L3B operator configuration")
	}
	if err := config.Quorum.Validate(); err != nil {
		return nil, fmt.Errorf("invalid quorum policy: %w", err)
	}
	if config.ManageInventory {
		if !config.ManageParents || len(config.Bindings) != 0 || len(config.Quorum.Weights) != 0 || len(config.Quorum.Dynamic) != 0 {
			return nil, errIncomplete
		}
	} else if len(config.Managed) != len(config.Bindings) {
		return nil, errIncomplete
	}
	modules := map[string]string{}
	for address, module := range config.Managed {
		identity := config.Bindings[address]
		if !config.ManageInventory && (!validID(identity.Module) || len(identity.Services) == 0 || modules[module] != "" && modules[module] != identity.Module) {
			return nil, errIncomplete
		}
		modules[module] = identity.Module
		for name, id := range identity.Services {
			if !serviceName.MatchString(name) || !validID(id) {
				return nil, errIncomplete
			}
		}
	}
	connection, err := operator.DialGatewayWith(config.Gateway, []grpc.DialOption{
		grpc.WithDefaultCallOptions(grpc.MaxCallRecvMsgSize(256 << 20)),
	})
	if err != nil {
		return nil, err
	}
	m := NewProcess(config, pb.NewL3BServiceClient(connection), opts...)
	m.connection = connection
	return m, nil
}

func (m *process) Close() error {
	if m.connection == nil {
		return nil
	}
	return m.connection.Close()
}

func (m *process) canWithdraw() bool {
	return m.config.Socket != "" && m.config.Timeout > 0
}

func (m *process) Run(ctx context.Context) (failure error) {
	if m.config == nil || m.client == nil && (m.config.ManageParents || len(m.config.Managed) != 0) {
		return errIncomplete
	}
	if len(m.config.Managed) != 0 && !m.canWithdraw() {
		return errors.New("managed VIPs require a withdrawal socket and positive timeout")
	}
	release, err := m.Claim()
	if err != nil {
		return err
	}
	defer func() { failure = errors.Join(failure, release()) }()
	routes := maps.Clone(m.state.Routes)
	confirmed := make(chan string, len(routes)-len(m.config.Managed))
	// Retired routes drain independently of the current managed set.
	var pending atomic.Int64
	pending.Store(int64(len(m.config.Managed)))
	ready := make(chan struct{})
	arrive := func() <-chan struct{} {
		if pending.Add(-1) == 0 {
			close(ready)
		}
		return ready
	}
	group, ctx := errgroup.WithContext(ctx)
	if m.config.ManageParents {
		group.Go(func() error { return m.reconcileParents(ctx) })
	}
	for address := range routes {
		vip := netip.MustParseAddr(address)
		module := m.config.Managed[address]
		group.Go(func() error {
			loop := m.NewVIPLoop(vip, module, NewRouteController(netip.PrefixFrom(vip, vip.BitLen()).String()))
			loop.UseParentReconciler(m.config.ManageParents)
			return loop.Run(ctx, confirmed, arrive)
		})
	}
	return group.Wait()
}

// withdrawAll runs only after a durable takeover that cannot admit the new set.
func (m *process) withdrawAll(routes map[string]bool) error {
	var group errgroup.Group
	confirmed := make(chan string, len(m.state.Routes))
	for address := range routes {
		group.Go(func() error {
			vip := netip.MustParseAddr(address)
			route := NewRouteController(netip.PrefixFrom(vip, vip.BitLen()).String())
			loop := m.NewVIPLoop(vip, "", route)
			var err error
			for range 2 {
				err = loop.Step(context.Background(), RouteInput{Emergency: true})
				if err == nil && !route.WithdrawalPending() {
					if _, managed := m.config.Managed[address]; !managed {
						confirmed <- address
					}
					return nil
				}
			}
			return errors.Join(errIncomplete, err)
		})
	}
	err := group.Wait()
	close(confirmed)
	return errors.Join(err, m.retireRoutes(confirmed))
}

// Each former VIP queues one ACK. The next writer persists all queued ACKs.
func (m *process) retireRoutes(confirmed <-chan string) error {
	m.checkpoint <- struct{}{}
	defer func() { <-m.checkpoint }()
	count := len(confirmed)
	if count == 0 {
		return nil
	}
	previous := m.state.Routes
	m.state.Routes = maps.Clone(previous)
	for range count {
		delete(m.state.Routes, <-confirmed)
	}
	if err := m.SaveCheckpoint(); err != nil {
		m.state.Routes = previous
		return err
	}
	return nil
}

type intent struct {
	previous uint64
	version  uint64
	digest   [32]byte
}

func NewIntent(previous, version uint64, digest [32]byte) intent {
	return intent{previous, version, digest}
}

func (m intent) Version() uint64  { return m.version }
func (m intent) Digest() [32]byte { return m.digest }

func readBounded(path string, limit int64) ([]byte, error) {
	file, err := os.OpenFile(path, os.O_RDONLY|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	defer file.Close()
	info, err := file.Stat()
	if err != nil {
		return nil, err
	}
	if !info.Mode().IsRegular() {
		return nil, fmt.Errorf("%s: expected a regular file", path)
	}
	data, err := io.ReadAll(io.LimitReader(file, limit+1))
	if err != nil {
		return nil, err
	}
	if len(data) == 0 || int64(len(data)) > limit {
		return nil, errIncomplete
	}
	return data, nil
}

func (m *Config) Snapshot() (*ServicesSnapshot, intent, error) {
	snapshot, stamp, err := publishedSnapshot(m.Services)
	if err != nil {
		return nil, intent{}, err
	}
	if m.ManageParents != (snapshot.Parents != nil) || m.ManageInventory != snapshot.HasInventory() {
		return nil, intent{}, errIncomplete
	}
	if m.ManageInventory {
		allowed := map[string]bool{}
		for _, name := range m.Managed {
			allowed[name] = true
		}
		for name, module := range snapshot.Modules() {
			if !allowed[name] {
				return nil, intent{}, errIncomplete
			}
			for _, member := range module.Order {
				vip, _ := netip.AddrFromSlice(snapshot.VirtualServices()[member].Descriptor.Key.Vip)
				if m.Managed[vip.String()] != name {
					return nil, intent{}, errIncomplete
				}
			}
		}
		return snapshot, stamp, nil
	}
	seenModules := map[string]bool{}
	for _, row := range snapshot.Services {
		if seenModules[row.Module] && len(row.BindingOrder) == 0 {
			return nil, intent{}, fmt.Errorf("shared module %q requires binding_order: %w", row.Module, errIncomplete)
		}
		seenModules[row.Module] = true
		identity := m.Bindings[row.VIP.String()]
		if m.Managed[row.VIP.String()] != row.Module || len(row.VirtualServices) != len(identity.Services) {
			return nil, intent{}, errIncomplete
		}
		for _, name := range row.VirtualServices {
			if identity.Services[name] == "" {
				return nil, intent{}, errIncomplete
			}
		}
	}
	return snapshot, stamp, nil
}

type vipLoop struct {
	*process
	vip              netip.Addr
	module           string
	route            *RouteController
	quorum           Quorum
	parentReconciler bool
}

func (m *vipLoop) UseParentReconciler(enabled bool) { m.parentReconciler = enabled }

func (m *process) SetAdvertised(vip netip.Addr, active bool) {
	m.routesMu.Lock()
	defer m.routesMu.Unlock()
	if active {
		m.advertised[vip] = true
	} else {
		delete(m.advertised, vip)
	}
}

func (m *process) Advertised(vip netip.Addr) bool {
	m.routesMu.Lock()
	defer m.routesMu.Unlock()
	return m.advertised[vip]
}

func BootTime() (time.Duration, error) {
	// Admission and issuance may occur within the same millisecond.
	var now unix.Timespec
	if err := unix.ClockGettime(unix.CLOCK_BOOTTIME, &now); err != nil || now.Sec < 0 || now.Sec > (math.MaxInt64-now.Nsec)/1_000_000_000 {
		return 0, errIncomplete
	}
	return time.Duration(now.Nano()), nil
}

func (m *vipLoop) send(ctx context.Context, command RouteCommand) error {
	ctx, cancel := context.WithTimeout(ctx, m.config.Timeout)
	defer cancel()
	var dialer net.Dialer
	connection, err := dialer.DialContext(ctx, "unix", m.config.Socket)
	// A full Unix accept queue refused the connection before any command.
	for delay := time.Millisecond; command.Action == "withdraw" && errors.Is(err, unix.EAGAIN); delay = min(2*delay, 64*time.Millisecond) {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(delay):
		}
		connection, err = dialer.DialContext(ctx, "unix", m.config.Socket)
	}
	if err != nil {
		return err
	}
	defer connection.Close()
	stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer stop()
	deadline, _ := ctx.Deadline()
	if err := connection.SetDeadline(deadline); err != nil {
		return err
	}
	if command.Action != "withdraw" {
		now, err := BootTime()
		if err != nil || now >= command.Until {
			return errIncomplete
		}
	}
	if err := json.NewEncoder(connection).Encode(command); err != nil {
		return err
	}
	if command.Action == "withdraw" {
		// A single canonical reply and EOF rule out duplicate fields and trailing frames.
		confirmed, err := io.ReadAll(io.LimitReader(connection, 4097))
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, os.ErrDeadlineExceeded) || !time.Now().Before(deadline) {
			return context.DeadlineExceeded
		}
		if err != nil {
			return err
		}
		wanted, err := json.Marshal(command.WithdrawalID)
		if err != nil || len(confirmed) > 4096 || !bytes.Equal(bytes.TrimSpace(confirmed), wanted) {
			return errIncomplete
		}
	}
	return nil
}

func (m *vipLoop) Step(ctx context.Context, input RouteInput) error {
	return m.stepWithRelease(ctx, input, nil)
}

func (m *vipLoop) stepWithRelease(ctx context.Context, input RouteInput, release func()) error {
	now, err := BootTime()
	if err != nil {
		input = RouteInput{Emergency: true}
		now = m.route.LastTick()
	}
	input.Now, input.Owner = now, m.config.Owner
	var confirmation *WithdrawalID
	err = m.route.Step(input, func(command RouteCommand) error {
		// A failed send may already have reached the receiver. The VIP loop owns retries.
		if m.config.ManageInventory {
			m.SetAdvertised(m.vip, command.Action != "withdraw")
		}
		if command.Action == "withdraw" && release != nil {
			release()
		}
		if err := m.send(ctx, command); err != nil {
			return err
		}
		if command.Action == "withdraw" {
			confirmation = &command.WithdrawalID
		}
		return nil
	})
	if err != nil || confirmation == nil {
		return err
	}
	now, err = BootTime()
	if err != nil {
		return err
	}
	return m.route.Step(RouteInput{Now: now, Owner: m.config.Owner, Confirmed: confirmation}, func(RouteCommand) error { return errIncomplete })
}

func (m *vipLoop) Run(ctx context.Context, confirmed chan string, arrive func() <-chan struct{}) (failure error) {
	defer func() {
		if err := m.Step(context.WithoutCancel(ctx), RouteInput{Emergency: true}); err != nil {
			m.log.Error("withdrawal failed on shutdown", zap.Error(err))
			failure = errors.Join(failure, err)
		}
	}()
	for ctx.Err() == nil {
		err := m.Step(ctx, RouteInput{})
		if errors.Is(err, errOwnerExhausted) {
			return err
		}
		if err == nil && !m.route.WithdrawalPending() {
			if m.module == "" {
				// No configuration or serving RPC is valid for a withdrawn former VIP.
				confirmed <- m.vip.String()
				return m.retireRoutes(confirmed)
			}
			if arrive != nil {
				select {
				case <-arrive():
					arrive = nil
				case <-ctx.Done():
					return nil
				}
			}
			err = m.Cycle(ctx)
		}
		if err != nil {
			m.log.Warn("vip reconciliation failed", zap.String("vip", m.vip.String()), zap.Error(err))
		}
		wait := m.config.Interval
		if m.route.LeaseUntil() != 0 {
			now, err := BootTime()
			if err != nil {
				wait = 0
			} else {
				wait = min(wait, m.route.LeaseUntil()-now)
			}
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(wait):
		}
	}
	return nil
}

func (m *vipLoop) Cycle(parent context.Context) error {
	now, err := BootTime()
	if err != nil {
		return m.Step(parent, RouteInput{Emergency: true})
	}
	budget := m.config.Timeout
	if m.route.LeaseUntil() != 0 {
		budget = min(budget, m.route.LeaseUntil()-now)
	}
	ctx, cancel := m.readContext(parent, budget)
	defer cancel()
	// A sibling can change the module during collection. Re-read all evidence
	// under the original lease deadline, including on an inconsistent read.
	for attempt := 0; ; attempt++ {
		prior := m.quorum.Snapshot()
		err := m.observeCycle(parent, ctx)
		if errors.Is(err, errWriterChanged) || errors.Is(err, errPolicyPending) || ctx.Err() != nil {
			m.quorum.Restore(prior)
		}
		if err != nil && ctx.Err() != nil && m.route.LeaseUntil() != 0 {
			return errors.Join(err, ctx.Err(), m.Step(parent, RouteInput{Emergency: true}))
		}
		if !errors.Is(err, errWriterChanged) || attempt == 2 || ctx.Err() != nil {
			return err
		}
	}
}

var errWriterChanged = errors.New("module changed during observation")

func (m *vipLoop) observeCycle(parent, ctx context.Context) error {
	writer := m.writers[m.module]
	if writer == nil {
		return errIncomplete
	}
	virtual := writer.Virtual[m.vip.String()]
	var serviceEpoch uint64
	if virtual != nil {
		serviceEpoch = virtual.Epoch.Load()
	}
	epoch := writer.Epoch.Load()
	held, writing, heldVirtual := false, false, false
	acquire := func() error {
		select {
		case writer.Gate <- struct{}{}:
			held = true
		case <-ctx.Done():
			return ctx.Err()
		}
		if writer.Epoch.Load() != epoch {
			return errWriterChanged
		}
		return ctx.Err()
	}
	// A VIP edit preserves its siblings. Serialize mutations with inventory,
	// but leave the announcement gate available during the RPC.
	beginMutation := func() error {
		if writer.Epoch.Load() != epoch || (virtual != nil && virtual.Epoch.Load() != serviceEpoch) {
			<-writer.Mutations
			return errWriterChanged
		}
		writing = true
		return nil
	}
	beforeWrite := func() error {
		select {
		case writer.Mutations <- struct{}{}:
			return beginMutation()
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	// Growth is optional. A sibling mutation must not consume the renewal budget.
	beforeGrowth := func() error {
		select {
		case writer.Mutations <- struct{}{}:
			return beginMutation()
		default:
			return unix.EBUSY
		}
	}
	afterWrite := func() {
		epoch = writer.Epoch.Add(1)
		writing = false
		<-writer.Mutations
	}
	lock, err := LockIntent(m.config.Services)
	if err != nil {
		return err
	}
	release := sync.OnceFunc(func() {
		_ = lock.Close()
		if writing {
			afterWrite()
		}
		if held {
			<-writer.Gate
		}
		if heldVirtual {
			<-virtual.Gate
		}
	})
	defer release()
	snapshot, stamp, err := m.config.Snapshot()
	if err != nil {
		return err
	}
	if err := m.acceptIntent(ctx, stamp); err != nil {
		return err
	}
	current := func() bool {
		_, latest, err := m.config.Snapshot()
		return ctx.Err() == nil && err == nil && latest == stamp && sameFile(lock) && m.acceptIntent(ctx, stamp) == nil
	}
	identity := m.config.Bindings[m.vip.String()]
	policy := m.config.Quorum
	if m.config.ManageInventory {
		select {
		case m.checkpoint <- struct{}{}:
		default:
			return errIncomplete
		}
		identity.Module = hex.EncodeToString(m.state.Modules[m.module])
		<-m.checkpoint
		if identity.Module == "" {
			m.quorum = Quorum{}
			if _, present := snapshot.Modules()[m.module]; !present && m.route.LeaseUntil() == 0 {
				return nil
			}
			return errIncomplete
		}
	}
	for _, row := range snapshot.Services {
		if row.VIP != m.vip {
			continue
		}
		m.quorum.ObserveMembership(row.VirtualServices)
		// Establish the generation barrier before collecting any evidence.
		withdrawn := false
		if err := m.stepWithRelease(parent, RouteInput{Admitted: true, Generation: stamp.Version()}, func() {
			withdrawn = true
			release()
		}); err != nil || withdrawn {
			return err
		}
		clock := func() uint64 {
			value, err := l3bshm.MonotonicMillis()
			if err != nil {
				return math.MaxUint64
			}
			return value
		}
		var target ServingTarget
		stage := "inventory"
		if m.config.ManageInventory {
			identity, policy, err = m.Projection(ctx, snapshot, row)
			if errors.Is(err, ErrCheckpointBusy) {
				return err
			}
			if m.route.LeaseUntil() != 0 {
				identity.ApplyTransition(&row)
			}
		}
		// A neighbour can publish twice: opening its stream and sending its first view.
		// Share the original deadline and retry budget across all status reads.
		retries := 2
		retryPublication := func(err error) bool {
			if retries == 0 || !(errors.Is(err, errPublicationChanged) || errors.Is(err, pb.ErrPublicationChanged)) ||
				m.route.LeaseUntil() == 0 || !current() {
				return false
			}
			retries--
			return true
		}
		if err == nil {
			stage = "serving target"
			target, err = ReadServingTarget(ctx, m.client, row)
			for retryPublication(err) {
				target, err = ReadServingTarget(ctx, m.client, row)
			}
			if err == nil && !identity.MatchesModuleToken(target.ModuleToken) {
				err = errModuleChanged
			}
		}
		checkPolicy := func(target ServingTarget, workers map[string]bool, cohort []byte) error {
			return checkPolicies(ctx, m.client, lock, m.config.Services, snapshot, stamp, target, workers, cohort)
		}
		if errors.Is(err, errUnbound) {
			if m.route.LeaseUntil() != 0 {
				// Confirm the old group's withdrawal before publishing its replacement.
				incarnation, decodeErr := hex.DecodeString(identity.Module)
				if decodeErr != nil {
					return decodeErr
				}
				if _, failure := excludeVIPOnce(ctx, m.client, &pb.ObjectRef{Name: m.module, Incarnation: incarnation}, m.vip, current, beforeWrite, afterWrite); failure != nil {
					return failure
				}
				release()
				return m.Step(parent, RouteInput{Emergency: true})
			}
			stage = "readmission"
			target, err = readmitVIPOnce(ctx, m.client, row, identity, &m.quorum, policy, clock, current, checkPolicy, beforeWrite, afterWrite)
			if failure := lockEvidence(lock, unix.F_UNLCK); failure != nil {
				return failure
			}
		}
		if err == nil && !identity.Matches(target) {
			err = errIncomplete
		}
		refresh := func() error {
			fresh, failure := ReadServingTarget(ctx, m.client, row)
			if failure != nil {
				return failure
			}
			if !bytes.Equal(target.ModuleToken, fresh.ModuleToken) {
				return errModuleChanged
			}
			if !identity.Matches(fresh) || !target.SameContributors(fresh) {
				return errIncomplete
			}
			target = fresh
			return nil
		}
		if err == nil {
			grown, failure := m.growSessions(ctx, &target, &identity, current, beforeGrowth, afterWrite)
			if failure != nil {
				return failure
			}
			if grown {
				stage = "post-growth serving target"
				err = refresh()
				for retryPublication(err) {
					err = refresh()
				}
			}
		}
		if err == nil {
			var deadline uint64
			stage = "quorum"
			check := func() (uint64, error) {
				var pending error
				target.CheckPolicy = func(target ServingTarget, workers map[string]bool, cohort []byte) error {
					err := checkPolicy(target, workers, cohort)
					if errors.Is(err, errPolicyPending) {
						pending = err
						return nil
					}
					return err
				}
				until, err := m.quorum.Check(ctx, m.client, target, policy, clock)
				if err != nil {
					return 0, err
				}
				return until, pending
			}
			deadline, err = check()
			for retryPublication(err) {
				if err = refresh(); err == nil {
					deadline, err = check()
				}
			}
			// A neighbour's update may precede the ACL result. Never extend the old lease.
			if errors.Is(err, errPolicyPending) {
				return err
			}
			if err == nil {
				if virtual != nil {
					select {
					case virtual.Gate <- struct{}{}:
						heldVirtual = true
					case <-ctx.Done():
						return ctx.Err()
					}
					if virtual.Epoch.Load() != serviceEpoch {
						return errWriterChanged
					}
				}
				if failure := acquire(); failure != nil {
					return failure
				}
			}
			if err == nil && current() && ctx.Err() == nil {
				// Check live health during removal, but never extend a lease on the old order.
				if row.HasRetiring() || identity.Reordering() {
					return nil
				}
				issued, err := BootTime()
				var ready *RouteReady
				if err == nil && issued <= math.MaxInt64-m.config.Lease && deadline <= math.MaxInt64/uint64(time.Millisecond) {
					ready = m.route.NextReady(stamp.Version(), issued, min(time.Duration(deadline)*time.Millisecond, issued+m.config.Lease))
				}
				if ready == nil {
					release()
					return m.Step(parent, RouteInput{Emergency: true})
				}
				return m.stepWithRelease(ctx, RouteInput{Ready: ready}, release)
			}
		}
		if err == nil {
			return errIncomplete
		}
		// A sibling's CAS can be visible before its RPC returns and advances Epoch.
		if errors.Is(err, errModuleChanged) && len(writer.Mutations) != 0 && !writing {
			return errWriterChanged
		}
		if errors.Is(err, errWriterChanged) {
			return err
		}
		if !held {
			if virtual != nil {
				select {
				case virtual.Gate <- struct{}{}:
					heldVirtual = true
				case <-ctx.Done():
					return ctx.Err()
				}
				if virtual.Epoch.Load() != serviceEpoch {
					return errWriterChanged
				}
			}
			if failure := acquire(); failure != nil {
				return failure
			}
		}
		release()
		return errors.Join(fmt.Errorf("%s (generation %d): %w", stage, stamp.Version(), err), m.Step(parent, RouteInput{Emergency: true}))
	}
	m.quorum = Quorum{}
	withdrawn := false
	if err := m.stepWithRelease(parent, RouteInput{Planned: true, Generation: stamp.Version()}, func() {
		withdrawn = true
		release()
	}); err != nil || withdrawn {
		return err
	}
	incarnation, err := hex.DecodeString(identity.Module)
	if err != nil {
		return err
	}
	_, err = excludeVIPOnce(ctx, m.client, &pb.ObjectRef{Name: m.module, Incarnation: incarnation}, m.vip, current, beforeWrite, afterWrite)
	if err != nil {
		return err
	}
	if err := acquire(); err != nil {
		return err
	}
	if !current() {
		return errIncomplete
	}
	release()
	return m.Step(parent, RouteInput{BlockPublished: true, Generation: stamp.Version()})
}

func (m *vipLoop) growSessions(ctx context.Context, target *ServingTarget, identity *BindingIdentity, current func() bool, beforeResize func() error, afterResize func()) (bool, error) {
	for idx, service := range target.Services {
		if !current() {
			return false, errIncomplete
		}
		grown, failure := autoGrowOnce(ctx, m.client, service.Ref, service.Token, m.config.GrowPercent, func() error {
			if err := beforeResize(); err != nil {
				return err
			}
			if !current() {
				afterResize()
				return errWriterChanged
			}
			return nil
		}, afterResize)
		if failure != nil {
			if errors.Is(failure, errWriterChanged) {
				return false, failure
			}
			m.log.Warn("session growth failed", zap.Error(failure))
		}
		if grown != nil {
			// Only the resized service may change token before renewal.
			target.Services[idx].Token = grown.Token
			if m.config.ManageInventory {
				identity.PinService(service.Ref.Name, hex.EncodeToString(grown.Incarnation), grown.Token)
			}
			return true, nil
		}
	}
	return false, nil
}
