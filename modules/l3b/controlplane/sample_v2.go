package l3b

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"math"
	"math/big"
	"slices"
	"sync/atomic"
	"time"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/wlc"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

type adaptiveState struct {
	FailedTicket                                                uint64
	Pending                                                     *sampleContext
	input                                                       [32]byte
	inputPublication, publication, sample, confirmation, cohort []byte
	record                                                      *layout.L3bVirtualServiceObject
	weights                                                     map[string]uint32
	invalid                                                     uint8
	activationFailed                                            bool
	until                                                       uint64
	selector                                                    *wlc.Selector
	ringVersion, ringCount, ringCapacity                        uint32
	indexes                                                     *uint32
}

// UpdateRing advances a non-wrapping sequence even for an equal replacement.
func (m *adaptiveState) Matches(record *layout.L3bVirtualServiceObject, selector *wlc.Selector) bool {
	return m.MatchesRecord(record) && m.selector == selector
}

func (m *adaptiveState) MatchesRecord(record *layout.L3bVirtualServiceObject) bool {
	if m == nil || m.record != record || m.selector == nil {
		return false
	}
	ring := &record.VirtualService.RealRing
	return m.ringVersion&1 == 0 && m.ringCount == atomic.LoadUint32(&ring.Count) && m.ringCapacity == ring.Capacity && m.indexes == ring.ServerIndexes.Get() && m.ringVersion == atomic.LoadUint32(&ring.Sequence)
}

func (m *adaptiveState) MatchesInput(view *virtualView, now uint64) bool {
	return view.AcceptsInput(m.input, now)
}

func (m *adaptiveState) CheckDeadline() error {
	if m.until == 0 {
		return nil
	}
	now, err := objectshm.MonotonicMillis()
	if err != nil {
		return err
	}
	if now >= m.until {
		return errIncomplete
	}
	return nil
}

// wlcInput excludes authored order, metadata and changes of requested power
// that preserve the effective power.
func (m *virtualView) wlcInput(now uint64) [32]byte {
	power := m.power
	if power == 0 {
		power = 10
	}
	encoded := binary.BigEndian.AppendUint32(nil, power)
	// The export sorts states by their full keys.
	for idx, state := range m.states {
		if *state.AdminEnabled && state.ConfiguredWeight != 0 && m.deadlines[idx] > now {
			encoded = append(encoded, selectorIdentity(state.Real)...)
			encoded = binary.BigEndian.AppendUint32(encoded, state.ConfiguredWeight)
		}
	}
	return sha256.Sum256(encoded)
}

var errIncomplete = errors.New("incomplete WLC observation")
var errSampleObsolete = errors.New("WLC generation replaced")
var errSamplePending = errors.New("WLC sample still running")
var errSampleBusy = errors.New("previous WLC request still active")

// The generation pin protects the contexts; the table's links can still move.
type sampleContext struct {
	ownerHeld            bool
	Ticket, GenerationID uint64
	owner                *agent.Agent
	Generation           *layout.CpConfigGen
	prior                *adaptiveState
	workers              []*layout.DpWorker
	cohort               []byte
	roots                []*layout.ConfigGenEctx
	entries              []*layout.ObjectEctx
	index                uint64
	slots                []layout.L3bSample
	table                *layout.L3bSessionTableObject
	front, back          *layout.Fwmap
	frontSize, backSize  uint32
}

// Every worker must resolve the same one-based notification to this object.
func sampleEntry(root *layout.ConfigGenEctx, index uint64, idx int, object *layout.CpObject) *layout.ObjectEctx {
	if root == nil || index == 0 || index > root.ObjectCount || root.Objects.IsNil() {
		return nil
	}
	entry := unsafe.Slice(root.Objects.Get(), root.ObjectCount)[index-1].Get()
	if entry == nil || entry.WorkerIdx != uint64(idx) || entry.CpObject.Get() != object {
		return nil
	}
	return entry
}

