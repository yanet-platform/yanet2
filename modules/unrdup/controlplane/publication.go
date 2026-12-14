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

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
	"github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

const exportLimit = 4 << 20

var errBudget = status.Error(codes.Unavailable, "fanout budget unavailable")

func (m *backend) pin(write bool) (*zone.Generation, error) {
	generation, err := m.agent.Instance.Pin()
	if err != nil {
		return nil, status.Error(codes.Unavailable, err.Error())
	}
	control := m.agent.Instance.Cp
	shm.LockSpin(&control.AgentLock.Locked)
	current := agent.IsCurrent(control, m.agent.Agent)
	if current && write {
		atomic.AddUint64(&m.agent.Agent.LoadedEntityCount, 1)
	}
	shm.UnlockSpin(&control.AgentLock.Locked)
	if !current {
		generation.Release()
		return nil, status.Error(codes.Unavailable, cpconfig.ErrSupersededOwner.Error())
	}
	return generation, nil
}

func (m *backend) finish(generation *zone.Generation) {
	generation.Release()
	defer cpconfig.DestroyReleased(m.agent.Agent)
	m.retired = slices.DeleteFunc(m.retired, func(module *layout.CpModule) bool { return unrdupshm.FreeConfig(module) == nil })
}

func (m *backend) candidate(name string, payload *ModuleConfig, domain [32]byte) (*layout.UnrdupModuleConfig, error) {
	data, err := proto.MarshalOptions{Deterministic: true}.Marshal(payload.ToProto())
	if err != nil || len(data) > exportLimit {
		return nil, status.Error(codes.ResourceExhausted, "unrdup export too large")
	}
	module, err := m.build(name, payload)
	if err != nil {
		return nil, crud.PublishError(name, err, unrdupshm.ErrInvalidService)
	}
	record := (*layout.UnrdupModuleConfig)(unsafe.Pointer(module))
	if len(data) > 0 {
		storage, ok := shmalloc.AllocArray[byte](&module.Entity.MemoryContext, uint64(len(data)))
		if !ok {
			if err := unrdupshm.FreeConfig(module); err != nil {
				return nil, status.Error(codes.Internal, err.Error())
			}
			return nil, status.Error(codes.ResourceExhausted, shmalloc.ErrNoMemory.Error())
		}
		copy(storage, data)
		record.AcceptedExport.Set(&storage[0])
		record.ExportSize = uint64(len(data))
	}
	record.ClockDomain = domain
	rand.Read(record.Revision[:])
	return record, nil
}

type transfer struct {
	old, next *layout.UnrdupService
	credit    uint64
}

func buckets(record *layout.UnrdupModuleConfig) []layout.UnrdupService {
	if record == nil {
		return nil
	}
	return unsafe.Slice(record.Services.Get(), record.ServiceCount)
}

// Match by projected service, never by position, VS or L3B module.
func transfers(previous, next *layout.UnrdupModuleConfig, retire [][]byte) ([]transfer, error) {
	targets := map[[32]byte]*layout.UnrdupService{}
	for idx := range buckets(next) {
		service := &buckets(next)[idx]
		targets[service.Incarnation] = service
	}
	retired := map[[32]byte]bool{}
	for _, id := range retire {
		if len(id) != 32 || retired[[32]byte(id)] {
			return nil, status.Error(codes.InvalidArgument, "invalid retirement")
		}
		retired[[32]byte(id)] = true
	}
	changes := make([]transfer, 0, len(buckets(previous)))
	for idx := range buckets(previous) {
		old := &buckets(previous)[idx]
		target := targets[old.Incarnation]
		if (target == nil) != retired[old.Incarnation] {
			return nil, status.Error(codes.FailedPrecondition, "retire must exactly identify removed services")
		}
		delete(retired, old.Incarnation)
		changes = append(changes, transfer{old: old, next: target})
	}
	if len(retired) > 0 {
		return nil, status.Error(codes.FailedPrecondition, "unknown retirement")
	}
	return changes, nil
}

func (m *transfer) TryLock() bool {
	return atomic.CompareAndSwapUint32(&m.old.Locked, 0, 1)
}

func (m *transfer) Unlock() { atomic.StoreUint32(&m.old.Locked, 0) }

func (m *transfer) Install() {
	if m.next != nil {
		m.next.Credit = m.credit
	}
}

func (m *transfer) Retire() { m.old.Active = 0 }

