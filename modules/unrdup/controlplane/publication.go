package unrdup

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"errors"
	"slices"
	"sync/atomic"
	"unsafe"

	flatbuffers "github.com/google/flatbuffers/go"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
	fb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

const exportLimit = 4 << 20

var errBudget = status.Error(codes.Unavailable, "fanout budget unavailable")

func (m *backend) pin(ctx context.Context, write bool) (*zone.Generation, error) {
	generation, err := cpconfig.PinOwner(ctx, m.agent, write)
	if err != nil {
		if ctx.Err() != nil {
			return nil, status.FromContextError(ctx.Err()).Err()
		}
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	return generation, nil
}

func (m *backend) finish(ctx context.Context, generation *zone.Generation) {
	generation.ReleaseContext(ctx)
	defer cpconfig.DestroyReleasedContext(ctx, m.agent.Instance, m.agent.Agent)
	m.reclaim(ctx)
}

func (m *backend) reclaim(ctx context.Context) {
	batch := cpconfig.Retired(ctx, m.agent.Instance, m.agent.Agent, m.retired, nil)
	m.retired = slices.DeleteFunc(m.retired, func(module *layout.CpModule) bool { return unrdupshm.FreeBatch(batch, module) })
}

func (m *backend) candidate(name string, payload *unrdupconfig.Config, domain [32]byte) (*layout.UnrdupModuleConfig, error) {
	builder := flatbuffers.NewBuilder(256)
	builder.Finish((&fb.UpdateConfigRequestT{Config: fb.ConfigObject(payload)}).Pack(builder))
	data := builder.FinishedBytes()
	if len(data) > exportLimit {
		return nil, status.Error(codes.ResourceExhausted, "unrdup export too large")
	}
	module, err := unrdupshm.NewConfig(m.agent, name, *payload)
	if err != nil {
		return nil, crud.PublishError(name, err, unrdupshm.ErrInvalidService)
	}
	record := (*layout.UnrdupModuleConfig)(unsafe.Pointer(module))
	if len(data) > 0 {
		storage, ok := shmalloc.AllocArray[byte](&module.Entity.MemoryContext, uint64(len(data)))
		if !ok {
			m.retired = append(m.retired, module)
			return nil, status.Error(codes.ResourceExhausted, shmalloc.ErrNoMemory.Error())
		}
		copy(storage, data)
		record.AcceptedExport.Set(&storage[0])
		record.ExportSize = uint64(len(data))
	}
	record.Bound = 1
	record.ClockDomain = domain
	rand.Read(record.Revision[:])
	return record, nil
}

type transfer struct {
	Old, next *layout.UnrdupService
	Credit    uint64
}

func buckets(record *layout.UnrdupModuleConfig) []layout.UnrdupService {
	if record == nil {
		return nil
	}
	return unsafe.Slice(record.Services.Get(), record.ServiceCount)
}

// Match by projected service, never by position, VS or L3B module.
func transfers(previous, next *layout.UnrdupModuleConfig) []transfer {
	targets := map[[32]byte]*layout.UnrdupService{}
	for idx := range buckets(next) {
		service := &buckets(next)[idx]
		targets[service.Incarnation] = service
	}
	changes := make([]transfer, 0, len(buckets(previous)))
	for idx := range buckets(previous) {
		old := &buckets(previous)[idx]
		target := targets[old.Incarnation]
		changes = append(changes, transfer{Old: old, next: target})
	}
	return changes
}

func (m *transfer) TryLock() bool {
	return atomic.CompareAndSwapUint32(&m.Old.Locked, 0, 1)
}

func (m *transfer) Unlock() { atomic.StoreUint32(&m.Old.Locked, 0) }

func (m *transfer) Save() bool {
	return m.next == nil && m.Credit < uint64(m.Old.FanoutBurst)*1000
}

func (m *transfer) Install() {
	if m.next != nil {
		m.next.Credit = m.Credit
	}
}

func (m *transfer) Retire() { m.Old.Active = 0 }

func (m *transfer) Accrue(now uint64) error {
	old := m.Old
	capacity := uint64(old.FanoutBurst) * 1000
	rate := uint64(old.FanoutRate)
	if old.Active != 1 || old.LastMs > now || old.Credit > capacity || capacity == 0 || rate == 0 {
		return errBudget
	}
	m.Credit = (SavedBalance{old.Credit, old.LastMs, rate, capacity}).At(now)
	if m.next != nil {
		m.Credit = min(m.Credit, uint64(m.next.FanoutBurst)*1000)
	}
	return nil
}

// Removed VIPs keep earning credit at their last installed rate.
type SavedBalance struct {
	Credit, Last, Rate, Capacity uint64
}

func (m SavedBalance) At(now uint64) uint64 {
	if now <= m.Last {
		return m.Credit
	}
	if now-m.Last >= (m.Capacity-m.Credit+m.Rate-1)/m.Rate {
		return m.Capacity
	}
	return m.Credit + (now-m.Last)*m.Rate
}

const maxRetired = 131072

func (m *backend) checkIdentities(gen *zone.Generation, name string, payload *unrdupconfig.Config) error {
	if len(payload.Services) == 0 {
		return nil
	}
	wanted := map[[32]byte]bool{}
	for _, service := range payload.Services {
		wanted[service.Incarnation] = true
	}
	for _, entry := range gen.Modules() {
		if entry.Type != moduleType || entry.Name == name {
			continue
		}
		record := (*layout.UnrdupModuleConfig)(unsafe.Pointer(gen.LookupModule(moduleType, entry.Name)))
		if _, err := accepted(record); err != nil {
			return err
		}
		active := buckets(record)
		for idx := range active {
			if wanted[active[idx].Incarnation] {
				return status.Error(codes.FailedPrecondition, "projection already deployed")
			}
		}
	}
	return nil
}

// Apply replaces an entire deployment. A nil payload is permanent deletion.
func (m *backend) Apply(ctx context.Context, name string, payload *unrdupconfig.Config, expected []byte) ([]byte, error) {
	if err := m.writer.Acquire(ctx, 1); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	defer m.writer.Release(1)
	generation, err := m.pin(ctx, true)
	if err != nil {
		return nil, err
	}
	defer m.finish(ctx, generation)
	previous := (*layout.UnrdupModuleConfig)(unsafe.Pointer(generation.LookupModule(moduleType, name)))
	exists := previous != nil
	deleting := payload == nil
	if !exists && deleting {
		return nil, status.Error(codes.NotFound, "missing configuration")
	}
	if !exists && len(expected) != 0 || exists && !bytes.Equal(previous.Revision[:], expected) {
		return nil, status.Error(codes.Aborted, "revision changed")
	}
	identity, err := l3bshm.ClockDomain()
	if err != nil {
		return nil, errBudget
	}
	domain := sha256.Sum256([]byte(identity))
	if previous != nil {
		if _, err := accepted(previous); err != nil {
			return nil, err
		}
		if previous.ClockDomain != domain {
			return nil, errBudget
		}
	}
	var next *layout.UnrdupModuleConfig
	var revision []byte
	installed := false
	if !deleting {
		if err := unrdupshm.ValidateProjection(payload.Services); err != nil {
			return nil, status.Error(codes.InvalidArgument, err.Error())
		}
		if err := m.checkIdentities(generation, name, payload); err != nil {
			return nil, err
		}
		m.reclaim(ctx)
		next, err = m.candidate(name, payload, domain)
		if err != nil {
			return nil, err
		}
		defer func() {
			if !installed {
				m.retired = append(m.retired, &next.CpModule)
			}
		}()
		revision = bytes.Clone(next.Revision[:])
	}
	changes := transfers(previous, next)
	historySize := len(m.History)
	if historySize+len(changes) > maxRetired {
		now, err := l3bshm.MonotonicMillis()
		if err != nil {
			return nil, errBudget
		}
		for id, saved := range m.History {
			if saved.At(now) == saved.Capacity {
				delete(m.History, id)
				historySize--
			}
		}
		for idx := range buckets(next) {
			if _, ok := m.History[buckets(next)[idx].Incarnation]; ok {
				historySize--
			}
		}
	}
	locked := 0
	unlock := func() {
		for locked > 0 {
			locked--
			changes[locked].Unlock()
		}
	}
	var now uint64
	options := append(slices.Clone(m.options), cpconfig.WithLockContext(ctx), cpconfig.WithGenerationCheck(func(published, _ *layout.CpConfigGen) error {
		if published != generation.Gen || exists && !bytes.Equal(previous.Revision[:], expected) {
			return status.Error(codes.Aborted, "publication changed")
		}
		return nil
	}), cpconfig.WithInstallReservation(func() error {
		if err := ctx.Err(); err != nil {
			return status.FromContextError(err).Err()
		}
		for idx := range changes {
			if !changes[idx].TryLock() {
				return errBudget
			}
			locked++
		}
		var err error
		now, err = l3bshm.MonotonicMillis()
		if err != nil {
			return errBudget
		}
		for idx := range changes {
			change := &changes[idx]
			if err := change.Accrue(now); err != nil {
				return err
			}
			if change.Save() {
				historySize++
			}
		}
		if historySize > maxRetired {
			return status.Error(codes.ResourceExhausted, "retirement history full")
		}
		for idx := range buckets(next) {
			target := &buckets(next)[idx]
			if saved, ok := m.History[target.Incarnation]; ok {
				if credit := saved.At(now); credit < saved.Capacity {
					target.Credit = min(credit, uint64(target.FanoutBurst)*1000)
				}
			}
		}
		if err := ctx.Err(); err != nil {
			return status.FromContextError(err).Err()
		}
		return nil
	}, unlock), cpconfig.WithInstall(func() {
		for idx := range buckets(next) {
			buckets(next)[idx].LastMs = now
		}
		for idx := range changes {
			changes[idx].Install()
		}
	}), cpconfig.WithPublished(func() {
		for idx := range changes {
			changes[idx].Retire()
		}
		installed = true
	}))
	if deleting {
		err = cpconfig.DeleteModule(m.agent.Instance, moduleType, name, options...)
	} else if next.ServiceCount == 0 {
		err = cpconfig.UpdateModules(m.agent.Instance, []*layout.CpModule{&next.CpModule}, options...)
	} else {
		err = l3bshm.PublishLinked(ctx, m.agent, generation, &next.CpModule, options...)
		if errors.Is(err, cpconfig.ErrObjectReplaced) {
			return nil, status.Error(codes.Aborted, "publication changed")
		}
	}
	if err != nil {
		if errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded) {
			return nil, status.FromContextError(err).Err()
		}
		if _, ok := status.FromError(err); ok {
			return nil, err
		}
		if errors.Is(err, cpconfig.ErrSupersededOwner) {
			return nil, status.Error(codes.Unavailable, err.Error())
		}
		if deleting {
			return nil, crud.DeleteError(name, err)
		}
		return nil, crud.PublishError(name, err, unrdupshm.ErrInvalidService)
	}
	for idx := range buckets(next) {
		delete(m.History, buckets(next)[idx].Incarnation)
	}
	for _, change := range changes {
		old := change.Old
		capacity := uint64(old.FanoutBurst) * 1000
		if change.Save() {
			m.History[old.Incarnation] = SavedBalance{change.Credit, now, uint64(old.FanoutRate), capacity}
		}
	}
	if previous != nil && previous.CpModule.Entity.Agent.Get() == m.agent.Agent {
		m.retired = append(m.retired, &previous.CpModule)
	}
	return revision, nil
}