// Status checks the current bindings. A collection also pins their identities.
func sampleIndex(generation *layout.CpConfigGen, record *layout.L3bVirtualServiceObject, entries []*layout.ObjectEctx) uint64 {
	if record.SampleCount == 0 || uint64(record.SampleCount) != generation.ConfigGenEctxCount ||
		record.Samples.IsNil() || generation.ConfigGenEctxs.IsNil() {
		return 0
	}
	var index uint64
	roots := unsafe.Slice(generation.ConfigGenEctxs.Get(), generation.ConfigGenEctxCount)
	for idx := range roots {
		root := roots[idx].Get()
		if root == nil || root.Objects.IsNil() || root.ObjectCount != generation.ObjectRegistry.EntityRegistry.Registry.Capacity {
			return 0
		}
		if idx == 0 {
			objects := unsafe.Slice(root.Objects.Get(), root.ObjectCount)
			for position := range objects {
				if entry := objects[position].Get(); entry != nil && entry.CpObject.Get() == &record.CpObject {
					index = uint64(position) + 1
					break
				}
			}
		}
		entry := sampleEntry(root, index, idx, &record.CpObject)
		if entry == nil {
			return 0
		}
		if entries != nil {
			entries[idx] = entry
		}
	}
	return index
}

func (m *sampleContext) Capture(ctx context.Context, owner *agent.Agent, generation *layout.CpConfigGen, prior *adaptiveState, frontSize uint32) error {
	dp := owner.Instance.Dp
	table := prior.Record().VirtualService.SessionTable.Get()
	if table == nil || table.WorkerCount == 0 || uint64(table.WorkerCount) != dp.WorkerCount ||
		uint64(prior.Record().SampleCount) != dp.WorkerCount {
		return errIncomplete
	}
	front := table.Table.Head.Load()
	if !validSessionLayers(table, front, dp.WorkerCount, frontSize) {
		return errIncomplete
	}
	*m = sampleContext{owner: owner, Generation: generation, prior: prior, table: table, front: front, back: front.Next.Load(),
		frontSize: frontSize, entries: make([]*layout.ObjectEctx, dp.WorkerCount),
		workers: make([]*layout.DpWorker, dp.WorkerCount), roots: make([]*layout.ConfigGenEctx, dp.WorkerCount)}
	if m.back != nil {
		m.backSize = m.back.IndexSize
	}
	m.index = sampleIndex(generation, prior.Record(), m.entries)
	if m.index == 0 {
		return errIncomplete
	}
	m.slots = unsafe.Slice(prior.Record().Samples.Get(), prior.Record().SampleCount)
	cohort := sha256.New()
	adoption := zone.WorkerAdoption(dp, generation, func(idx int, worker *layout.DpWorker, _ zone.Adoption) {
		m.workers[idx], m.roots[idx] = worker, worker.ConfigGenEctx.Load()
		identity := workerIdentity(dp, idx, worker)
		cohort.Write(identity[:])
	})
	if adoption != zone.WorkersAdopted {
		return errIncomplete
	}
	m.cohort = cohort.Sum(nil)
	return m.Check(ctx)
}

// Installation already holds GenLock. Never wait for the opposite lock order.
func (m *sampleContext) ReserveOwner() error {
	control := m.owner.Instance.Cp
	if !atomic.CompareAndSwapUint32(&control.AgentLock.Locked, 0, 1) {
		return errIncomplete
	}
	m.ownerHeld = true
	if !agent.IsCurrent(control, m.owner.Agent) {
		return errIncomplete
	}
	return nil
}

func (m *sampleContext) ReleaseOwner() {
	if m.ownerHeld {
		m.ownerHeld = false
		shm.UnlockSpin(&m.owner.Instance.Cp.AgentLock.Locked)
	}
}

