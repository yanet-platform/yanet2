//go:build linux && (amd64 || arm64)

package cpconfig

import (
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
	// Kind is what refused: "module", "device", "object", or empty for the whole
	// generation.
	Kind string
	// Type and Name identify the configuration item that refused.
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
	case layout.CpConfigGenVerdictDevice:
		refusal.Kind = "device"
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

// Deliver prepares a proposal under the harness round lock. A second call
// switches workers after publication or releases the aborted contexts.
//
// It answers through the generation's verdict and returns an error for a
// refusal or a failed delivery.
type Deliver func(dp *layout.DpConfig, gen *layout.CpConfigGen) error

// UpdateOption configures an update or a delete.
type UpdateOption func(*updateOptions)

type updateOptions struct {
	Context         context.Context
	LockTimeout     time.Duration
	Deliver         Deliver
	GenerationCheck GenerationCheck
	InstallChecks   []func() error
	Reservations    []installReservation
	Installs        []func()
	Published       []func()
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
	return func(options *updateOptions) {
		options.InstallChecks = append(options.InstallChecks, check)
	}
}

// WithInstall commits prepared shared-memory links under the generation lock.
//
// All fallible work must precede this callback. It must not block or allocate.
func WithInstall(commit func()) UpdateOption {
	return func(options *updateOptions) {
		options.Installs = append(options.Installs, commit)
	}
}

// WithPublished materializes links described by the committed generation
// before readers can pin it. Callbacks must not block, allocate or fail.
func WithPublished(commit func()) UpdateOption {
	return func(options *updateOptions) {
		options.Published = append(options.Published, commit)
	}
}

// WithLockContext cancels lock waits before proposal. Once submitted, a
// candidate must remain allocated until the assigner returns its verdict.
func WithLockContext(ctx context.Context) UpdateOption {
	return func(m *updateOptions) { m.Context = ctx }
}

// WithLockTimeout bounds each lock wait independently of worker preparation.
// The shortest positive timeout wins.
func WithLockTimeout(timeout time.Duration) UpdateOption {
	return func(m *updateOptions) {
		if timeout > 0 && (m.LockTimeout == 0 || timeout < m.LockTimeout) {
			m.LockTimeout = timeout
		}
	}
}

func (m updateOptions) LockContext() (context.Context, context.CancelFunc) {
	if m.LockTimeout <= 0 {
		return m.Context, func() {}
	}
	return context.WithTimeout(m.Context, m.LockTimeout)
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

// LockContext returns the caller's lock context for a more restrictive deadline.
func LockContext(options []UpdateOption) context.Context {
	opts := updateOptions{Context: context.Background()}
	for _, option := range options {
		option(&opts)
	}
	return opts.Context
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

// CreateObjectWithModule publishes a first link and its object together.
// A competing creation wins
// without replacing its object or installing the losing module.
func CreateObjectWithModule(instance *zone.Instance, object *layout.CpObject, module *layout.CpModule, options ...UpdateOption) error {
	if object == nil || module == nil {
		return ErrPrecondition
	}
	kind, name := shm.String(object.Type[:]), shm.String(object.Name[:])
	return publish(instance, options, change{
		Kind:  "module",
		Count: 2,
		Entity: func(idx int) entityRef {
			if idx == 1 {
				return entityRef{Owner: object.Entity.Agent.Get(), Type: "object:" + kind, Name: name}
			}
			return entityRef{Owner: module.Entity.Agent.Get(), Type: shm.String(module.Type[:]), Name: shm.String(module.Name[:])}
		},
		Put: func(m *build) error {
			if _, found := registry.LookupObjectIndex(&m.gen.ObjectRegistry, kind, name); found {
				return ErrObjectReplaced
			}
			if err := m.upsertObject(object); err != nil {
				return err
			}
			return m.putModules([]*layout.CpModule{module})
		},
	})
}

// DeleteModule removes the module configuration of a type and name from
// the published generation, as cp_config_delete_module does.
//
// A module no chain of a device-run pipeline runs and that links no
// object leaves the workers' contexts exact, so with no reader pinning
// the generation the module leaves its registry in place and no
// generation is built. One that links objects, a pinning reader keeping
// the generation it holds whole, or a generation check asked, publishes
// a generation without the module instead, and the call returns once
// every worker runs it. A type or name its field cannot hold whole is
// refused before the instance is touched. A module the published
// generation does not hold is refused as not found, and one a chain of a
// device-run pipeline still runs as missing, before anything is built or
// removed.
func DeleteModule(instance *zone.Instance, moduleType, name string, options ...UpdateOption) error {
	if err := CheckModuleNames(moduleType, name); err != nil {
		return err
	}
	// The same removal serves the copy a publication builds and the
	// published generation a cut empties.
	remove := func(gen *layout.CpConfigGen) error {
		if !registry.ReplaceEntity(
			&gen.ModuleRegistry.EntityRegistry, moduleHash, registry.ModuleKeyHash(moduleType, name),
			registry.ModuleMatch(moduleType, name), nil,
		) {
			return fmt.Errorf("delete module %s:%s from registry", moduleType, name)
		}
		return nil
	}
	return publish(instance, options, change{
		Check: func(old *layout.CpConfigGen) error {
			if registry.LookupModule(&old.ModuleRegistry, moduleType, name) == nil {
				return fmt.Errorf("module %s:%s: %w", moduleType, name, ErrNotFound)
			}
			if chain, function, pipeline, ran := chainRunningModule(old, moduleType, name); ran {
				return fmt.Errorf(
					"%w: module %s:%s in chain %q of function %q in pipeline %q",
					ErrMissingModule, moduleType, name, chain, function, pipeline,
				)
			}
			return nil
		},
		Cuttable: func(old *layout.CpConfigGen) bool {
			// The published trees hold a context for every object a
			// module of the registry links, whichever device reached the
			// module, so a module that links any leaves them pointing
			// past a registry its slot left.
			return registry.LookupModule(&old.ModuleRegistry, moduleType, name).ObjectCount == 0
		},
		Put: func(m *build) error { return remove(m.gen) },
		Cut: remove,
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
	// Cuttable gates the cut on the contexts the published generation
	// built, and only a delete gives one: it reports whether cutting
	// leaves them exact, and a false answer falls back to a generation
	// published without the change.
	//
	// It runs after Check accepted the change, so the configurations it
	// looks up are published, and before anything is built. The workers'
	// contexts are built once per publication and frozen after it, so a
	// cut may not take out what justified a context at the build. A
	// module delete gives one: a module that links objects leaves their
	// contexts behind in the trees of the generation its registry slot
	// leaves, built for its links whichever device reached it, so a
	// linking module publishes a generation instead.
	Cuttable func(old *layout.CpConfigGen) bool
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
// included, unless the caller cancels. An eligible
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

	ctx, cancel := opts.LockContext()
	defer cancel()
	lock := instance.LockConfig(ctx)
	if lock == nil {
		return ctx.Err()
	}
	defer lock.Unlock()
	defer func() {
		ctx, cancel := opts.LockContext()
		defer cancel()
		if instance.LockContext(ctx, &cp.AgentLock.Locked) {
			teardown.SweepAgentsLocked(cp)
			shm.UnlockSpin(&cp.AgentLock.Locked)
		}
	}()

	var owners []*layout.Agent
	if update.Entity != nil {
		var err error
		ctx, cancel := opts.LockContext()
		defer cancel()
		if owners, err = holdEntities(ctx, instance, update.Kind, update.Count, update.Entity); err != nil {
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
	if update.Cut != nil && opts.GenerationCheck == nil &&
		len(opts.InstallChecks) == 0 && len(opts.Reservations) == 0 && len(opts.Installs) == 0 && len(opts.Published) == 0 &&
		(update.Cuttable == nil || update.Cuttable(old)) {
		ctx, cancel := opts.LockContext()
		defer cancel()
		cut, err := unpinned(ctx, instance, old, update.Cut)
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
// object or a module allocates and frees nothing; a cut of a function or
// a pipeline frees the one its registry's reference was the last, through
// the allocator that storage lives on, so the lock is held for the
// removal and its frees alone. The caller holds the configuration lock.
func unpinned(ctx context.Context, instance *zone.Instance, gen *layout.CpConfigGen, cut func(*layout.CpConfigGen) error) (bool, error) {
	cp := instance.Cp
	if !instance.LockContext(ctx, &cp.GenLock.Locked) {
		return false, ctx.Err()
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
		return nil, ctx.Err()
	}
	entities := make([]entityRef, count)
	for idx := range entities {
		entities[idx] = entityOf(idx)
	}
	owners := make([]*layout.Agent, 0, count)
	for _, entity := range entities {
		if entity.Owner != nil && !agent.IsCurrent(cp, entity.Owner) {
			shm.UnlockSpin(&cp.AgentLock.Locked)
			releaseOwners(owners)
			return nil, fmt.Errorf("%s %s: %w", kind, entity, ErrSupersededOwner)
		}
		if entity.Owner != nil {
			atomic.AddUint64(&entity.Owner.LoadedEntityCount, 1)
		}
		owners = append(owners, entity.Owner)
	}
	shm.UnlockSpin(&cp.AgentLock.Locked)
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
func install(instance *zone.Instance, gen, old *layout.CpConfigGen, opts updateOptions) (err error) {
	cp := instance.Cp
	if err := opts.Context.Err(); err != nil {
		return err
	}
	gen.Verdict = layout.CpConfigGenVerdict{Worker: -1}
	defer func() {
		if err != nil && atomic.LoadUint32(&gen.Verdict.State) == layout.CpConfigGenVerdictAccepted {
			if abortErr := submit(instance, gen, opts.Deliver, layout.CpConfigGenVerdictAbort); abortErr != nil {
				err = errors.Join(err, abortErr)
			}
		}
	}()
	if err := submit(instance, gen, opts.Deliver, layout.CpConfigGenVerdictPrepare); err != nil {
		return err
	}

	ctx, cancel := opts.LockContext()
	defer cancel()
	if instance.LockContext(ctx, &cp.GenLock.Locked) {
		err = commitGeneration(instance, gen, opts)
		shm.UnlockSpin(&cp.GenLock.Locked)
	} else {
		err = ctx.Err()
	}
	if err != nil {
		return err
	}
	// Only the instance acknowledgement covers the previous contexts' release.
	if submit(instance, gen, opts.Deliver, layout.CpConfigGenVerdictAccepted) == nil {
		retire(cp, old)
	}
	return nil
}

// submit waits until the assigner has stopped using the proposal.
// A switch is irreversible and completes only after all workers acknowledge it.
func submit(instance *zone.Instance, gen *layout.CpConfigGen, deliver Deliver, phase uint32) error {
	cp, dp := instance.Cp, instance.Dp
	atomic.StoreUint32(&gen.Verdict.State, phase)
	if !dp.ExternalWorkerRounds || phase != layout.CpConfigGenVerdictAccepted {
		cp.Proposal.Store(gen)
	}
	if dp.ExternalWorkerRounds {
		err := deliver(dp, gen)
		cp.Proposal.Store(nil)
		if atomic.LoadUint32(&gen.Verdict.State) == layout.CpConfigGenVerdictRefused {
			return newPrepareError(gen)
		}
		if err != nil {
			return err
		}
	}
	for attempt := 0; ; attempt++ {
		state := atomic.LoadUint32(&gen.Verdict.State)
		if state == layout.CpConfigGenVerdictRefused {
			return newPrepareError(gen)
		}
		switch phase {
		case layout.CpConfigGenVerdictPrepare:
			if state == layout.CpConfigGenVerdictAccepted {
				return nil
			}
		case layout.CpConfigGenVerdictAbort:
			if state == layout.CpConfigGenVerdictNone {
				return nil
			}
		default:
			if atomic.LoadUint64(&dp.CompletedGen) == gen.Gen {
				return nil
			}
		}
		if dp.ExternalWorkerRounds {
			return fmt.Errorf("the delivery left generation %d unanswered", gen.Gen)
		}
		if attempt < 1024 {
			runtime.Gosched()
			continue
		}
		time.Sleep(time.Millisecond)
	}
}

func commitGeneration(instance *zone.Instance, gen *layout.CpConfigGen, opts updateOptions) error {
	for _, check := range opts.InstallChecks {
		if err := check(); err != nil {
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
	for _, commit := range opts.Installs {
		commit()
	}
	zone.FreezeStageCounters(gen)
	instance.Cp.CpConfigGen.Store(gen)
	for _, commit := range opts.Published {
		commit()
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

// PinOwner pins the publication and checks that owner is still current.
// Writers also hold the agent through candidate cleanup and must call DestroyReleasedContext.
func PinOwner(ctx context.Context, owner *agent.Agent, writing bool) (*zone.Generation, error) {
	instance := owner.Instance
	generation, err := instance.PinContext(ctx)
	if err != nil {
		return nil, err
	}
	control := instance.Cp
	if !instance.LockContext(ctx, &control.AgentLock.Locked) {
		generation.ReleaseContext(ctx)
		return nil, ctx.Err()
	}
	current := agent.IsCurrent(control, owner.Agent)
	if current && writing {
		atomic.AddUint64(&owner.Agent.LoadedEntityCount, 1)
	}
	shm.UnlockSpin(&control.AgentLock.Locked)
	if !current {
		generation.ReleaseContext(ctx)
		return nil, ErrSupersededOwner
	}
	return generation, nil
}
