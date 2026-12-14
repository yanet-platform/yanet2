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
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/wlc"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

type adaptiveState struct {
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
func (m *adaptiveState) matches(record *layout.L3bVirtualServiceObject, selector *wlc.Selector) bool {
	if m == nil || m.record != record || selector == nil || m.selector != selector {
		return false
	}
	ring := &record.VirtualService.RealRing
	return m.ringVersion&1 == 0 && m.ringCount == atomic.LoadUint32(&ring.Count) && m.ringCapacity == ring.Capacity && m.indexes == ring.ServerIndexes.Get() && m.ringVersion == atomic.LoadUint32(&ring.Sequence)
}

func (m *adaptiveState) MatchesInput(record *layout.L3bVirtualServiceObject, selector *wlc.Selector, view *virtualView, now uint64) bool {
	return m.matches(record, selector) && view.AcceptsInput(m.input, now)
}

func (m *adaptiveState) checkDeadline() error {
	if m.until == 0 {
		return nil
	}
	now, err := objectshm.MonotonicMillis()
	if err != nil || now >= m.until {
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
var errSampleBusy = errors.New("previous WLC request still active")

// The generation pin protects the contexts; the table's links can still move.
type sampleContext struct {
	owner               *agent.Agent
	generation          *layout.CpConfigGen
	prior               *adaptiveState
	workers             []*layout.DpWorker
	cohort              []byte
	roots               []*layout.ConfigGenEctx
	entries             []*layout.ObjectEctx
	index               uint64
	slots               []layout.L3bSample
	table               *layout.L3bSessionTableObject
	front, back         *layout.Fwmap
	frontSize, backSize uint32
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

func captureSample(owner *agent.Agent, generation *layout.CpConfigGen, prior *adaptiveState, frontSize uint32) (*sampleContext, error) {
	dp := owner.Instance.Dp
	table := prior.record.VirtualService.SessionTable.Get()
	if table == nil || table.WorkerCount == 0 || uint64(table.WorkerCount) != dp.WorkerCount ||
		uint64(prior.record.SampleCount) != dp.WorkerCount {
		return nil, errIncomplete
	}
	front := table.Table.Head.Load()
	if !validSessionLayers(table, front, dp.WorkerCount, frontSize) {
		return nil, errIncomplete
	}
	attempt := &sampleContext{owner: owner, generation: generation, prior: prior, table: table, front: front, back: front.Next.Load(),
		frontSize: frontSize, entries: make([]*layout.ObjectEctx, dp.WorkerCount),
		workers: make([]*layout.DpWorker, dp.WorkerCount), roots: make([]*layout.ConfigGenEctx, dp.WorkerCount)}
	if attempt.back != nil {
		attempt.backSize = attempt.back.IndexSize
	}
	attempt.index = sampleIndex(generation, prior.record, attempt.entries)
	if attempt.index == 0 {
		return nil, errIncomplete
	}
	attempt.slots = unsafe.Slice(prior.record.Samples.Get(), prior.record.SampleCount)
	cohort := sha256.New()
	adoption := workerAdoption(dp, generation, func(idx int, worker *layout.DpWorker, state pb.Adoption) {
		attempt.workers[idx], attempt.roots[idx] = worker, worker.ConfigGenEctx.Load()
		identity := workerIdentity(dp, idx, worker)
		cohort.Write(identity[:])
	})
	if adoption != pb.Adoption_ADOPTION_ADOPTED {
		return nil, errIncomplete
	}
	attempt.cohort = cohort.Sum(nil)
	return attempt, attempt.check()
}

// Both confirmation and installation call this with AgentLock then GenLock held.
func (m *sampleContext) checkLocked() error {
	control, dp := m.owner.Instance.Cp, m.owner.Instance.Dp
	if !agent.IsCurrent(control, m.owner.Agent) || control.CpConfigGen.Load() != m.generation ||
		!m.prior.matches(m.prior.record, m.prior.selector) || m.prior.record.VirtualService.SessionTable.Get() != m.table ||
		m.table.Table.Head.Load() != m.front || m.front.Next.Load() != m.back || (m.back != nil && m.back.IndexSize != m.backSize) ||
		dp.WorkerCount != uint64(len(m.workers)) || m.generation.ConfigGenEctxCount != dp.WorkerCount ||
		dp.Workers.IsNil() || m.generation.ConfigGenEctxs.IsNil() || !validSessionLayers(m.table, m.front, dp.WorkerCount, m.frontSize) ||
		uint64(m.prior.record.SampleCount) != dp.WorkerCount || m.prior.record.Samples.Get() != unsafe.SliceData(m.slots) {
		return errIncomplete
	}
	workers := unsafe.Slice(dp.Workers.Get(), dp.WorkerCount)
	roots := unsafe.Slice(m.generation.ConfigGenEctxs.Get(), dp.WorkerCount)
	for idx := range workers {
		worker, root := workers[idx].Get(), roots[idx].Get()
		if worker != m.workers[idx] || root != m.roots[idx] || root == nil || root.CpConfigGen.Get() != m.generation ||
			atomic.LoadUint64(&worker.Idx) != uint64(idx) || !workerAdopted(dp, worker, root, m.generation) ||
			root.ObjectCount != m.generation.ObjectRegistry.EntityRegistry.Registry.Capacity ||
			sampleEntry(root, m.index, idx, &m.prior.record.CpObject) != m.entries[idx] {
			return errIncomplete
		}
	}
	return nil
}

func (m *sampleContext) check() error {
	control := m.owner.Instance.Cp
	shm.LockSpin(&control.AgentLock.Locked)
	defer shm.UnlockSpin(&control.AgentLock.Locked)
	shm.LockSpin(&control.GenLock.Locked)
	defer shm.UnlockSpin(&control.GenLock.Locked)
	return m.checkLocked()
}

// collectSample issues a single generation-bound request to each worker.
// A canceled running writer keeps its slot until it publishes completion.
func (m *sampleContext) collectSample(ctx context.Context, ticket uint64) ([]big.Int, error) {
	gen, record := m.generation, m.prior.record
	slots, index := m.slots, m.index
	for idx, root := range m.roots {
		if atomic.LoadUint64(&root.PendingObject) != 0 {
			return nil, errSampleBusy
		}
		if prior := atomic.LoadUint64(&slots[idx].Ticket); prior != 0 && prior&3 < 2 {
			return nil, errSampleBusy
		}
	}
	issued := 0
	defer func() {
		for idx := range issued {
			if atomic.CompareAndSwapUint64(&slots[idx].Ticket, ticket, ticket+3) {
				atomic.CompareAndSwapUint64(&m.roots[idx].PendingObject, index, 0)
			}
		}
	}()
	for idx := range slots {
		slots[idx].Generation = gen.Gen
		atomic.StoreUint64(&slots[idx].Ticket, ticket)
		if !atomic.CompareAndSwapUint64(&m.roots[idx].PendingObject, 0, index) {
			// The winning notification can carry the same object index.
			atomic.CompareAndSwapUint64(&slots[idx].Ticket, ticket, ticket+3)
			return nil, errIncomplete
		}
		issued++
	}
	// Bound admission only. A worker that already claimed a slot may finish late.
	admission := time.NewTimer(time.Second)
	defer admission.Stop()
	poll := time.NewTicker(100 * time.Microsecond)
	defer poll.Stop()
	totals := make([]big.Int, record.VirtualService.RealServerCount)
	for idx := range slots {
		slot := &slots[idx]
		for atomic.LoadUint64(&slot.Ticket) != ticket+2 {
			select {
			case <-ctx.Done():
				return nil, ctx.Err()
			case <-admission.C:
				for idx := range slots {
					if atomic.CompareAndSwapUint64(&slots[idx].Ticket, ticket, ticket+3) {
						atomic.CompareAndSwapUint64(&m.roots[idx].PendingObject, index, 0)
						return nil, errIncomplete
					}
				}
			case <-poll.C:
				if gen.CpConfig.Get().CpConfigGen.Load() != gen {
					return nil, errIncomplete
				}
			}
		}
		if slot.Valid != 1 || slot.CompletedMs < slot.StartedMs || slot.Generation != gen.Gen || (len(totals) != 0 && slot.Counts.IsNil()) {
			return nil, errIncomplete
		}
		var count big.Int
		for real, value := range unsafe.Slice(slot.Counts.Get(), len(totals)) {
			totals[real].Add(&totals[real], count.SetUint64(value))
		}
	}
	return totals, nil
}

// RecomputeWLC samples only active WLC services. External rounds must run
// concurrently with this call, including on workers without input packets.
func (m *ModulePublisher) RecomputeWLC(ctx context.Context) error {
	if !m.mu.TryAcquire(1) {
		return errIncomplete
	}
	defer m.mu.Release(1)
	generation, err := m.pinCurrent()
	if err != nil {
		return err
	}
	generation.Release()
	if m.sampling {
		return errIncomplete
	}
	var names []string
	for name, view := range m.views {
		if view.scheduler == pb.Scheduler_SCHEDULER_WLC {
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
		failures = errors.Join(failures, m.recompute(ctx, name))
	}
	return failures
}

func (m *ModulePublisher) recompute(ctx context.Context, name string) error {
	generation, err := m.pin(true)
	if err != nil {
		return err
	}
	defer m.finishWrite(generation)
	gen := generation.Gen
	view, record, err := m.virtualView(generation, name)
	if err != nil {
		return err
	}
	if view.scheduler != pb.Scheduler_SCHEDULER_WLC {
		return nil
	}
	now, err := objectshm.MonotonicMillis()
	if err != nil {
		return err
	}
	input := view.input
	if view.inputUntil != 0 && now >= view.inputUntil {
		input = view.wlcInput(now)
	}
	var attempt *sampleContext
	publish := func(next *adaptiveState) error {
		body := unsafe.Slice(record.AcceptedExport.Get(), record.ExportSize)
		_, err := m.publishRecord(ctx, generation, pb.Kind_KIND_VIRTUAL_SERVICE, name, record.Incarnation[:], body, nil, nil, next, attempt)
		return err
	}
	prior := m.adaptive[name]
	if !prior.matches(record, m.selectors[name]) || prior.input != input || record.CpObject.Entity.Agent.Get() != m.owner.Agent {
		return publish(&adaptiveState{input: input, inputPublication: nextPublicationID(m.owner.Instance.Dp.InstanceIdx, gen)})
	}
	if m.serial >= math.MaxUint64>>2 {
		return errors.New("WLC attempt serial exhausted")
	}
	attempt, err = captureSample(m.owner, gen, prior, view.slots)
	if err != nil {
		return err
	}
	if prior.weights != nil && !slices.Equal(prior.cohort, attempt.cohort) {
		return publish(&adaptiveState{input: input, inputPublication: nextPublicationID(m.owner.Instance.Dp.InstanceIdx, gen)})
	}
	// Sampling excludes other issuers until the result is adjudicated.
	ticket := (m.serial + 1) << 2
	m.mu.Release(1)
	counts, sampleErr := attempt.collectSample(ctx, ticket)
	// Restore exclusion before releasing the pinned generation and retired objects.
	_ = m.mu.Acquire(context.Background(), 1)
	// A busy preflight issues nothing. Even a partial dispatch consumes a serial.
	busy := errors.Is(sampleErr, errSampleBusy)
	if !busy {
		m.serial++
	}
	if m.adaptive[name] != prior || !prior.matches(record, m.selectors[name]) || attempt.check() != nil {
		return errIncomplete
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if busy {
		return sampleErr
	}
	now, err = objectshm.MonotonicMillis()
	if err != nil {
		return err
	}
	if (view.inputUntil != 0 && now >= view.inputUntil) || m.owner.Instance.Cp.CpConfigGen.Load() != gen {
		return errIncomplete
	}
	next := *prior
	if sampleErr != nil {
		next.invalid = min(3, next.invalid+1)
		if next.invalid == 3 && prior.weights != nil {
			next.weights = nil
			next.sample, next.confirmation, next.cohort = nil, nil, nil
			if err := publish(&next); err != nil {
				prior.invalid, prior.activationFailed = next.invalid, true
				return err
			}
		} else if err := m.confirm(ctx, attempt, name, &next); err != nil {
			return err
		}
		return sampleErr
	}
	eligible := make([]wlc.Real, 0, len(prior.weights))
	for idx, position := range view.order {
		state := view.states[position]
		if *state.AdminEnabled && view.deadlines[position] > now && state.ConfiguredWeight > 0 {
			eligible = append(eligible, wlc.Real{Identity: selectorIdentity(state.Real), Weight: state.ConfiguredWeight, Count: &counts[idx]})
		}
	}
	result, err := wlc.Calculate(eligible, view.power)
	if err != nil {
		return err
	}
	// Adjudication resets the streak once, even if installation fails. The
	// prior observation and committed builder stay in place until success.
	if err := attempt.check(); err != nil {
		return err
	}
	prior.invalid, prior.activationFailed = 0, true
	next.invalid, next.activationFailed = 0, false
	next.sample = newIdentity()
	next.cohort = attempt.cohort
	if sameWeights(prior.weights, result.Weights) {
		next.confirmation = newIdentity()
		return m.confirm(ctx, attempt, name, &next)
	}
	next.weights = make(map[string]uint32, len(result.Weights))
	for _, real := range result.Weights {
		next.weights[real.Identity] = real.Weight
	}
	next.confirmation = nil
	return publish(&next)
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
	control := m.owner.Instance.Cp
	shm.LockSpin(&control.AgentLock.Locked)
	defer shm.UnlockSpin(&control.AgentLock.Locked)
	shm.LockSpin(&control.GenLock.Locked)
	defer shm.UnlockSpin(&control.GenLock.Locked)
	if attempt.checkLocked() != nil || !next.matches(m.adaptive[name].record, m.selectors[name]) {
		return errIncomplete
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := next.checkDeadline(); err != nil {
		return err
	}
	m.adaptive[name] = next
	return nil
}
