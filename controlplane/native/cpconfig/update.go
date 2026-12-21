//go:build linux && (amd64 || arm64)

package cpconfig

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"runtime"
	"sync/atomic"
	"syscall"
	"time"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/registry"
	"github.com/yanet-platform/yanet2/controlplane/native/internal/teardown"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// A refusal preserves the specific diagnostic and its publication error category.
type refusal struct {
	message string
	cause   error
}

func (m *refusal) Error() string { return m.message }
func (m *refusal) Unwrap() error { return m.cause }

var (
	// ErrInvalidInput marks a request no configuration can satisfy.
	ErrInvalidInput = errors.New("invalid configuration input")
	// ErrPrecondition marks an unmet publication requirement, including
	// the requirement that a mutation name each configuration only once.
	ErrPrecondition = errors.New("configuration precondition failed")
	// ErrSupersededOwner marks a configuration whose agent a later attach
	// of the same name superseded; C refuses it as a failed precondition.
	ErrSupersededOwner error = &refusal{"owned by a superseded agent", ErrPrecondition}
	// ErrRepeated marks an update or a delete that names one configuration
	// twice; C refuses it as a failed precondition.
	ErrRepeated error = &refusal{"appears more than once", ErrPrecondition}
	// ErrMissingObject marks a module linking an object the generation
	// does not publish; C refuses it as a failed precondition.
	ErrMissingObject error = &refusal{"linked object not found", ErrPrecondition}
	// ErrMissingModule marks a chain running a module the generation does
	// not publish; C refuses it as a failed precondition.
	ErrMissingModule error = &refusal{"chained module not found", ErrPrecondition}
	// ErrMissingFunction marks a pipeline running a function the
	// generation does not publish; C refuses it as a failed precondition.
	ErrMissingFunction error = &refusal{"pipeline function not found", ErrPrecondition}
	// ErrMissingPipeline marks a device entry running a pipeline the
	// generation does not publish; C refuses it as a failed precondition.
	ErrMissingPipeline error = &refusal{"device pipeline not found", ErrPrecondition}
	// ErrNeedsDelivery marks an update to a dataplane that runs worker
	// rounds on request made without a delivery.
	ErrNeedsDelivery = errors.New("update needs a delivery")
	// ErrNotFound marks a delete of a configuration the published
	// generation does not hold; C refuses it as not found.
	ErrNotFound = errors.New("not found")
	// ErrObjectLinked marks a delete of an object a module of the
	// published generation links; C refuses it as busy.
	ErrObjectLinked = errors.New("linked by a published module")
	// ErrObjectReplaced marks a conditional delete whose expected object is
	// no longer the one published under that name.
	ErrObjectReplaced error = &refusal{"published object was replaced", ErrPrecondition}
	// ErrInvalidWeight marks a device pipeline or a function chain
	// weighing past the bound, alone or summed with the others of its
	// entry or function; C refuses it without a kind.
	ErrInvalidWeight error = &refusal{"invalid weight", ErrInvalidInput}
	// ErrTopologyDevice marks a delete of a device a topology port
	// names; C refuses it as a failed precondition.
	ErrTopologyDevice error = &refusal{"predefined topology device", ErrPrecondition}
	// ErrUnknownType marks a configuration of a module, object or device
	// type the dataplane did not load; C refuses it without a kind.
	ErrUnknownType = errors.New("unknown type")
	// ErrStorageRegistered marks a counter storage registering under the
	// tags of one a worker's contexts already registered; C refuses it
	// without a kind.
	ErrStorageRegistered = errors.New("counter storage already registered")
	// ErrCountersApart marks a device with an entry whose six counters do
	// not stand in a row in the registry behind their first, where the
	// execution context of the entry reaches them; C refuses it without
	// a kind.
	ErrCountersApart = errors.New("counters of a device entry stand apart")
)

