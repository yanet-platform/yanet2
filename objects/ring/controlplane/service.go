package ring

// One lock covers each request that reads or changes the registry.
//
// The request holds the lock from start to end. This includes taking and
// releasing a lease, and a read joining the readers of a ring. So a delete
// cannot overlap with a create of the same name, or with a new lease on the
// same handle. Without this, a consumer could bind by handle to a ring that
// the dataplane no longer has.

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"

	flatbuffers "github.com/google/flatbuffers/go"
	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	"github.com/yanet-platform/yanet2/controlplane/crud"
	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	ringfb "github.com/yanet-platform/yanet2/objects/ring/controlplane/ringfb/v1"
	"github.com/yanet-platform/yanet2/objects/ring/controlplane/ringshm"
)

// Handle identifies one ring from its create to its delete.
//
// If a ring is deleted and then created again under the same name, the new
// ring gets a new handle. A lease taken for the old handle never matches
// the new ring.
type Handle uint64

// ErrHandleGone is wrapped by Acquire's error when the name no longer maps
// to the given handle: the ring was deleted, possibly recreated under the
// same name with a new handle, between a caller's lookup and its acquire.
//
// A caller distinguishes this race, which it may treat as "the ring is
// gone", from any other reason Acquire could fail.
var ErrHandleGone = errors.New("ring handle no longer exists")

// Lease blocks the delete of one ring handle until Release.
//
// A consumer takes a lease through RingService.Acquire for as long as it
// needs the ring to stay, such as from resolving a ring by name until its
// configuration that links the ring is published. A stream reading a ring
// takes none: deleting the ring ends the stream. Release is the only way to
// remove the block. It is safe to call more than once. It only affects the
// handle the lease was taken for.
type Lease struct {
	handle  Handle
	object  *ringshm.Ring
	once    sync.Once
	release func()
}

// Handle returns the handle this lease pins.
func (m *Lease) Handle() Handle {
	return m.handle
}

// Object returns the ring object this lease pins.
//
// It is valid while the lease is held. A consumer that holds the lease
// past Release must not keep using the value Object returned: the ring
// may be freed as soon as no lease pins it any more.
func (m *Lease) Object() *ringshm.Ring {
	return m.object
}

// Release removes this lease's block on delete.
//
// It is safe to call more than once.
func (m *Lease) Release() {
	m.once.Do(m.release)
}

// errRingDeleted is the cause that ends the life of a ring being deleted.
//
// It tells the ring's readers why their read ended, apart from a shutdown.
var errRingDeleted = errors.New("ring deleted")

// ringEntry is one registered ring.
//
// Its fields are set once at create. Only the service, while it holds its
// lock, replaces an entry or removes it from the registry; reads join and
// leave its readers, and its life ends.
type ringEntry struct {
	Handle Handle
	Name   string
	Object *ringshm.Ring
	// life ends when the ring is deleted, which ends every read of it, or
	// when the service shuts down.
	life context.Context
	stop context.CancelCauseFunc
	// readers counts the reads that still read the ring's memory.
	//
	// A read joins only while the entry is registered, and through the
	// service lock. A delete ends the reads and waits for the count to reach
	// zero before it frees the ring.
	readers sync.WaitGroup
}

// newRingEntry is the entry of a ring the service just created.
//
// The entry lives as long as the service does, or until it is deleted.
func newRingEntry(life context.Context, handle Handle, name string, object *ringshm.Ring) *ringEntry {
	entryLife, stop := context.WithCancelCause(life)
	return &ringEntry{
		Handle: handle,
		Name:   name,
		Object: object,
		life:   entryLife,
		stop:   stop,
	}
}

// JoinReaders makes the caller a reader of the ring: a delete of the ring
// waits until the caller is a reader no more.
func (m *ringEntry) JoinReaders() {
	m.readers.Add(1)
}

// LeaveReaders ends what JoinReaders began: the caller reads the ring no
// more.
func (m *ringEntry) LeaveReaders() {
	m.readers.Done()
}

// Reading returns the context of a read of the ring, ended by the context
// given, by a delete of the ring and by a shutdown of the service.
func (m *ringEntry) Reading(ctx context.Context) (context.Context, context.CancelFunc) {
	ctx, cancel := context.WithCancel(ctx)
	stop := context.AfterFunc(m.life, cancel)
	return ctx, func() {
		stop()
		cancel()
	}
}

// Deleted reports whether the ring was deleted, as a shutdown of the
// service also ends its life without deleting it.
func (m *ringEntry) Deleted() bool {
	return errors.Is(context.Cause(m.life), errRingDeleted)
}

