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
	Logging         logging.Config             `yaml:"logging"`
	ManageInventory bool                       `yaml:"manage_inventory"`
	ManageParents   bool                       `yaml:"manage_parents"`
	Gateway         operator.GatewayConfig     `yaml:"gateway"`
	Owner           uint64                     `yaml:"owner"`
	Services        string                     `yaml:"services"`
	Socket          string                     `yaml:"socket"`
	Managed         map[string]string          `yaml:"managed"`
	Bindings        map[string]BindingIdentity `yaml:"bindings"`
	Quorum          QuorumPolicy               `yaml:"quorum"`
	Interval        time.Duration              `yaml:"interval"`
	Timeout         time.Duration              `yaml:"timeout"`
	Lease           time.Duration              `yaml:"lease"`
	GrowPercent     uint32                     `yaml:"grow_percent"`
}

func (m *Config) LoggingConfig() *logging.Config { return &m.Logging }

type process struct {
	beforeCycle func(string)
	witnessFile *os.File
	ownerFile   *os.File
	checksum    [32]byte
	failed      bool
	mu          sync.Mutex
	state       Checkpoint
	writers     map[string]chan struct{}
	advertised  map[netip.Addr]bool
	config      *Config
	connection  *grpc.ClientConn
	client      pb.L3BServiceClient
	log         *zap.Logger
}

type ProcessFixture struct {
	Config      *Config
	Client      pb.L3BServiceClient
	BeforeCycle func(string)
	Log         *zap.Logger
}

func (m ProcessFixture) New() *process {
	return &process{config: m.Config, client: m.Client, log: m.Log, beforeCycle: m.BeforeCycle, writers: newWriters(m.Config.Managed)}
}

func newWriters(managed map[string]string) map[string]chan struct{} {
	writers := map[string]chan struct{}{}
	for _, module := range managed {
		writers[module] = make(chan struct{}, 1)
	}
	return writers
}

func (m *process) NewVIPLoop(vip netip.Addr, module string, route *RouteController) *vipLoop {
	return &vipLoop{process: m, vip: vip, module: module, route: route}
}

func (m *process) Snapshot() (*ServicesSnapshot, intent, error) { return m.config.Snapshot() }

// NewOperator uses the local gateway's boot clock and mutual TLS.
func NewOperator(config *Config, log *zap.Logger) (operator.Runnable, error) {
	if config.Owner == 0 || config.Services == "" || config.Socket == "" || len(config.Managed) == 0 || config.Gateway.TLS == nil || len(config.Gateway.TLS.KeyPairs) == 0 ||
		config.GrowPercent == 0 || config.GrowPercent > 100 || config.Interval < time.Millisecond || config.Timeout < time.Millisecond || config.Lease > time.Hour || config.Lease <= config.Interval || config.Timeout >= config.Lease-config.Interval {
		return nil, errors.New("invalid L3B operator configuration")
	}
	if err := config.Quorum.validate(); err != nil {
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
		vip, err := netip.ParseAddr(address)
		if err != nil || vip.Is4In6() || vip.Zone() != "" || vip.String() != address || !serviceName.MatchString(module) {
			return nil, fmt.Errorf("invalid managed VIP %q", address)
		}
	}
	connection, err := operator.DialGateway(config.Gateway)
	if err != nil {
		return nil, err
	}
	return &process{config: config, connection: connection, client: pb.NewL3BServiceClient(connection), log: log}, nil
}

func (m *process) Close() error {
	if m.connection == nil {
		return nil
	}
	return m.connection.Close()
}