// PrepareError is the dataplane's refusal of a generation an update or a
// delete proposed. Nothing is published and the generation in use stays.
//
// It unwraps to the refusal's errno and to ErrPrecondition, as C refuses
// it as a failed precondition.
type PrepareError struct {
	// Gen is the number of the refused generation.
	Gen uint64
	// Kind is what refused: "module", "object", or empty for the whole
	// generation.
	Kind string
	// Type and Name identify the module or the object that refused.
	Type string
	Name string
	// Worker is the worker whose context refused, or -1 for a refusal
	// before any worker's preparation.
	Worker int
	// Errno is the refusal's errno.
	Errno syscall.Errno
}

// newPrepareError reads the dataplane's verdict on a refused generation.
func newPrepareError(gen *layout.CpConfigGen) *PrepareError {
	verdict := &gen.Verdict
	refusal := &PrepareError{
		Gen:    gen.Gen,
		Worker: int(verdict.Worker),
		Errno:  syscall.Errno(verdict.Error),
	}
	switch verdict.Kind {
	case layout.CpConfigGenVerdictModule:
		refusal.Kind = "module"
	case layout.CpConfigGenVerdictObject:
		refusal.Kind = "object"
	}
	if refusal.Kind != "" {
		refusal.Type = shm.String(verdict.Type[:])
		refusal.Name = shm.String(verdict.Name[:])
	}
	return refusal
}

func (m *PrepareError) Error() string {
	if m.Kind == "" {
		return fmt.Sprintf("dataplane refused generation %d: %v", m.Gen, m.Errno)
	}
	if m.Worker < 0 {
		return fmt.Sprintf("dataplane refused generation %d: %s %s:%s: %v", m.Gen, m.Kind, m.Type, m.Name, m.Errno)
	}
	return fmt.Sprintf(
		"dataplane refused generation %d: %s %s:%s on worker %d: %v",
		m.Gen,
		m.Kind,
		m.Type,
		m.Name,
		m.Worker,
		m.Errno,
	)
}

func (m *PrepareError) Unwrap() []error { return []error{m.Errno, ErrPrecondition} }

// Deliver prepares a pending proposal under the harness round lock. After
// publication a second call switches the workers to the accepted contexts.
//
// It answers through the generation's verdict and returns an error for a
// refusal or a failed delivery.
type Deliver func(dp *layout.DpConfig, gen *layout.CpConfigGen) error

// UpdateOption configures an update or a delete.
type UpdateOption func(*updateOptions)

type updateOptions struct {
	Context         context.Context
	Deliver         Deliver
	GenerationCheck GenerationCheck
	InstallCheck    func() error
	Reservations    []installReservation
	Writer          *agent.Agent
	Install         func()
	Published       func()
}

type installReservation struct {
	Acquire func() error
	Release func()
}

// WithInstallReservation reserves mutable inputs after all read-only checks.
// The callbacks run under the generation lock and must not wait. Release runs
// in reverse order after publication or failure, including a partial acquire.
func WithInstallReservation(acquire func() error, release func()) UpdateOption {
	return func(options *updateOptions) {
		options.Reservations = append(options.Reservations, installReservation{acquire, release})
	}
}

// WithInstallCheck revalidates time-sensitive preconditions under the generation
// lock, before any install callback. Checks must not block or mutate shared state.
func WithInstallCheck(check func() error) UpdateOption {
	return func(opts *updateOptions) {
		prior := opts.InstallCheck
		opts.InstallCheck = func() error {
			if prior != nil {
				if err := prior(); err != nil {
					return err
				}
			}
			return check()
		}
	}
}

// WithInstall commits prepared shared-memory links under the generation lock.
//
// All fallible work must precede this callback. It must not block or allocate.
func WithInstall(commit func()) UpdateOption {
	return func(options *updateOptions) {
		previous := options.Install
		options.Install = func() {
			if previous != nil {
				previous()
			}
			commit()
		}
	}
}