func (m *sampleContext) CheckLocked() error {
	control, dp := m.owner.Instance.Cp, m.owner.Instance.Dp
	if control.CpConfigGen.Load() != m.Generation ||
		!m.prior.RingCurrent() || m.prior.Record().VirtualService.SessionTable.Get() != m.table ||
		m.table.Table.Head.Load() != m.front || m.front.Next.Load() != m.back || m.front.IndexSize != m.frontSize ||
		(m.back != nil && (m.back.IndexSize != m.backSize || m.back.Next.Load() != nil)) ||
		dp.WorkerCount != uint64(len(m.workers)) || m.Generation.ConfigGenEctxCount != dp.WorkerCount ||
		dp.Workers.IsNil() || m.Generation.ConfigGenEctxs.IsNil() || m.table.WorkerCursors.IsNil() || uint64(m.table.WorkerCount) != dp.WorkerCount ||
		uint64(m.prior.Record().SampleCount) != dp.WorkerCount || m.prior.Record().Samples.Get() != unsafe.SliceData(m.slots) {
		return errIncomplete
	}
	workers := unsafe.Slice(dp.Workers.Get(), dp.WorkerCount)
	roots := unsafe.Slice(m.Generation.ConfigGenEctxs.Get(), dp.WorkerCount)
	for idx := range workers {
		worker, root := workers[idx].Get(), roots[idx].Get()
		if worker != m.workers[idx] || root != m.roots[idx] || root == nil || root.CpConfigGen.Get() != m.Generation ||
			atomic.LoadUint64(&worker.Idx) != uint64(idx) || !zone.WorkerAdopted(dp, worker, root, m.Generation) ||
			root.ObjectCount != m.Generation.ObjectRegistry.EntityRegistry.Registry.Capacity ||
			sampleEntry(root, m.index, idx, &m.prior.Record().CpObject) != m.entries[idx] {
			return errIncomplete
		}
	}
	return nil
}

func lockSample(ctx context.Context, owner *agent.Agent) error {
	control := owner.Instance.Cp
	if err := ctx.Err(); err != nil {
		return err
	}
	if !atomic.CompareAndSwapUint32(&control.AgentLock.Locked, 0, 1) {
		return errIncomplete
	}
	if !agent.IsCurrent(control, owner.Agent) || !atomic.CompareAndSwapUint32(&control.GenLock.Locked, 0, 1) {
		shm.UnlockSpin(&control.AgentLock.Locked)
		return errIncomplete
	}
	return nil
}

func (m *sampleContext) Check(ctx context.Context) error {
	// Layer geometry is immutable. CheckLocked revalidates the linked pair.
	if m.table.Table.Head.Load() != m.front || !validSessionLayers(m.table, m.front, uint64(len(m.workers)), m.frontSize) {
		return errIncomplete
	}
	if err := lockSample(ctx, m.owner); err != nil {
		return err
	}
	defer shm.UnlockSpin(&m.owner.Instance.Cp.AgentLock.Locked)
	defer shm.UnlockSpin(&m.owner.Instance.Cp.GenLock.Locked)
	return m.CheckLocked()
}