func (m *process) Run(ctx context.Context) error {
	lock, err := m.Claim()
	if err != nil {
		return err
	}
	defer lock.Close()
	defer m.witnessFile.Close()
	m.writers = newWriters(m.config.Managed)
	m.advertised = map[netip.Addr]bool{}
	routes := maps.Clone(m.state.Routes)
	confirmed := make(chan string, len(routes)-len(m.config.Managed))
	group, ctx := errgroup.WithContext(ctx)
	if m.config.ManageParents {
		group.Go(func() error { return m.reconcileParents(ctx) })
	}
	for address := range routes {
		vip := netip.MustParseAddr(address)
		module := m.config.Managed[address]
		group.Go(func() error {
			loop := vipLoop{process: m, vip: vip, module: module, route: NewRouteController(netip.PrefixFrom(vip, vip.BitLen()).String())}
			return loop.run(ctx, confirmed)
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
			loop := vipLoop{process: m, vip: vip, route: NewRouteController(netip.PrefixFrom(vip, vip.BitLen()).String())}
			var err error
			for range 2 {
				err = loop.step(context.Background(), RouteInput{Emergency: true})
				if err == nil && !loop.route.pending {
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
	m.mu.Lock()
	defer m.mu.Unlock()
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
	file, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer file.Close()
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
	if m.ManageParents != (snapshot.Parents != nil) || m.ManageInventory != (snapshot.modules != nil) {
		return nil, intent{}, errIncomplete
	}
	if m.ManageInventory {
		allowed := map[string]bool{}
		for _, name := range m.Managed {
			allowed[name] = true
		}
		for name, module := range snapshot.modules {
			if !allowed[name] {
				return nil, intent{}, errIncomplete
			}
			for _, member := range module.Order {
				vip, _ := netip.AddrFromSlice(snapshot.virtual[member].Descriptor.Key.Vip)
				if m.Managed[vip.String()] != name {
					return nil, intent{}, errIncomplete
				}
			}
		}
		return snapshot, stamp, nil
	}
	for _, row := range snapshot.Services {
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
	vip    netip.Addr
	module string
	route  *RouteController
	quorum Quorum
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

func (m *vipLoop) step(ctx context.Context, input RouteInput) error {
	return m.stepWithRelease(ctx, input, nil)
}

func (m *vipLoop) stepWithRelease(ctx context.Context, input RouteInput, release func()) error {
	now, err := BootTime()
	if err != nil {
		input = RouteInput{Emergency: true}
		now = m.route.last
	}
	input.Now, input.Owner = now, m.config.Owner
	var confirmation *WithdrawalID
	err = m.route.Step(input, func(command RouteCommand) error {
		// A failed send may already have reached the receiver. The VIP loop owns retries.
		if m.config.ManageInventory {
			m.mu.Lock()
			if command.Action == "withdraw" {
				delete(m.advertised, m.vip)
			} else {
				m.advertised[m.vip] = true
			}
			m.mu.Unlock()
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

func (m *vipLoop) run(ctx context.Context, confirmed chan string) (failure error) {
	defer func() {
		if err := m.step(context.WithoutCancel(ctx), RouteInput{Emergency: true}); err != nil {
			m.log.Error("withdrawal failed on shutdown", zap.Error(err))
			failure = errors.Join(failure, err)
		}
	}()
	for ctx.Err() == nil {
		err := m.step(ctx, RouteInput{})
		if errors.Is(err, errOwnerExhausted) {
			return err
		}
		if err == nil && !m.route.pending {
			if m.module == "" {
				// No configuration or serving RPC is valid for a withdrawn former VIP.
				confirmed <- m.vip.String()
				return m.retireRoutes(confirmed)
			}
			if m.beforeCycle != nil {
				m.beforeCycle(m.vip.String())
			}
			err = m.Cycle(ctx)
		}
		if err != nil {
			m.log.Warn("vip reconciliation failed", zap.String("vip", m.vip.String()), zap.Error(err))
		}
		wait := m.config.Interval
		if m.route.until != 0 {
			now, err := BootTime()
			if err != nil {
				wait = 0
			} else {
				wait = min(wait, m.route.until-now)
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
		return m.step(parent, RouteInput{Emergency: true})
	}
	budget := m.config.Timeout
	if m.route.until != 0 {
		budget = min(budget, m.route.until-now)
	}
	ctx, cancel := context.WithTimeout(parent, budget)
	defer cancel()
	writer := m.writers[m.module]
	select {
	case writer <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	lock, err := LockIntent(m.config.Services)
	if err != nil {
		<-writer
		return err
	}
	// An unresponsive receiver must not stall other VIPs or the snapshot writer.
	release := sync.OnceFunc(func() {
		_ = lock.Close()
		<-writer
	})
	defer release()
	snapshot, stamp, err := m.config.Snapshot()
	if err != nil {
		return err
	}
	if err := m.Accept(stamp); err != nil {
		return err
	}
	current := func() bool {
		_, latest, err := m.config.Snapshot()
		return ctx.Err() == nil && err == nil && latest == stamp && sameFile(lock) && m.Accept(stamp) == nil
	}
	identity := m.config.Bindings[m.vip.String()]
	policy := m.config.Quorum
	if m.config.ManageInventory {
		m.mu.Lock()
		identity.Module = hex.EncodeToString(m.state.Modules[m.module])
		m.mu.Unlock()
		if identity.Module == "" {
			if _, present := snapshot.modules[m.module]; !present && m.route.until == 0 {
				return nil
			}
			return errIncomplete
		}
	}
	for _, row := range snapshot.Services {
		if row.VIP != m.vip {
			continue
		}
		// Establish the generation barrier before collecting any evidence.
		withdrawn := false
		if err := m.stepWithRelease(parent, RouteInput{Admitted: true, Generation: stamp.version}, func() {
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
			identity, policy, err = m.projection(ctx, snapshot, row)
			if m.route.until != 0 {
				row.retiring = identity.retiring
				if identity.reordering {
					row.BindingOrder = nil
				}
			}
		}
		if err == nil {
			stage = "serving target"
			target, err = ReadServingTarget(ctx, m.client, row)
			if err == nil && identity.moduleToken != nil && !bytes.Equal(identity.moduleToken, target.ModuleToken) {
				err = errIncomplete
			}
		}
		if errors.Is(err, errUnbound) {
			if m.route.until != 0 {
				// Confirm the old group's withdrawal before publishing its replacement.
				incarnation, decodeErr := hex.DecodeString(identity.Module)
				if decodeErr != nil {
					return decodeErr
				}
				if _, failure := ExcludeVIPOnce(ctx, m.client, &pb.ObjectRef{Name: m.module, Incarnation: incarnation}, m.vip, current); failure != nil {
					return failure
				}
				release()
				return m.step(parent, RouteInput{Emergency: true})
			}
			stage = "readmission"
			target, err = ReadmitVIPOnce(ctx, m.client, row, identity, &m.quorum, policy, clock, current)
		}
		if err == nil && !identity.matches(target) {
			err = errIncomplete
		}
		if err == nil {
			for _, service := range target.Services {
				if !current() {
					return errIncomplete
				}
				grown, failure := AutoGrowOnce(ctx, m.client, service.Ref.Name, service.Ref.Incarnation, m.config.GrowPercent)
				if failure != nil {
					m.log.Warn("session growth failed", zap.Error(failure))
				}
				if grown != nil {
					return nil
				}
			}
			var deadline uint64
			stage = "quorum"
			deadline, err = m.quorum.Check(ctx, m.client, target, policy, clock)
			// A neighbour can publish within one status RPC or between two pages.
			changed := errors.Is(err, errPublicationChanged) || errors.Is(err, pb.ErrPublicationChanged)
			if changed && m.route.until != 0 && current() {
				fresh, failure := ReadServingTarget(ctx, m.client, row)
				if failure == nil && identity.matches(fresh) && bytes.Equal(target.ModuleToken, fresh.ModuleToken) && target.sameContributors(fresh) {
					deadline, err = m.quorum.Check(ctx, m.client, fresh, policy, clock)
				}
			}
			if err == nil && current() && ctx.Err() == nil {
				// Check live health during removal, but never extend a lease on the old order.
				if len(row.retiring) != 0 || identity.reordering {
					return nil
				}
				issued, err := BootTime()
				if err != nil || issued > math.MaxInt64-m.config.Lease || deadline > math.MaxInt64/uint64(time.Millisecond) || m.route.sequence == math.MaxUint64 {
					release()
					return m.step(parent, RouteInput{Emergency: true})
				}
				ready := &RouteReady{WithdrawalID: m.route.id, Generation: stamp.version, Sequence: m.route.sequence + 1, Issued: issued, Until: min(time.Duration(deadline)*time.Millisecond, issued+m.config.Lease)}
				return m.stepWithRelease(ctx, RouteInput{Ready: ready}, release)
			}
		}
		if err == nil {
			return errIncomplete
		}
		release()
		return errors.Join(fmt.Errorf("%s (generation %d): %w", stage, stamp.version, err), m.step(parent, RouteInput{Emergency: true}))
	}
	m.quorum = Quorum{}
	withdrawn := false
	if err := m.stepWithRelease(parent, RouteInput{Planned: true, Generation: stamp.version}, func() {
		withdrawn = true
		release()
	}); err != nil || withdrawn {
		return err
	}
	incarnation, err := hex.DecodeString(identity.Module)
	if err != nil {
		return err
	}
	_, err = ExcludeVIPOnce(ctx, m.client, &pb.ObjectRef{Name: m.module, Incarnation: incarnation}, m.vip, current)
	if err != nil {
		return err
	}
	release()
	return m.step(parent, RouteInput{BlockPublished: true, Generation: stamp.version})
}