// EndReads ends every read of the ring and returns once they stopped
// reading its memory.
//
// The caller holds the service lock, so no read joins the ring meanwhile:
// a read joins only through the lock, and only while the ring is registered.
func (m *ringEntry) EndReads() {
	m.stop(errRingDeleted)
	m.readers.Wait()
}

// Option configures a RingService.
type Option func(*options)

type options struct {
	UpdateOptions []cpconfig.UpdateOption
	Log           *zap.Logger
}

func newOptions() *options {
	return &options{
		Log: zap.NewNop(),
	}
}

// WithUpdateOptions passes the options to every publication and delete of
// a ring.
//
// A dataplane whose workers take their contexts themselves needs none.
func WithUpdateOptions(updates ...cpconfig.UpdateOption) Option {
	return func(o *options) {
		o.UpdateOptions = updates
	}
}

// WithLog sets the ring service logger.
func WithLog(log *zap.Logger) Option {
	return func(o *options) {
		o.Log = log
	}
}

// RingService implements the gRPC service for standalone named rings.
//
// It owns every ring it creates. It is the only code that frees a ring. It
// also gives out the leases that a consumer uses to bind to a ring by
// handle, and streams the records of a ring to its readers. A reader holds
// no lease: deleting the ring ends its streams with NotFound.
type RingService struct {
	ringfb.UnimplementedRingServiceServer

	mu      sync.Mutex
	agent   *agent.Agent
	options []cpconfig.UpdateOption
	rings   map[string]*ringEntry
	// leases counts the active leases of each handle.
	//
	// It holds only positive counts. A missing key means zero. Each lease
	// decrements its count at most once. A delete never removes a handle
	// whose count is positive. So every decrement matches an earlier
	// increment.
	leases     map[Handle]int
	nextHandle Handle
	// life is the parent of the life of every registered ring, so a
	// shutdown ends every read of a ring.
	life context.Context
	stop context.CancelFunc
	// deferred holds deleted entries that could not be freed yet.
	//
	// The free was refused because a live configuration generation still
	// referenced the ring. Nothing else keeps track of these entries. The
	// service tries to free them again before every create and delete,
	// after a successful delete and on an explicit reclaim.
	deferred []*ringEntry
	log      *zap.Logger
}

// NewRingService creates a new RingService that builds and publishes its
// rings through the agent.
func NewRingService(owner *agent.Agent, opts ...Option) *RingService {
	o := newOptions()
	for _, opt := range opts {
		opt(o)
	}

	life, stop := context.WithCancel(context.Background())
	return &RingService{
		agent:   owner,
		options: o.UpdateOptions,
		rings:   map[string]*ringEntry{},
		leases:  map[Handle]int{},
		life:    life,
		stop:    stop,
		log:     o.Log,
	}
}

// All successful writes of a given method share one immutable empty reply.
var created = func() *xgrpc.FlatBuffer[ringfb.CreateRingResponse] {
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&ringfb.CreateRingResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ringfb.CreateRingResponse](builder)
}()

var deleted = func() *xgrpc.FlatBuffer[ringfb.DeleteRingResponse] {
	builder := flatbuffers.NewBuilder(32)
	builder.Finish((&ringfb.DeleteRingResponseT{}).Pack(builder))
	return xgrpc.TakeFlatBuffer[ringfb.DeleteRingResponse](builder)
}()