// CollectSample issues a single generation-bound request to each worker.
// A canceled running writer keeps its slot until it publishes completion.
func (m *sampleContext) CollectSample(ctx context.Context, ticket uint64) ([]big.Int, error) {
	gen := m.Generation
	slots, index := m.slots, m.index
	m.Ticket, m.GenerationID = ticket, gen.Gen
	for idx, root := range m.roots {
		if atomic.LoadUint64(&root.PendingObject) != 0 {
			return nil, errSampleBusy
		}
		if prior := atomic.LoadUint64(&slots[idx].Ticket); prior != 0 && prior&3 < 2 {
			return nil, errSampleBusy
		}
	}
	// A running worker can still read another shard's keys. Reuse the
	// shared index only after every previous writer has finished.
	clear(unsafe.Slice(slots[0].Positions.Get(), 2*slots[0].Capacity))
	issued := 0
	defer func() {
		for idx := range issued {
			if atomic.CompareAndSwapUint64(&slots[idx].Ticket, ticket, ticket+3) {
				atomic.CompareAndSwapUint64(&m.roots[idx].PendingObject, index, 0)
			}
		}
	}()
	for idx := range slots {
		slots[idx].HasBack = 0
		if m.back != nil {
			slots[idx].HasBack = 1
		}
		slots[idx].Generation = gen.Gen
		atomic.StoreUint64(&slots[idx].Ticket, ticket)
		if !atomic.CompareAndSwapUint64(&m.roots[idx].PendingObject, 0, index) {
			// The winning notification can carry the same object index.
			atomic.CompareAndSwapUint64(&slots[idx].Ticket, ticket, ticket+3)
			return nil, errIncomplete
		}
		issued++
	}
	// A claimed slot remains owned by its worker across recompute ticks.
	waitingForCompletion := false
	admission := time.NewTimer(time.Second)
	defer admission.Stop()
	poll := time.NewTicker(100 * time.Microsecond)
	defer poll.Stop()

	for idx := range slots {
		for atomic.LoadUint64(&slots[idx].Ticket) != ticket+2 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-admission.C:
				if gen.CpConfig.Get().CpConfigGen.Load() != gen {
					return nil, errSampleObsolete
				}
				if waitingForCompletion {
					return nil, errSamplePending
				}
				for idx := range slots {
					if atomic.CompareAndSwapUint64(&slots[idx].Ticket, ticket, ticket+3) {
						atomic.CompareAndSwapUint64(&m.roots[idx].PendingObject, index, 0)
						return nil, errIncomplete
					}
				}
				waitingForCompletion = true
				admission.Reset(time.Second)
			case <-poll.C:
				if gen.CpConfig.Get().CpConfigGen.Load() != gen {
					return nil, errSampleObsolete
				}
			}
		}
	}
	return m.Counts()
}

func (m *sampleContext) Counts() ([]big.Int, error) {
	ticket := m.Ticket
	totals := make([]big.Int, m.prior.Record().VirtualService.RealServerCount)
	pending := false
	for idx := range m.slots {
		slot := &m.slots[idx]
		switch atomic.LoadUint64(&slot.Ticket) {
		case ticket + 1:
			pending = true
			continue
		case ticket + 2:
		default:
			return nil, errIncomplete
		}
		if slot.Valid != 1 || slot.CompletedMs < slot.StartedMs || slot.Generation != m.Generation.Gen || (len(totals) != 0 && slot.Counts.IsNil()) {
			return nil, errIncomplete
		}
		var count big.Int
		for real, value := range unsafe.Slice(slot.Counts.Get(), len(totals)) {
			totals[real].Add(&totals[real], count.SetUint64(value))
		}
	}
	if pending {
		return nil, errSamplePending
	}
	return totals, nil
}