// WithPublished materializes links described by the committed generation
// before readers can pin it. Callbacks must not block, allocate or fail.
func WithPublished(commit func()) UpdateOption {
	return func(options *updateOptions) {
		previous := options.Published
		options.Published = func() {
			if previous != nil {
				previous()
			}
			commit()
		}
	}
}

// WithLockContext cancels lock waits before proposal. Once submitted, a
// candidate must remain allocated until the assigner returns its verdict.
func WithLockContext(ctx context.Context) UpdateOption {
	return func(m *updateOptions) { m.Context = ctx }
}

// WithCurrentWriter fences updates and deletes against concurrent attachment.
// The caller keeps the writer alive through publication and cleanup.
func WithCurrentWriter(writer *agent.Agent) UpdateOption {
	return func(m *updateOptions) { m.Writer = writer }
}

// WithDelivery proposes generations to a dataplane that runs worker
// rounds on request and hands the workers' contexts to it, as C's
// publication does for it.
//
// Such a dataplane, an in-process harness, has no assigner of its own to
// prepare and deliver them, and Go cannot run its commit handlers, so an
// update to it needs this option. A dataplane with workers of its own
// ignores it.
func WithDelivery(deliver Deliver) UpdateOption {
	return func(m *updateOptions) {
		m.Deliver = deliver
	}
}

// HasDelivery reports whether an update can drive external worker rounds.
func HasDelivery(options []UpdateOption) bool {
	var opts updateOptions
	for _, option := range options {
		option(&opts)
	}
	return opts.Deliver != nil
}

// GenerationCheck refuses a generation an update or a delete built
// before it is installed.
//
// It runs under the configuration lock once the copy carries the change
// and the worker contexts built for it. That lock waits without a
// timeout, so a check must not publish to the instance nor take it
// again. The generation published stays live and read-only to it: the
// workers keep running it. Its error returns from the update or the
// delete as it is: the copy is freed and nothing is published.
type GenerationCheck func(published, built *layout.CpConfigGen) error

// WithGenerationCheck runs a check against the generation an update
// built, before it is installed.
//
// A check reads a configuration together with what it links, as the
// whole stands once built: a module with the object it names. A refusal
// publishes nothing, so the configuration the caller built is the
// caller's to free, as after any failed update. A delete runs the check
// too, on a generation that lacks what it deletes. Multiple checks run in
// option order until the first refusal.
func WithGenerationCheck(check GenerationCheck) UpdateOption {
	return func(m *updateOptions) {
		previous := m.GenerationCheck
		if previous == nil || check == nil {
			m.GenerationCheck = check
			return
		}
		m.GenerationCheck = func(published, built *layout.CpConfigGen) error {
			if err := previous(published, built); err != nil {
				return err
			}
			return check(published, built)
		}
	}
}

// UpdateModules publishes a generation in which the module configurations
// replace those of their types and names, as cp_config_update_modules does.
//
// It returns once every worker runs the generation, with no timeout, as C
// does. A nil module, a module whose agent was superseded, a module named
// twice and one linking an unpublished object are refused, and nothing is
// published. The caller passes configurations built for the update; one
// whose update failed is freed, not passed again, and only the
// configuration currently published may be passed again.
func UpdateModules(instance *zone.Instance, modules []*layout.CpModule, options ...UpdateOption) error {
	for idx, module := range modules {
		if module == nil {
			return fmt.Errorf("module %d of the update is nil", idx)
		}
	}
	return publish(instance, options, change{
		Kind:  "module",
		Count: len(modules),
		Entity: func(idx int) entityRef {
			module := modules[idx]
			return entityRef{
				Owner: module.Entity.Agent.Get(),
				Type:  shm.String(module.Type[:]),
				Name:  shm.String(module.Name[:]),
			}
		},
		Put: func(m *build) error {
			return m.putModules(modules)
		},
	})
}