// CreateRing creates a named ring or, when allowed, preserves a managed match.
//
// A matching managed ring keeps its records, readers, handle and leases
// without publication. Managed conflicts return AlreadyExists. A published
// ring the service does not manage, as one an earlier control plane left
// behind, is replaced with a new empty ring of the requested parameters,
// whatever the request allows.
func (m *RingService) CreateRing(
	ctx context.Context,
	req *ringfb.CreateRingRequest,
) (*xgrpc.FlatBuffer[ringfb.CreateRingResponse], error) {
	name := string(req.Name())
	publishBatch := req.PublishBatchOrDefault()

	m.mu.Lock()
	defer m.mu.Unlock()

	// Releasing the drained deferred rings first leaves their memory to the
	// new ring, and a failing create cannot keep them.
	m.reclaimDeferred()

	if entry, exists := m.rings[name]; exists {
		if !req.AllowExisting() {
			return nil, status.Errorf(codes.AlreadyExists, "ring %q already exists", name)
		}
		actualCapacity := entry.Object.Capacity()
		actualBatch := entry.Object.PublishBatch()
		if uint64(actualCapacity) != req.Capacity() || actualBatch != publishBatch {
			return nil, status.Errorf(
				codes.AlreadyExists,
				"ring %q already exists with capacity %d and publish_batch %d; requested capacity %d and publish_batch %d",
				name, actualCapacity, actualBatch, req.Capacity(), publishBatch,
			)
		}
		return created, nil
	}

	capacity := uint32(req.Capacity())
	object, err := ringshm.NewRing(m.agent, name, capacity, publishBatch)
	if err != nil {
		if !errors.Is(err, ringshm.ErrInvalidRing) && !errors.Is(err, cpconfig.ErrInvalidName) {
			m.log.Error("failed to create ring object", zap.String("ring", name), zap.Error(err))
		}
		return nil, crud.PublishError(name,
			fmt.Errorf("failed to create ring %q: %w", name, err), ringshm.ErrInvalidRing,
		)
	}

	err = cpconfig.UpdateObjects(m.agent.Instance, []*layout.CpObject{object.Object()}, m.options...)
	if err != nil {
		if err := object.Free(); err != nil {
			m.log.Error("failed to free unpublished ring", zap.String("ring", name), zap.Error(err))
		}
		m.log.Error("failed to publish ring", zap.String("ring", name), zap.Error(err))
		return nil, crud.PublishError(name, fmt.Errorf("failed to publish ring %q: %w", name, err))
	}

	m.nextHandle++
	m.rings[name] = newRingEntry(m.life, m.nextHandle, name, object)

	m.log.Info("created ring",
		zap.String("ring", name),
		zap.Uint32("capacity", capacity),
		zap.Uint32("publish_batch", publishBatch),
	)
	return created, nil
}

// ShowRing returns one named ring: its name, per-worker capacity and
// publish batch.
func (m *RingService) ShowRing(
	ctx context.Context,
	req *ringfb.ShowRingRequest,
) (*xgrpc.FlatBuffer[ringfb.ShowRingResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.rings[string(req.Name())]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "ring %q not found", string(req.Name()))
	}

	builder := flatbuffers.NewBuilder(128)
	info := ringInfo(builder, entry)
	ringfb.ShowRingResponseStart(builder)
	ringfb.ShowRingResponseAddRing(builder, info)
	builder.Finish(ringfb.ShowRingResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ringfb.ShowRingResponse](builder), nil
}

// ListRings returns every registered ring, sorted by name.
//
// Each ring has the same fields that ShowRing returns.
func (m *RingService) ListRings(
	ctx context.Context,
	req *ringfb.ListRingsRequest,
) (*xgrpc.FlatBuffer[ringfb.ListRingsResponse], error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	builder := flatbuffers.NewBuilder(32 + 64*len(m.rings))
	offsets := make([]flatbuffers.UOffsetT, len(m.rings))
	for idx, name := range slices.Sorted(maps.Keys(m.rings)) {
		offsets[idx] = ringInfo(builder, m.rings[name])
	}
	rings := builder.CreateVectorOfTables(offsets)
	ringfb.ListRingsResponseStart(builder)
	ringfb.ListRingsResponseAddRings(builder, rings)
	builder.Finish(ringfb.ListRingsResponseEnd(builder))
	return xgrpc.TakeFlatBuffer[ringfb.ListRingsResponse](builder), nil
}

func ringInfo(builder *flatbuffers.Builder, entry *ringEntry) flatbuffers.UOffsetT {
	name := builder.CreateString(entry.Name)
	ringfb.RingInfoStart(builder)
	ringfb.RingInfoAddName(builder, name)
	ringfb.RingInfoAddCapacity(builder, uint64(entry.Object.Capacity()))
	ringfb.RingInfoAddPublishBatch(builder, entry.Object.PublishBatch())
	return ringfb.RingInfoEnd(builder)
}