func (m *transfer) Accrue(now uint64) error {
	old := m.old
	capacity := uint64(old.FanoutBurst) * 1000
	rate := uint64(old.FanoutRate)
	if old.Active != 1 || old.LastMs > now || old.Credit > capacity || capacity == 0 || rate == 0 {
		return errBudget
	}
	elapsed, gap := now-old.LastMs, capacity-old.Credit
	m.credit = capacity
	if elapsed < (gap+rate-1)/rate {
		m.credit = old.Credit + elapsed*rate
	}
	if m.next != nil {
		m.credit = min(m.credit, uint64(m.next.FanoutBurst)*1000)
	}
	return nil
}

// Keep retirement history in the same generation as the balances. Never
// evict older identities to make room for a new one.
const maxRetired = exportLimit / 32

func history(record *layout.UnrdupModuleConfig) [][32]byte {
	if record == nil {
		return nil
	}
	return unsafe.Slice((*[32]byte)(unsafe.Pointer(record.RetiredIds.Get())), record.RetiredCount)
}

func carryHistory(previous, next *layout.UnrdupModuleConfig, retire [][]byte) error {
	old := history(previous)
	count := len(old) + len(retire)
	if count == 0 {
		return nil
	}
	if count > maxRetired {
		return status.Error(codes.ResourceExhausted, "retirement history full")
	}
	ids, ok := shmalloc.AllocArray[[32]byte](&next.CpModule.Entity.MemoryContext, uint64(count))
	if !ok {
		return status.Error(codes.ResourceExhausted, shmalloc.ErrNoMemory.Error())
	}
	next.RetiredIds.Set(&ids[0][0])
	next.RetiredCount = uint64(count)
	copy(ids, old)
	for idx, id := range retire {
		ids[len(old)+idx] = [32]byte(id)
	}
	return nil
}

// An incarnation identifies one budget across all names in the instance.
func checkIdentities(gen *zone.Generation, name string, payload *ModuleConfig) error {
	if len(payload.Services) == 0 {
		return nil
	}
	wanted := map[[32]byte]bool{}
	for _, service := range payload.Services {
		wanted[service.Incarnation] = true
	}
	for _, entry := range gen.Modules() {
		if entry.Type != moduleType {
			continue
		}
		record := (*layout.UnrdupModuleConfig)(unsafe.Pointer(gen.LookupModule(moduleType, entry.Name)))
		if entry.Name != name {
			if _, err := accepted(record); err != nil {
				return err
			}
			for idx := range buckets(record) {
				if wanted[buckets(record)[idx].Incarnation] {
					return status.Error(codes.FailedPrecondition, "projection already deployed")
				}
			}
		}
		for _, id := range history(record) {
			if wanted[id] {
				return status.Error(codes.FailedPrecondition, "projection permanently retired")
			}
		}
	}
	return nil
}

// Apply replaces an entire deployment. A nil payload is permanent deletion.
func (m *backend) Apply(ctx context.Context, name string, payload *ModuleConfig, expected []byte, retire [][]byte) ([]byte, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}
	generation, err := m.pin(true)
	if err != nil {
		return nil, err
	}
	defer m.finish(generation)
	previous := (*layout.UnrdupModuleConfig)(unsafe.Pointer(generation.LookupModule(moduleType, name)))
	exists := previous != nil && previous.CpModule.Retired == 0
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
	if deleting {
		payload = &ModuleConfig{}
	}
	if err := unrdupshm.ValidateProjection(payload.Services); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}
	if err := checkIdentities(generation, name, payload); err != nil {
		return nil, err
	}
	next, err := m.candidate(name, payload, domain)
	if err != nil {
		return nil, err
	}
	installed := false
	defer func() {
		if !installed {
			m.retired = append(m.retired, &next.CpModule)
		}
	}()
	var revision []byte
	if deleting {
		next.CpModule.Retired = 1
	} else {
		revision = bytes.Clone(next.Revision[:])
	}
	changes, err := transfers(previous, next, retire)
	if err != nil {
		return nil, err
	}
	if err := carryHistory(previous, next, retire); err != nil {
		return nil, err
	}
	locked := 0
	unlock := func() {
		for locked > 0 {
			locked--
			changes[locked].Unlock()
		}
	}
	var now uint64
	options := append(slices.Clone(m.options), cpconfig.WithCurrentWriter(m.agent.Agent), cpconfig.WithGenerationCheck(func(published, _ *layout.CpConfigGen) error {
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
			if err := changes[idx].Accrue(now); err != nil {
				return err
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
	err = cpconfig.UpdateModules(m.agent.Instance, []*layout.CpModule{&next.CpModule}, options...)
	if err != nil {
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
	if previous != nil && previous.CpModule.Entity.Agent.Get() == m.agent.Agent {
		m.retired = append(m.retired, &previous.CpModule)
	}
	return revision, nil
}