// DeleteModule publishes a generation without the module configuration
// of a type and name, as cp_config_delete_module does.
//
// It returns once every worker runs the generation. A type or name its
// field cannot hold whole is refused before the instance is touched. A
// module the published generation does not hold is refused as not found
// after the copy, which is freed, and one a chain still runs fails the
// contexts' build; neither publishes anything.
func DeleteModule(instance *zone.Instance, moduleType, name string, options ...UpdateOption) error {
	if err := CheckModuleNames(moduleType, name); err != nil {
		return err
	}
	return publish(instance, options, change{
		Put: func(m *build) error {
			if !registry.ReplaceEntity(
				&m.gen.ModuleRegistry.EntityRegistry, moduleHash, registry.ModuleKeyHash(moduleType, name),
				registry.ModuleMatch(moduleType, name), nil,
			) {
				return fmt.Errorf("delete module %s:%s: %w", moduleType, name, ErrNotFound)
			}
			return nil
		},
	})
}

// change is what an update or a delete publishes and how it goes into
// the generation.
type change struct {
	// The configurations an update publishes are all of one kind; a delete
	// publishes none.
	Kind  string
	Count int
	// Entity reads a configuration's owner and identity, under the agent
	// lock or with the owner held.
	Entity func(idx int) entityRef
	// Check, when set, refuses the change against the published
	// generation before it is copied.
	Check func(old *layout.CpConfigGen) error
	// Put puts the change into the copy of the published generation.
	Put func(m *build) error
	// Cut takes the change out of the published generation itself, in
	// place of a generation published without it.
	//
	// Only a delete of configurations no execution context reaches can
	// give one: the workers' contexts then stay as they are. A reader
	// pin, writer fence, generation or install check, reservation or
	// publication callback requires a full publication instead.
	Cut func(old *layout.CpConfigGen) error
}

// publish publishes a generation that carries a change, in C's lock
// order, and retires the generation it replaces.
//
// Under the configuration lock it holds the agents of an update's
// configurations, checks the change, copies the published generation,
// puts the change into the copy, builds the workers' contexts and checks
// the result, then installs it. A failed step frees the generation it
// built and publishes nothing. Like every hold of the configuration lock
// in C, it sweeps superseded agents before leaving, failed builds
// included, unless the monitored dataplane is lost. An eligible
// in-place delete skips the build and installation.
func publish(instance *zone.Instance, options []UpdateOption, update change) error {
	opts := updateOptions{Context: context.Background()}
	for _, option := range options {
		option(&opts)
	}
	cp, dp := instance.Cp, instance.Dp
	if dp.ExternalWorkerRounds && opts.Deliver == nil {
		return fmt.Errorf("instance %d runs worker rounds on request: %w", instance.Index, ErrNeedsDelivery)
	}

	lock := instance.LockConfig(opts.Context)
	if lock == nil {
		return cmp.Or(opts.Context.Err(), zone.ErrNotReady)
	}
	defer lock.Unlock()
	defer func() {
		if instance.LockContext(opts.Context, &cp.AgentLock.Locked) {
			teardown.SweepAgentsLocked(cp)
			shm.UnlockSpin(&cp.AgentLock.Locked)
		}
	}()

	var owners []*layout.Agent
	if update.Entity != nil {
		var err error
		if owners, err = holdEntities(opts.Context, instance, update.Kind, update.Count, update.Entity); err != nil {
			return err
		}
	}

	old := cp.CpConfigGen.Get()
	if update.Check != nil {
		if err := update.Check(old); err != nil {
			releaseOwners(owners)
			return err
		}
	}
	if update.Cut != nil && opts.GenerationCheck == nil && opts.Writer == nil &&
		opts.InstallCheck == nil && len(opts.Reservations) == 0 && opts.Install == nil && opts.Published == nil {
		cut, err := unpinned(opts.Context, instance, old, update.Cut)
		if cut || err != nil {
			return err
		}
	}
	m := newBuild(cp, old)
	if err := m.generation(update.Put); err != nil {
		releaseOwners(owners)
		return err
	}
	if opts.GenerationCheck != nil {
		if err := opts.GenerationCheck(old, m.gen); err != nil {
			teardown.FreeGeneration(cp, m.gen)
			releaseOwners(owners)
			return err
		}
	}
	// The holds outlive the build's own counts but not the install, as in
	// C: a displaced owner whose hold was its last reference drains here,
	// and the sweep after the install reclaims it at once.
	releaseOwners(owners)
	if err := install(instance, m.gen, old, opts); err != nil {
		teardown.FreeGeneration(cp, m.gen)
		return err
	}
	return nil
}