// RecomputeWLC samples only active WLC services. External rounds must run
// concurrently with this call, including on workers without input packets.
func (m *ModulePublisher) RecomputeWLC(ctx context.Context) error {
	domain, domainErr := dataplaneClockDomain()
	if !m.tryAcquire() {
		return errIncomplete
	}
	defer m.release()
	generation, err := m.pin(ctx, false)
	if err != nil {
		return err
	}
	generation.ReleaseContext(ctx)
	if m.sampling {
		return errIncomplete
	}
	var names []string
	for name, view := range m.views {
		if view.Scheduler() == pb.Scheduler_SCHEDULER_WLC {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	m.sampling = true
	defer func() { m.sampling = false }()
	var failures error
	for _, name := range names {
		if err := ctx.Err(); err != nil {
			return err
		}
		if m.health[name] != nil && domainErr != nil {
			failures = errors.Join(failures, domainErr)
			continue
		}
		failures = errors.Join(failures, m.recompute(ctx, name, domain))
	}
	return failures
}

func (m *ModulePublisher) recompute(ctx context.Context, name, domain string) error {
	generation, err := m.pin(ctx, true)
	if err != nil {
		return err
	}
	defer func() {
		// Keep the writer and owner hold while readers use the published state.
		m.state.Release(1)
		generation.ReleaseContext(ctx)
		batch := cpconfig.Retired(ctx, m.owner.Instance, m.owner.Agent, m.retired, m.retiredObjects)
		_ = m.state.Acquire(context.Background(), 1)
		m.reclaim(batch)
		m.state.Release(1)
		cpconfig.DestroyReleasedContext(ctx, m.owner.Instance, m.owner.Agent)
		_ = m.state.Acquire(context.Background(), 1)
	}()
	gen := generation.Gen
	view, record, err := m.virtualView(generation, name)
	if err != nil {
		return err
	}
	if view.Scheduler() != pb.Scheduler_SCHEDULER_WLC {
		return nil
	}
	now, err := objectshm.MonotonicMillis()
	if err != nil {
		return err
	}
	input := view.InputAt(now)
	var attempt *sampleContext
	publish := func(next *adaptiveState) error {
		body := view.Export
		_, err := m.publishVirtual(ctx, generation, name, record.Incarnation[:], body, virtualUpdate{Sample: next, Attempt: attempt, Domain: domain})
		return err
	}
	prior := m.adaptive[name]
	stream := m.health[name]
	if !prior.Matches(record, m.selectors[name]) || !prior.HasInput(input) || record.CpObject.Entity.Agent.Get() != m.owner.Agent {
		return publish(&adaptiveState{input: input, inputPublication: nextPublicationID(m.owner.Instance.Dp.InstanceIdx, gen)})
	}
	// Only the same pinned generation can lend the saved worker and table views again.
	attempt = prior.Pending
	if attempt != nil && (attempt.Generation != gen || attempt.GenerationID != gen.Gen) {
		prior.Pending, attempt = nil, nil
	}
	var counts []big.Int
	var sampleErr error
	if attempt != nil {
		if err := attempt.Check(ctx); err != nil {
			if ctx.Err() == nil {
				prior.Pending = nil
			}
			return err
		}
		counts, sampleErr = attempt.Counts()
	} else {
		if m.serial >= math.MaxUint64>>2 {
			return errors.New("WLC attempt serial exhausted")
		}
		slots, _ := view.Geometry()
		attempt = new(sampleContext)
		if err := attempt.Capture(ctx, m.owner, gen, prior, slots); err != nil {
			return err
		}
		if !prior.MatchesCohort(attempt.Cohort()) {
			return publish(&adaptiveState{input: input, inputPublication: nextPublicationID(m.owner.Instance.Dp.InstanceIdx, gen)})
		}
		ticket := (m.serial + 1) << 2
		m.release()
		counts, sampleErr = attempt.CollectSample(ctx, ticket)
		_ = m.lock(context.Background())
		if !errors.Is(sampleErr, errSampleBusy) {
			m.serial++
		}
	}
	if errors.Is(sampleErr, errSampleObsolete) || m.health[name] != stream || m.adaptive[name] != prior || !prior.Matches(record, m.selectors[name]) {
		return errIncomplete
	}
	if ctx.Err() == nil && (errors.Is(sampleErr, errIncomplete) || errors.Is(sampleErr, errSamplePending)) {
		prior.FailedTicket = attempt.Ticket
	}
	if err := attempt.Check(ctx); err != nil {
		return err
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if errors.Is(sampleErr, errSampleBusy) {
		return sampleErr
	}
	if errors.Is(sampleErr, errSamplePending) {
		prior.Pending = attempt
		return sampleErr
	}
	prior.Pending = nil
	now, err = objectshm.MonotonicMillis()
	if err != nil {
		return err
	}
	if view.InputExpired(now) || m.owner.Instance.Cp.CpConfigGen.Load() != gen {
		return errIncomplete
	}
	if sampleErr != nil {
		next, fallback := prior.InvalidSample()
		if fallback {
			if err := publish(next); err != nil {
				prior.FallbackFailed()
				return err
			}
		} else if err := m.confirm(ctx, attempt, name, next); err != nil {
			return err
		}
		return sampleErr
	}
	result, err := view.Calculate(counts, now)
	if err != nil {
		return err
	}
	// Adjudication resets the streak once, even if installation fails. The
	// prior observation and committed builder stay in place until success.
	if err := attempt.Check(ctx); err != nil {
		return err
	}
	next, unchanged := prior.ValidSample(result, attempt.Cohort())
	if unchanged {
		err = m.confirm(ctx, attempt, name, next)
	} else {
		err = publish(next)
	}
	if err != nil && m.adaptive[name] == prior {
		prior.ActivationFailed()
	}
	return err
}

func (m *adaptiveState) Record() *layout.L3bVirtualServiceObject { return m.record }

func (m *adaptiveState) RingCurrent() bool { return m.MatchesRecord(m.record) }

func (m *adaptiveState) HasInput(input [32]byte) bool { return m.input == input }

func (m *sampleContext) Cohort() []byte { return m.cohort }

func (m *virtualView) Scheduler() pb.Scheduler { return m.scheduler }

func (m *virtualView) InputExpired(now uint64) bool { return m.inputUntil != 0 && now >= m.inputUntil }

func (m *virtualView) InputAt(now uint64) [32]byte {
	if m.InputExpired(now) {
		return m.wlcInput(now)
	}
	return m.input
}

func (m *virtualView) Calculate(counts []big.Int, now uint64) (*wlc.Result, error) {
	eligible := make([]wlc.Real, 0, len(m.order))
	for idx, position := range m.order {
		state := m.states[position]
		if *state.AdminEnabled && m.deadlines[position] > now && state.ConfiguredWeight > 0 {
			eligible = append(eligible, wlc.Real{Identity: selectorIdentity(state.Real), Weight: state.ConfiguredWeight, Count: &counts[idx]})
		}
	}
	return wlc.Calculate(eligible, m.power)
}

func (m adaptiveState) InvalidSample() (*adaptiveState, bool) {
	m.invalid = min(3, m.invalid+1)
	fallback := m.invalid == 3 && m.weights != nil
	if fallback {
		m.weights = nil
		m.sample, m.confirmation, m.cohort = nil, nil, nil
	}
	return &m, fallback
}

func (m *adaptiveState) ActivationFailed() { m.invalid, m.activationFailed = 0, true }

func (m *adaptiveState) FallbackFailed() { m.invalid, m.activationFailed = 3, true }

func (m adaptiveState) ValidSample(result *wlc.Result, cohort []byte) (*adaptiveState, bool) {
	m.invalid, m.activationFailed = 0, false
	m.FailedTicket = 0
	m.sample = newIdentity()
	m.cohort = cohort
	if sameWeights(m.weights, result.Weights) {
		m.confirmation = newIdentity()
		return &m, true
	}
	m.weights = make(map[string]uint32, len(result.Weights))
	for _, real := range result.Weights {
		m.weights[real.Identity] = real.Weight
	}
	m.confirmation = nil
	return &m, false
}

// Calculated identities are unique. A missing result is not an empty result.
func sameWeights(active map[string]uint32, calculated []wlc.Weight) bool {
	if active == nil || len(active) != len(calculated) {
		return false
	}
	for _, real := range calculated {
		if weight, ok := active[real.Identity]; !ok || weight != real.Weight {
			return false
		}
	}
	return true
}

func (m *ModulePublisher) confirm(ctx context.Context, attempt *sampleContext, name string, next *adaptiveState) error {
	if err := lockSample(ctx, m.owner); err != nil {
		return err
	}
	defer shm.UnlockSpin(&m.owner.Instance.Cp.AgentLock.Locked)
	defer shm.UnlockSpin(&m.owner.Instance.Cp.GenLock.Locked)
	if attempt.CheckLocked() != nil || !next.Matches(m.adaptive[name].Record(), m.selectors[name]) {
		return errIncomplete
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := next.CheckDeadline(); err != nil {
		return err
	}
	m.adaptive[name] = next
	return nil
}