// DeleteRing removes a named ring.
//
// The delete is refused in two cases: a lease from Acquire holds the ring,
// or a published module config links the ring by name. In both cases the
// ring stays registered and usable; the caller lets the lease go or updates
// the linking module, then retries. A stream reading the ring holds no
// lease: the delete ends it with NotFound and returns once it stopped
// reading, so the ring is never freed under its readers.
func (m *RingService) DeleteRing(
	ctx context.Context,
	req *ringfb.DeleteRingRequest,
) (*xgrpc.FlatBuffer[ringfb.DeleteRingResponse], error) {
	name := string(req.Name())

	m.mu.Lock()
	defer m.mu.Unlock()

	m.reclaimDeferred()

	entry, ok := m.rings[name]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "ring %q not found", name)
	}

	if leaseCount := m.leases[entry.Handle]; leaseCount > 0 {
		return nil, status.Errorf(
			codes.FailedPrecondition,
			"ring %q is pinned by %d active lease(s)",
			name, leaseCount,
		)
	}

	if err := cpconfig.DeleteObject(m.agent.Instance, ringshm.ObjectType, name, m.options...); err != nil {
		switch {
		case errors.Is(err, cpconfig.ErrObjectLinked):
			m.log.Warn("ring deletion refused while linked",
				zap.String("ring", name), zap.Error(err))
			return nil, status.Errorf(
				codes.FailedPrecondition,
				"ring %q is linked by a published module config; update or delete the linking module first: %v",
				name, err,
			)
		case errors.Is(err, cpconfig.ErrNotFound) || m.absent(name):
			// The dataplane has nothing left to unpublish.
			//
			// Drop the entry below. Nothing else would ever remove it
			// from the registry.
			m.log.Warn("ring already absent from the dataplane; dropping it",
				zap.String("ring", name), zap.Error(err))
		default:
			// The ring is still published. Keep the entry so that a
			// retry can finish the delete.
			m.log.Error("failed to delete ring", zap.String("ring", name), zap.Error(err))
			return nil, status.Errorf(codes.Internal, "failed to delete ring %q: %v", name, err)
		}
	}

	// The reads of the ring see its life end and leave before the ring is
	// freed: a reader copies its memory. The lock stays held until the ring
	// leaves the registry, so no read joins it in between.
	entry.EndReads()

	// The ring is out of the published generation.
	//
	// The old generation may still be live. First try again to free the
	// deferred rings. Then free this one, or defer it too.
	m.reclaimDeferred()
	m.freeOrDefer(entry)
	delete(m.rings, name)
	delete(m.leases, entry.Handle)

	m.log.Info("deleted ring", zap.String("ring", name))
	return deleted, nil
}

// absent reports whether the published generation holds no ring of the
// name; a failed lookup reports the ring present.
func (m *RingService) absent(name string) bool {
	exists, err := ringshm.Exists(m.agent.Instance, name)
	return err == nil && !exists
}

// LookupHandle returns the handle registered under a name.
//
// A consumer uses it to turn a configured ring name into the handle it
// binds through.
func (m *RingService) LookupHandle(name string) (Handle, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.rings[name]
	if !ok {
		return 0, false
	}
	return entry.Handle, true
}

// Acquire blocks the delete of the named ring and returns a lease.
//
// It succeeds only if the name still maps to the given handle. Acquire
// fails once that ring is deleted, even if a new ring exists under the
// same name. The new ring got its own handle when it was created.
// Releasing the lease removes the block.
func (m *RingService) Acquire(name string, handle Handle) (*Lease, error) {
	m.mu.Lock()
	defer m.mu.Unlock()

	entry, ok := m.rings[name]
	if !ok || entry.Handle != handle {
		return nil, fmt.Errorf("ring %q handle %d no longer exists: %w", name, handle, ErrHandleGone)
	}

	m.leases[handle]++
	return &Lease{
		handle: handle,
		object: entry.Object,
		release: func() {
			m.mu.Lock()
			defer m.mu.Unlock()
			if m.leases[handle] <= 1 {
				delete(m.leases, handle)
			} else {
				m.leases[handle]--
			}
		},
	}, nil
}

// freeOrDefer frees the ring of an entry that is no longer published.
//
// If a live generation still references the ring, the free is refused and
// the entry is deferred. Any other failure is logged, and the memory is
// leaked so that it is never freed twice. The caller holds the service
// lock.
func (m *RingService) freeOrDefer(entry *ringEntry) {
	if err := entry.Object.Free(); err != nil {
		if errors.Is(err, cpconfig.ErrStillReferenced) {
			m.deferred = append(m.deferred, entry)
			return
		}
		m.log.Error("failed to free ring", zap.String("ring", entry.Name), zap.Error(err))
	}
}

// ReclaimDeferred tries again to free every deferred ring.
//
// It keeps only the rings that a live generation still references. A ring
// whose free fails for another reason is logged and dropped. The service
// runs it before every create and delete and after a successful delete.
// Other code may call it at any time.
func (m *RingService) ReclaimDeferred() {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.reclaimDeferred()
}

// reclaimDeferred is ReclaimDeferred without taking the lock.
//
// The caller holds the service lock.
func (m *RingService) reclaimDeferred() {
	kept := m.deferred[:0]
	for _, entry := range m.deferred {
		if err := entry.Object.Free(); err != nil {
			if errors.Is(err, cpconfig.ErrStillReferenced) {
				kept = append(kept, entry)
			} else {
				m.log.Error("failed to free deferred ring", zap.String("ring", entry.Name), zap.Error(err))
			}
		}
	}
	clear(m.deferred[len(kept):])
	m.deferred = kept
}