// unpinned runs a cut on the published generation when no reader pins
// it, and reports whether it ran.
//
// A reader names the generation and takes its pin under the publication
// lock, which is held from the observation on: a generation holding only
// its publication's pin has no reader, and none can take one before the
// lock is released, into a generation without what the cut took out. A
// pin dropped meanwhile only makes the observation late. A cut of an
// object allocates and frees nothing; a cut of a function or a pipeline
// frees the one its registry's reference was the last, through the
// allocator that storage lives on, so the lock is held for the removal
// and its frees alone. The caller holds the configuration lock.
func unpinned(ctx context.Context, instance *zone.Instance, gen *layout.CpConfigGen, cut func(*layout.CpConfigGen) error) (bool, error) {
	cp := instance.Cp
	if !instance.LockContext(ctx, &cp.GenLock.Locked) {
		return false, cmp.Or(ctx.Err(), zone.ErrNotReady)
	}
	defer shm.UnlockSpin(&cp.GenLock.Locked)
	if atomic.LoadUint64(&gen.Refcnt) != 1 {
		return false, nil
	}
	return true, cut(gen)
}

// generation copies the published generation, puts a change into the
// copy and builds the copy's workers' contexts.
//
// A failed step frees the copy, as cp_config_update_modules frees it.
func (m *build) generation(put func(m *build) error) error {
	if err := m.copyGeneration(); err != nil {
		return err
	}
	if err := put(m); err != nil {
		teardown.FreeGeneration(m.cp, m.gen)
		return err
	}
	roots, err := m.contexts(m.dp.WorkerCount)
	if err != nil {
		teardown.FreeGeneration(m.cp, m.gen)
		return err
	}
	m.gen.ConfigGenEctxs.Set(roots)
	m.gen.ConfigGenEctxCount = m.dp.WorkerCount
	return nil
}

// putModules upserts module configurations into the generation and
// checks that it publishes every object they link, as C's update does.
func (m *build) putModules(modules []*layout.CpModule) error {
	for _, module := range modules {
		if err := m.upsertModule(module); err != nil {
			return fmt.Errorf("upsert module %s:%s: %w", shm.String(module.Type[:]), shm.String(module.Name[:]), err)
		}
	}
	for _, module := range modules {
		for _, linked := range registry.Slice(module.Objects.Get(), module.ObjectCount) {
			objectType, objectName := shm.String(linked.Type[:]), shm.String(linked.Name[:])
			if _, ok := registry.LookupObjectIndex(&m.gen.ObjectRegistry, objectType, objectName); !ok {
				return fmt.Errorf(
					"module %s:%s: %w: %s:%s",
					shm.String(module.Type[:]), shm.String(module.Name[:]),
					ErrMissingObject, objectType, objectName,
				)
			}
		}
	}
	return nil
}

// entityRef is a configuration an update publishes: its owning agent and
// its identity, of a name alone when the type is empty.
type entityRef struct {
	Owner *layout.Agent
	Type  string
	Name  string
}

// String names the configuration as its type and name, or its name.
func (m entityRef) String() string {
	if m.Type == "" {
		return m.Name
	}
	return m.Type + ":" + m.Name
}

// holdEntities holds the current agent of every configuration of an
// update against reclamation until the update counts it.
//
// It refuses a configuration of a superseded agent and one named twice.
// The configurations are read under the agent lock: a sweep frees a
// superseded agent's memory, the configurations in it included, under
// that lock alone.
func holdEntities(ctx context.Context, instance *zone.Instance, kind string, count int, entityOf func(idx int) entityRef) ([]*layout.Agent, error) {
	type identity struct{ Type, Name string }
	seen := make(map[identity]struct{}, count)
	cp := instance.Cp
	if !instance.LockContext(ctx, &cp.AgentLock.Locked) {
		return nil, cmp.Or(ctx.Err(), zone.ErrNotReady)
	}
	defer shm.UnlockSpin(&cp.AgentLock.Locked)
	entities := make([]entityRef, count)
	for idx := range entities {
		entities[idx] = entityOf(idx)
	}
	owners := make([]*layout.Agent, 0, count)
	for _, entity := range entities {
		if entity.Owner != nil && !agent.IsCurrentEntityOwner(cp, entity.Owner) {
			releaseOwners(owners)
			return nil, fmt.Errorf("%s %s: %w", kind, entity, ErrSupersededOwner)
		}
		if entity.Owner != nil {
			atomic.AddUint64(&entity.Owner.LoadedEntityCount, 1)
		}
		owners = append(owners, entity.Owner)
	}
	for _, entity := range entities {
		key := identity{entity.Type, entity.Name}
		if _, ok := seen[key]; ok {
			releaseOwners(owners)
			return nil, fmt.Errorf("%s %s: %w", kind, entity, ErrRepeated)
		}
		seen[key] = struct{}{}
	}
	return owners, nil
}

// releaseOwners drops the holds an update took on its configurations'
// agents.
func releaseOwners(owners []*layout.Agent) {
	for _, owner := range owners {
		if owner != nil {
			atomic.AddUint64(&owner.LoadedEntityCount, ^uint64(0))
		}
	}
}

// install proposes a built generation to the dataplane, publishes it once
// accepted and revalidated, then retires the previous generation.
func install(instance *zone.Instance, gen, old *layout.CpConfigGen, opts updateOptions) error {
	cp, dp := instance.Cp, instance.Dp
	if err := opts.Context.Err(); err != nil {
		return err
	}
	if err := propose(instance, gen, opts.Deliver); err != nil {
		return err
	}

	// Attach takes the agent lock before the generation lock in this order.
	if opts.Writer != nil {
		if !instance.LockContext(opts.Context, &cp.AgentLock.Locked) {
			return cmp.Or(opts.Context.Err(), zone.ErrNotReady)
		}
		if !agent.IsCurrent(cp, opts.Writer) {
			shm.UnlockSpin(&cp.AgentLock.Locked)
			return ErrSupersededOwner
		}
	}
	var err error
	if instance.LockContext(opts.Context, &cp.GenLock.Locked) {
		err = commitGeneration(instance, gen, opts)
		shm.UnlockSpin(&cp.GenLock.Locked)
	} else {
		err = cmp.Or(opts.Context.Err(), zone.ErrNotReady)
	}
	if opts.Writer != nil {
		shm.UnlockSpin(&cp.AgentLock.Locked)
	}
	if err != nil {
		return err
	}
	if dp.ExternalWorkerRounds {
		// Publication is irreversible. A failed harness keeps the error
		// and may still hold the previous worker contexts.
		if err := opts.Deliver(dp, gen); err != nil {
			return nil
		}
	} else if !waitForWorkers(instance, gen) {
		// Publication cannot be undone. Keep the previous worker contexts.
		return nil
	}
	retire(cp, old)
	return nil
}

// propose hands a built generation to the dataplane and returns its
// verdict, as dp_config_propose_gen does.
//
// The verdict goes back to pending before the proposal, which a dataplane
// with workers of its own takes from the proposal slot and answers on its
// assigner thread. The wait for it yields first, then sleeps a
// millisecond between checks, with no timeout. A harness is delivered the
// generation instead, which it prepares under its round lock.
func propose(instance *zone.Instance, gen *layout.CpConfigGen, deliver Deliver) error {
	cp, dp := instance.Cp, instance.Dp
	gen.Verdict = layout.CpConfigGenVerdict{Worker: -1}
	atomic.StoreUint32(&gen.Verdict.State, layout.CpConfigGenVerdictPending)
	cp.Proposal.Store(gen)
	if dp.ExternalWorkerRounds {
		err := deliver(dp, gen)
		cp.Proposal.Store(nil)
		switch atomic.LoadUint32(&gen.Verdict.State) {
		case layout.CpConfigGenVerdictAccepted:
			return err
		case layout.CpConfigGenVerdictRefused:
			return newPrepareError(gen)
		}
		if err == nil {
			err = fmt.Errorf("the delivery left generation %d unanswered", gen.Gen)
		}
		return err
	}

	for attempt := 0; ; attempt++ {
		switch atomic.LoadUint32(&gen.Verdict.State) {
		case layout.CpConfigGenVerdictAccepted:
			return nil
		case layout.CpConfigGenVerdictRefused:
			return newPrepareError(gen)
		}
		if attempt < 1024 {
			runtime.Gosched()
			continue
		}
		if instance.DataplaneExited() {
			cp.Proposal.Store(nil)
			return zone.ErrNotReady
		}
		time.Sleep(time.Millisecond)
	}
}

func commitGeneration(instance *zone.Instance, gen *layout.CpConfigGen, opts updateOptions) error {
	if opts.InstallCheck != nil {
		if err := opts.InstallCheck(); err != nil {
			return err
		}
	}
	if len(opts.Reservations) != 0 {
		var attempted int
		defer func() {
			for attempted > 0 {
				attempted--
				opts.Reservations[attempted].Release()
			}
		}()
		for _, reservation := range opts.Reservations {
			attempted++
			if err := reservation.Acquire(); err != nil {
				return err
			}
		}
	}
	// After acceptance the assigner no longer reads the candidate. A failed
	// ownership query can now abort the install, unlike a pending proposal.
	if instance.MonitorsDataplane() && !instance.DataplaneAlive() {
		return zone.ErrNotReady
	}
	if opts.Install != nil {
		opts.Install()
	}
	instance.Cp.CpConfigGen.Store(gen)
	if opts.Published != nil {
		opts.Published()
	}
	return nil
}

// retire drops the publication's reference to a replaced generation and
// frees it unless a reader still pins it.
//
// A pinning reader's release frees it then. The agents the free leaves
// unreferenced are reclaimed by the sweep the configuration lock's holder
// makes before leaving.
func retire(cp *layout.CpConfig, old *layout.CpConfigGen) {
	if atomic.AddUint64(&old.Refcnt, ^uint64(0)) == 0 {
		teardown.FreeGeneration(cp, old)
	}
}

// waitForWorkers returns once every worker took its context of the
// generation and acknowledged it, as dp_config_wait_for_gen waits.
//
// Only confirmed exit permits abandoning the wait without acknowledgment.
func waitForWorkers(instance *zone.Instance, gen *layout.CpConfigGen) bool {
	dp := instance.Dp
	workers := registry.Slice(dp.Workers.Get(), dp.WorkerCount)
	roots := registry.Slice(gen.ConfigGenEctxs.Get(), gen.ConfigGenEctxCount)
	for idx := range workers {
		worker := workers[idx].Get()
		expected := roots[idx].Get()
		for attempt := 0; ; attempt++ {
			if worker.ConfigGenEctx.Load() == expected && atomic.LoadUint64(&worker.Gen) == gen.Gen {
				break
			}
			if attempt < 1024 {
				runtime.Gosched()
				continue
			}
			if instance.DataplaneExited() {
				return false
			}
			time.Sleep(time.Millisecond)
		}
	}
	return true
}
