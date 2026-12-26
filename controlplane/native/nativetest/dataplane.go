//go:build linux && (amd64 || arm64)

package nativetest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/c2h5oh/datasize"
	"golang.org/x/sync/errgroup"
	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// packetMemory sizes the packet zone after the control-plane zone.
//
// It holds the worker's pool and custom packets. Benchmark batches have
// their own sparse arena beyond the request scratch space.
const packetMemory = 64 << 20

// scratchMemory sizes the arena after the packet zone that each request's
// arrays are staged in.
//
// The largest is a round's frames: one for each mbuf of the harness's
// pool, each as long as an mbuf's data room, with their table and devices.
const scratchMemory = 32 << 20

const (
	// HelperEnv names a helper binary to run in place of the one the
	// build directory holds.
	HelperEnv = "YANET_NATIVE_DATAPLANE"
	// KeepEnv names a directory where each dataplane's storage is a new
	// file, kept after the test for inspection, in place of anonymous
	// memory.
	KeepEnv = "YANET_NATIVE_DATAPLANE_KEEP"
	// MemfdName is the name the kernel shows for anonymous storage.
	MemfdName = "yanet-native-dataplane"
)

// outputDelay bounds the wait for the helper's error output after it
// exited, should a process it started still hold that output.
const outputDelay = 10 * time.Second

// The helper's places in the module's build directory: the module's own
// build of yanet2, and the build of yanet2 as its meson subproject of that
// name.
const (
	helperBuildPath      = "tests/native/dataplane-helper"
	helperSubprojectPath = "subprojects/yanet2/tests/native/dataplane-helper"
)

// sanitizerOptions make any report of the helper's sanitizers halt it and
// end it with a nonzero exit status or a signal, whatever the inherited
// options say: they are appended to those, and the last value of an option
// wins.
var sanitizerOptions = []struct {
	Name  string
	Value string
}{
	{Name: "ASAN_OPTIONS", Value: "halt_on_error=1:detect_leaks=1:exitcode=1"},
	{Name: "UBSAN_OPTIONS", Value: "halt_on_error=1:print_stacktrace=1:exitcode=1"},
	{Name: "LSAN_OPTIONS", Value: "detect_leaks=1:exitcode=1"},
}

// Config is the dataplane a helper runs.
type Config struct {
	// Workers is the worker count; zero means one.
	Workers int
	// PacketRecircLimit bounds redirects across a packet lineage; zero
	// keeps the dataplane default. Nonzero limits must be from 4 to 256.
	PacketRecircLimit uint16
	// ReclaimLostPackets frees inputs this process built and a round left
	// on neither result list; the harness's pool frees its own at quit.
	// Enable only for modules that never retain packets between rounds.
	ReclaimLostPackets bool
	// CPMemory and DPMemory size the control-plane and dataplane zones;
	// zero means 64 MB and 4 MB.
	CPMemory uint64
	DPMemory uint64
	// Devices names the dataplane's devices, in index order.
	Devices []string
	// Modules, DeviceTypes and ObjectTypes are the types the dataplane
	// loads.
	Modules     []string
	DeviceTypes []string
	ObjectTypes []string
	// PluginDir is the directory scanned for plugins providing any of
	// those types.
	//
	// Empty loads only the helper's built-in types. A relative path starts
	// at the build directory of the module holding the test, as the
	// helper's own place does.
	PluginDir string
	// Assignments holds each worker's device queue, in worker order.
	//
	// Empty leaves every worker on device 0 at the queue of its index.
	// Otherwise it holds one entry per worker, each on one of the devices.
	Assignments []helperproto.Assignment
}

// RoundResult holds the frames a round put out and dropped.
type RoundResult struct {
	Output [][]byte
	Drop   [][]byte
	// OutstandingMbufs counts pool allocations remaining after this round.
	OutstandingMbufs uint64
	// HeldMbufs and OutputFlags are sampled before the round releases its
	// lists.
	HeldMbufs         uint64
	OutputFlags       []uint16
	OutputDescriptors []helperproto.PacketDescriptor
	DropDescriptors   []helperproto.PacketDescriptor
}

// ErrRefused marks a request the dataplane refused, the helper staying
// usable; the error carries the errno the refusal names.
var ErrRefused = errors.New("dataplane helper refused the request")

// HelperError is a failure of the helper process: what broke, how the
// helper ended and what it wrote to its error output.
type HelperError struct {
	Err error
	// State is how the helper ended, nil while it runs.
	State *os.ProcessState
	// Stderr is the helper's error output.
	Stderr string
}

// Error describes the failure, the helper's end and its error output.
func (m *HelperError) Error() string {
	end := "running"
	if m.State != nil {
		end = m.State.String()
	}
	text := fmt.Sprintf("dataplane helper: %v (%s)", m.Err, end)
	if m.Stderr != "" {
		text += "\nhelper stderr:\n" + m.Stderr
	}
	return text
}

// Unwrap returns what broke.
func (m *HelperError) Unwrap() error {
	return m.Err
}

// Dataplane is the dataplane test harness run by a helper process on
// storage this process maps.
//
// The helper only runs the harness: this process allocates in the
// control-plane zone and publishes, and the helper delivers what it
// publishes and runs rounds. A failure of the helper fails the test.
type Dataplane struct {
	// An explicitly selected allocator mapping is borrowed, not unmapped here.
	allocatorInstance *zone.Instance
	allocatorMemory   []byte
	counterReader
	atCleanup      func(func(testing.TB))
	buildOptimized bool
	command        *exec.Cmd
	// channel carries the requests and reports, sequence the last
	// request's.
	channel  *helperproto.Channel
	sequence uint32
	benchMu  sync.Mutex
	// stderr is the helper's error output, complete once it exited.
	stderr output
	// exited closes when the helper exited and was waited for; the
	// waiter's error is then a failure of that wait other than the
	// helper's exit status.
	exited chan struct{}
	waiter errgroup.Group
	memory *helperproto.StorageMapping
	file   *os.File
	// helperBase is the address the helper maps the storage at.
	helperBase uint64
	// cpStart and cpEnd are the storage offsets of the control-plane
	// zone, which the packet zone follows.
	cpStart uint64
	cpEnd   uint64
	// packets allocates the packet zone; packetsFree is its free size
	// before any packet.
	packets     *layout.BlockAllocator
	packetsFree uintptr
	// workers and devices bound the indices a request names.
	workers            int
	devices            int
	reclaimLostPackets bool
	storage            *zone.Storage
	// abandoned keeps the storage mapped past the end of the test.
	abandoned atomic.Bool
	// scratch is the arena each request's arrays are staged in.
	scratch []byte
	// batchMemory holds helper-owned frames across callback requests.
	batchMemory []byte

	// mu orders the requests, one at a time.
	mu sync.Mutex
	// failure is the first failure of the helper or of a delivery; every
	// later request returns it and the test fails with it at its end. It
	// is read without the lock, which a request in flight may hold.
	failure atomic.Pointer[error]
	// fuzzSpoiled marks a pool a fuzzed frame left an mbuf out of, or a
	// round that ended without a verdict, so later fuzzed frames skip.
	fuzzSpoiled atomic.Bool
}

// output is the error output of a running helper.
type output struct {
	mu   sync.Mutex
	data bytes.Buffer
}

// Write appends the helper's output.
func (m *output) Write(data []byte) (int, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data.Write(data)
}

// String returns the output so far.
func (m *output) String() string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.data.String()
}

// NewDataplane starts a helper running a dataplane of the configuration
// and maps its storage; both go when the test ends.
//
// The helper is the one the environment names, or else the one in the
// build directory of the module holding the test: of its own build of
// yanet2 or, failing that, of yanet2 built as its meson subproject. A
// helper that is missing or does not start fails the test.
func NewDataplane(t testing.TB, config Config) *Dataplane {
	t.Helper()
	dataplane, err := StartDataplane(t, config)
	if err != nil {
		t.Fatalf("%v", err)
	}
	return dataplane
}

// StartDataplane starts the configured helper and returns its startup error,
// including the worker log when it refused the configuration.
// A successful dataplane is owned by the calling test.
func StartDataplane(t testing.TB, config Config) (*Dataplane, error) {
	t.Helper()
	path, err := helperPath()
	if err != nil {
		return nil, fmt.Errorf("dataplane helper: %w; build it with `meson compile -C build` or `make go-test-prepare`, or name one in %s", err, HelperEnv)
	}
	pluginDir, err := pluginPath(config.PluginDir)
	if err != nil {
		return nil, fmt.Errorf("find the plugin directory: %w", err)
	}
	if config.Workers == 0 {
		config.Workers = 1
	}
	if config.CPMemory == 0 {
		config.CPMemory = uint64(64 * datasize.MB)
	}
	if config.DPMemory == 0 {
		config.DPMemory = uint64(4 * datasize.MB)
	}
	cpEnd := config.CPMemory + config.DPMemory
	size := cpEnd + packetMemory + scratchMemory + uint64(helperproto.BatchMemory)
	if cpEnd < config.DPMemory || size < cpEnd || size > math.MaxInt64 {
		return nil, errors.New("dataplane storage exceeds address space")
	}
	if len(config.Assignments) != 0 && len(config.Assignments) != config.Workers {
		return nil, fmt.Errorf("%d assignments for %d workers", len(config.Assignments), config.Workers)
	}

	file, kept, err := openStorage(int64(size))
	if err != nil {
		return nil, fmt.Errorf("dataplane storage: %w", err)
	}
	if kept != "" {
		t.Logf("dataplane storage kept in %s", kept)
	}

	m := &Dataplane{
		exited: make(chan struct{}), file: file, cpStart: config.DPMemory, cpEnd: cpEnd, workers: config.Workers,
		devices: max(len(config.Devices), 1), reclaimLostPackets: config.ReclaimLostPackets,
	}
	m.atCleanup = func(clean func(testing.TB)) { t.Cleanup(func() { clean(t) }) }
	m.memory, err = helperproto.MapStorage(file, size, shmalloc.MaxAlign)
	if err != nil {
		return nil, fmt.Errorf("map the dataplane storage: %w", errors.Join(err, file.Close()))
	}
	if err := m.launch(path, file); err != nil {
		return nil, fmt.Errorf("start the dataplane helper %s: %w", path, errors.Join(err, file.Close(), m.memory.Close()))
	}

	config.PluginDir = pluginDir
	// Keep the storage file open until unmap so callers can create temporary
	// multi-extent views over shared memory.
	err = m.initialize(&config)
	if err != nil {
		failure := m.ended(errors.Join(err, m.stop()))
		return nil, errors.Join(failure, m.unmap())
	}
	t.Cleanup(func() { m.close(t) })
	return m, nil
}

// initialize checks the version the helper published, lays the packet zone
// out and has the helper create the harness of the configuration.
func (m *Dataplane) initialize(options *Config) error {
	const rebuildHint = "rebuild with meson compile -C build dataplane-helper"
	m.sequence = 1
	if err := helperproto.Await(&m.channel.ReplySequence, m.sequence); err != nil {
		return fmt.Errorf("startup handshake: %w; %s", err, rebuildHint)
	}
	if m.channel.Version != uint64(helperproto.Version) {
		return fmt.Errorf("dataplane helper protocol version %d, want %d: %w; %s", m.channel.Version, helperproto.Version, syscall.EPROTONOSUPPORT, rebuildHint)
	}
	m.helperBase, m.buildOptimized = m.channel.Base, m.channel.Optimized != 0

	// The packet zone starts at the next 64-byte boundary after the
	// control-plane zone, whatever its size.
	channelOffset := uint64(uintptr(unsafe.Pointer(m.channel)) - uintptr(unsafe.Pointer(&m.memory.Bytes[0])))
	batchOffset := channelOffset - uint64(helperproto.BatchMemory)
	zoneMemory := m.memory.Bytes[(m.cpEnd+63)&^63 : m.cpEnd+packetMemory]
	m.scratch = m.memory.Bytes[(m.cpEnd+packetMemory+63)&^63 : batchOffset]
	m.batchMemory = m.memory.Bytes[batchOffset:channelOffset:channelOffset]
	m.packets = (*layout.BlockAllocator)(unsafe.Pointer(&zoneMemory[0]))
	shmalloc.Init(m.packets)
	arena := zoneMemory[unsafe.Sizeof(*m.packets):]
	shmalloc.PutArena(m.packets, unsafe.Pointer(&arena[0]), uintptr(len(arena)))
	m.packetsFree = shmalloc.FreeSize(m.packets)

	if err := m.startHarness(options); err != nil {
		// A refused start ends the helper.
		if errors.Is(err, ErrRefused) {
			<-m.exited
		}
		return err
	}
	storage, err := zone.FromMemoryWithFile(m.memory.Bytes[:m.cpEnd], m.file)
	if err != nil {
		return fmt.Errorf("read the dataplane storage: %w", err)
	}
	m.storage = storage
	m.counterReader = NewCounterReader(m.Instance())
	return nil
}

// startHarness stages the harness's configuration in the scratch arena and
// has the helper create the harness of it.
func (m *Dataplane) startHarness(options *Config) error {
	scratch := m.newArena()
	config := scratchValue[helperproto.DataplaneUtConfig](&scratch)
	workers := scratchArray[helperproto.DataplaneUtWorkerSpec](&scratch, len(options.Assignments))
	if scratch.Err != nil {
		return scratch.Err
	}
	for idx, assignment := range options.Assignments {
		workers[idx] = helperproto.DataplaneUtWorkerSpec{DeviceId: assignment.DeviceID, QueueId: assignment.QueueID}
	}
	*config = helperproto.DataplaneUtConfig{
		CpMemory: options.CPMemory, DpMemory: options.DPMemory,
		WorkerCount: uint64(options.Workers), PacketRecircLimit: options.PacketRecircLimit,
		Devices: scratch.Strings(options.Devices), DeviceCount: uint64(len(options.Devices)),
		Modules: scratch.Strings(options.Modules), ModuleCount: uint64(len(options.Modules)),
		PluginDir:     scratch.String(options.PluginDir),
		DevicesToLoad: scratch.Strings(options.DeviceTypes), DevicesToLoadCount: uint64(len(options.DeviceTypes)),
		ObjectsToLoad: scratch.Strings(options.ObjectTypes), ObjectsToLoadCount: uint64(len(options.ObjectTypes)),
		Workers:         sliceAddress(m, workers),
		Storage:         shm.Local(m.helperBase),
		PacketAllocator: m.address(unsafe.Pointer(m.packets)),
	}
	if scratch.Err != nil {
		return scratch.Err
	}
	_, err := m.exchangeLocked("start", helperproto.Request{
		Op: uint64(helperproto.OpStart), Address: uint64(m.address(unsafe.Pointer(config))),
	})
	return err
}

// helperPath returns the helper the environment names or, without one, the
// first of the helper's places in the build directory of the module holding
// the working directory that holds it.
//
// A named helper that is missing, or a build directory holding none, is an
// error that matches a missing file.
func helperPath() (string, error) {
	if path := os.Getenv(HelperEnv); path != "" {
		if _, err := os.Stat(path); err != nil {
			return "", err
		}
		return path, nil
	}
	build, err := buildDir()
	if err != nil {
		return "", err
	}
	places := []string{
		filepath.Join(build, helperBuildPath),
		filepath.Join(build, helperSubprojectPath),
	}
	for _, path := range places {
		_, err := os.Stat(path)
		if err == nil {
			return path, nil
		}
		if !errors.Is(err, fs.ErrNotExist) {
			return "", err
		}
	}
	return "", fmt.Errorf("neither %s nor %s: %w", places[0], places[1], fs.ErrNotExist)
}

// pluginPath returns the plugin directory a configuration names, a relative
// one taken from the build directory of the module holding the working
// directory.
func pluginPath(dir string) (string, error) {
	if dir == "" || filepath.IsAbs(dir) {
		return dir, nil
	}
	build, err := buildDir()
	if err != nil {
		return "", err
	}
	return filepath.Join(build, dir), nil
}

// buildDir returns the build directory of the module holding the working
// directory: the one at its root.
func buildDir() (string, error) {
	start, err := os.Getwd()
	if err != nil {
		return "", err
	}
	dir := start
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return filepath.Join(dir, "build"), nil
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			return "", fmt.Errorf("no module root above %s", start)
		}
		dir = parent
	}
}

// openStorage returns zero-filled storage of the size: anonymous memory,
// or a new file the caller is to name in the test log when the
// environment names a directory to keep it in.
func openStorage(size int64) (*os.File, string, error) {
	var file *os.File
	kept := ""
	if dir := os.Getenv(KeepEnv); dir != "" {
		created, err := os.CreateTemp(dir, MemfdName+"-*")
		if err != nil {
			return nil, "", err
		}
		file, kept = created, created.Name()
	} else {
		fd, err := unix.MemfdCreate(MemfdName, unix.MFD_CLOEXEC)
		if err != nil {
			return nil, "", fmt.Errorf("create anonymous storage: %w", err)
		}
		file = os.NewFile(uintptr(fd), "memfd:"+MemfdName)
	}
	if err := file.Truncate(size); err != nil {
		return nil, "", errors.Join(err, file.Close())
	}
	return file, kept, nil
}

// launch starts the helper on the storage and watches it: its exit closes
// the channel.
func (m *Dataplane) launch(path string, storage *os.File) error {
	m.channel = helperproto.ChannelOf(m.memory.Bytes)
	command := exec.Command(path)
	command.Stderr = &m.stderr
	command.ExtraFiles = []*os.File{storage}
	command.Env = helperEnviron()
	// The helper dies with the thread that starts it and leads a process
	// group of its own, so a kill reaches a symbolizer it started too. The
	// wait gives up on the helper's error output a while after it exited,
	// keeping what arrived, should a process it started still hold that
	// output.
	command.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL, Setpgid: true}
	command.WaitDelay = outputDelay
	if err := command.Start(); err != nil {
		return err
	}
	m.command = command
	m.waiter.Go(func() error {
		defer close(m.exited)
		// The exit status is the process state's; only another failure
		// of the wait is kept.
		err := command.Wait()
		helperproto.Close(&m.channel.ReplySequence)
		if _, ok := errors.AsType[*exec.ExitError](err); ok {
			return nil
		}
		return err
	})
	return nil
}

// helperEnviron returns this process's environment with the sanitizer
// options appended.
func helperEnviron() []string {
	environ := os.Environ()
	for _, option := range sanitizerOptions {
		value := option.Value
		if inherited := os.Getenv(option.Name); inherited != "" {
			value = inherited + ":" + value
		}
		environ = append(environ, option.Name+"="+value)
	}
	return environ
}

// Instance returns the dataplane's instance in this process's mapping.
func (m *Dataplane) Instance() *zone.Instance {
	if m.allocatorInstance != nil {
		return m.allocatorInstance
	}
	return m.storage.Instances[0]
}

// UseAllocatorMapping selects another mapping of this same storage instance.
//
// Call once on fresh storage before publication or rounds. The caller keeps the alias alive through the
// last request. Linux mapping identity and geometry are checked before its
// allocator is read. Offsets then follow the borrowed alias.
func (m *Dataplane) UseAllocatorMapping(instance *zone.Instance) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.allocatorInstance != nil {
		return errors.New("allocator mapping already selected")
	}
	if instance == nil || instance.Dp == nil || instance.Cp == nil || instance.Index != 0 {
		return errors.New("allocator mapping must contain instance 0")
	}
	memorySize := int(m.cpEnd)
	if instance.Dp != m.storage.Instances[0].Dp {
		original, err := mappingIdentity(unsafe.Pointer(&m.memory.Bytes[0]), uintptr(memorySize))
		if err != nil {
			return err
		}
		alias, err := mappingIdentity(unsafe.Pointer(instance.Dp), uintptr(memorySize))
		if err != nil {
			return err
		}
		if alias != original {
			return errors.New("allocator mapping belongs to different storage")
		}
	}
	if instance.Dp.StorageSize != uint64(memorySize) ||
		instance.Dp.CpConfig.Get() != instance.Cp ||
		uintptr(unsafe.Pointer(instance.Cp))-uintptr(unsafe.Pointer(instance.Dp)) != uintptr(m.cpStart) {
		return errors.New("allocator mapping has different storage geometry")
	}
	memory := unsafe.Slice((*byte)(unsafe.Pointer(instance.Dp)), memorySize)
	m.allocatorInstance = instance
	m.allocatorMemory = memory
	m.counterReader = NewCounterReader(instance)
	return nil
}

// BindAllocatorMapping borrows the allocator mapping until the caller detaches
// the workers. Stop all rounds before detaching, including on startup failure.
func (m *Dataplane) BindAllocatorMapping(instance *zone.Instance) (func(), error) {
	if err := m.UseAllocatorMapping(instance); err != nil {
		return nil, err
	}
	return func() {
		m.mu.Lock()
		defer m.mu.Unlock()
		m.allocatorInstance = nil
		m.allocatorMemory = nil
		m.counterReader = NewCounterReader(m.Instance())
	}, nil
}

// mappingIdentity checks a complete shared writable interval against Linux's VMA.
func mappingIdentity(address unsafe.Pointer, size uintptr) (string, error) {
	maps, err := os.ReadFile("/proc/self/maps")
	if err != nil {
		return "", fmt.Errorf("read mapping identity: %w", err)
	}
	position := uintptr(address)
	for line := range strings.SplitSeq(string(maps), "\n") {
		var start, end uintptr
		var offset, inode uint64
		var permissions, device string
		if count, _ := fmt.Sscanf(line, "%x-%x %s %x %s %d", &start, &end, &permissions, &offset, &device, &inode); count != 6 {
			continue
		}
		if permissions != "rw-s" || inode == 0 || position < start || position >= end || size > end-position {
			continue
		}
		delta := uint64(position - start)
		if offset > ^uint64(0)-delta {
			break
		}
		return fmt.Sprintf("%s:%d:%x", device, inode, offset+delta), nil
	}
	return "", errors.New("allocator mapping is not a complete shared writable file mapping")
}

// AddressRange is a half-open range of addresses of the helper process.
type AddressRange struct {
	Start uint64
	End   uint64
}

// SliceViews returns the address ranges at which the helper maps parts of the
// storage beside the whole of it, in ascending order and with adjacent
// mappings joined.
//
// They are the views of the multi-extent slices its dataplane holds mounted.
func (m *Dataplane) SliceViews() ([]AddressRange, error) {
	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", m.command.Process.Pid))
	if err != nil {
		return nil, fmt.Errorf("read the helper's mappings: %w", err)
	}
	type mapping struct {
		AddressRange
		Device string
		Inode  uint64
	}
	var mappings []mapping
	var storage mapping
	for line := range strings.SplitSeq(string(maps), "\n") {
		var entry mapping
		var offset uint64
		var permissions string
		if count, _ := fmt.Sscanf(line, "%x-%x %s %x %s %d", &entry.Start, &entry.End, &permissions, &offset, &entry.Device, &entry.Inode); count != 6 {
			continue
		}
		if entry.Start <= m.helperBase && m.helperBase < entry.End {
			storage = entry
		}
		mappings = append(mappings, entry)
	}
	if storage.Inode == 0 {
		return nil, errors.New("the helper maps no file at the storage's address")
	}
	whole := AddressRange{Start: m.helperBase, End: m.helperBase + uint64(len(m.memory.Bytes))}
	var views []AddressRange
	for _, entry := range mappings {
		// An inode number is unique on its device only.
		if entry.Device != storage.Device || entry.Inode != storage.Inode {
			continue
		}
		if entry.Start >= whole.Start && entry.End <= whole.End {
			continue
		}
		if last := len(views) - 1; last >= 0 && views[last].End == entry.Start {
			views[last].End = entry.End
			continue
		}
		views = append(views, entry.AddressRange)
	}
	return views, nil
}

// GeneratedCode returns how many mappings the helper holds anonymous and
// executable: the code its dataplane generated at run time, one mapping per
// compiled program.
func (m *Dataplane) GeneratedCode() (int, error) {
	maps, err := os.ReadFile(fmt.Sprintf("/proc/%d/maps", m.command.Process.Pid))
	if err != nil {
		return 0, fmt.Errorf("read the helper's mappings: %w", err)
	}
	count := 0
	for line := range strings.SplitSeq(string(maps), "\n") {
		// A line names a range, permissions, offset, device and inode,
		// then the file mapped: an anonymous mapping names none.
		fields := strings.Fields(line)
		if len(fields) == 5 && len(fields[1]) == 4 && fields[1][2] == 'x' {
			count++
		}
	}
	return count, nil
}

// allocationMemory is the mapping of the control-plane zone's allocator.
func (m *Dataplane) allocationMemory() []byte {
	if m.allocatorMemory != nil {
		return m.allocatorMemory
	}
	return m.memory.Bytes[:m.cpEnd]
}

// Deliver prepares a pending proposal or switches workers to a published
// generation. It is a cpconfig.Deliver.
//
// The helper runs the commit handlers, prepares every worker's context
// and, on publication, leaves every worker holding its context. A refusal
// returns as an error wrapping ErrRefused and its errno, with the workers
// left as they were. Any other failed delivery is kept as well: the next
// request returns it and the test fails with it at its end.
func (m *Dataplane) Deliver(dp *layout.DpConfig, gen *layout.CpConfigGen) error {
	// The failure is kept before the lock goes, so a cleanup that takes
	// the lock finds it.
	m.mu.Lock()
	defer m.mu.Unlock()
	err := m.deliverLocked(dp, gen)
	if err != nil && !errors.Is(err, ErrRefused) {
		m.record(err)
	}
	return err
}

// deliverLocked is the delivery for a caller holding the request lock.
func (m *Dataplane) deliverLocked(dp *layout.DpConfig, gen *layout.CpConfigGen) error {
	if err := m.requestError(); err != nil {
		return err
	}
	if dp != m.Instance().Dp {
		return errors.New("deliver: the dataplane zone is not this dataplane's")
	}
	memory := m.allocationMemory()
	offset := uintptr(unsafe.Pointer(gen)) - uintptr(unsafe.Pointer(&memory[0]))
	if offset < uintptr(m.cpStart) || offset > uintptr(len(memory)) || unsafe.Sizeof(*gen) > uintptr(len(memory))-offset {
		return errors.New("deliver: generation lies outside the control-plane zone")
	}
	request := helperproto.Request{Op: uint64(helperproto.OpDeliver), Address: m.helperBase + uint64(offset)}
	if _, err := m.exchangeLocked("deliver", request); err != nil {
		return fmt.Errorf("deliver generation %d: %w", gen.Gen, err)
	}
	return nil
}

// SetAllocationBudget limits additional live pool allocations; -1 removes
// the limit.
func (m *Dataplane) SetAllocationBudget(budget int) error {
	_, err := m.exchange("allocation budget", helperproto.Request{Op: uint64(helperproto.OpAllocationBudget), Value: uint64(budget)})
	return err
}

// PoolCount samples live mbufs without running another worker iteration.
func (m *Dataplane) PoolCount() (uint64, error) {
	report, err := m.exchange("pool count", helperproto.Request{Op: uint64(helperproto.OpPoolCount)})
	return report.Outstanding, err
}

// SetTime sets the time the next rounds run at and publishes it on every
// worker.
func (m *Dataplane) SetTime(now time.Time) error {
	ns := now.UnixNano()
	if ns < 0 {
		return fmt.Errorf("time: %v precedes the epoch", now)
	}
	_, err := m.exchange("time", helperproto.Request{Op: uint64(helperproto.OpTime), Value: uint64(ns)})
	return err
}

// PrepareProbe is how ProbePrepare patches a module type's prepare pass.
type PrepareProbe struct {
	// PreparedSize is the size of the buffer each context of the type
	// gets.
	PreparedSize uint64
	// Record logs the hook's calls for PrepareCalls.
	Record bool
	// Refusal, unless zero, is the errno the hook refuses the generation
	// with in the contexts of the refusing worker.
	Refusal syscall.Errno
	// RefusingWorker is the worker whose contexts refuse.
	RefusingWorker uint64
}

// ProbePrepare runs the helper harness's ProbePrepare. A refusal comes
// back as the helper's error.
func (m *Dataplane) ProbePrepare(module string, probe PrepareProbe) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	scratch := m.newArena()
	name := scratch.String(module)
	if scratch.Err != nil {
		return scratch.Err
	}
	request := helperproto.Request{
		Op:      uint64(helperproto.OpProbePrepare),
		Address: uint64(name),
		Value:   probe.PreparedSize,
		Count:   uint64(probe.Refusal),
		Worker:  probe.RefusingWorker,
	}
	if probe.Record {
		request.Flags = 1
	}
	_, err := m.exchangeLocked("probe prepare", request)
	return err
}

// PrepareCalls returns the helper harness's PrepareCalls, the offsets
// Offset gives for this process's addresses.
func (m *Dataplane) PrepareCalls() ([]helperproto.PrepareCall, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	scratch := m.newArena()
	calls := scratchArray[helperproto.PrepareCall](&scratch, int(helperproto.ProbeLogSize))
	if scratch.Err != nil {
		return nil, scratch.Err
	}
	report, err := m.exchangeLocked("prepare calls", helperproto.Request{
		Op: uint64(helperproto.OpPrepareCalls), Address: uint64(sliceAddress(m, calls)), Count: uint64(len(calls)),
	})
	if err != nil {
		return nil, err
	}
	return slices.Clone(calls[:report.Value]), nil
}

// Offset returns the storage offset of an address in this process's
// mapping, as the helper reports addresses; an address outside the storage
// fails the test.
func (m *Dataplane) Offset(t testing.TB, address unsafe.Pointer) uint64 {
	t.Helper()
	memory := m.allocationMemory()
	offset := uintptr(address) - uintptr(unsafe.Pointer(&memory[0]))
	if offset >= uintptr(len(memory)) {
		t.Fatalf("address %p lies outside the dataplane storage", address)
	}
	return uint64(offset)
}

// Reassign runs the helper harness's Reassign.
func (m *Dataplane) Reassign() error {
	_, err := m.exchange("reassign", helperproto.Request{Op: uint64(helperproto.OpReassign)})
	return err
}

// Abandon keeps the storage mapped past the end of the test, for a test
// that fails while a publication still runs on it; the helper is killed
// then and its end logged.
func (m *Dataplane) Abandon() {
	m.abandoned.Store(true)
}

// exchange sends the request and returns the helper's report.
func (m *Dataplane) exchange(name string, request helperproto.Request) (helperproto.Report, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.exchangeLocked(name, request)
}

func (m *Dataplane) requestError() error {
	if failure := m.failure.Load(); failure != nil {
		return *failure
	}
	if m.channel == nil {
		return os.ErrClosed
	}
	return nil
}

// exchangeLocked publishes the request and returns the helper's report: a
// refusal is an error the helper stays usable after, the helper's end a
// failure that is kept.
func (m *Dataplane) exchangeLocked(name string, request helperproto.Request) (helperproto.Report, error) {
	if err := m.requestError(); err != nil {
		return helperproto.Report{}, err
	}
	report, err := m.roundTrip(request)
	if err != nil {
		return report, m.record(m.describe(fmt.Errorf("%s: %w", name, err)))
	}
	if report.Status != 0 {
		// A missed clock gate or sample mismatch can follow a completed round.
		if request.Op == uint64(helperproto.OpRoundPair) || request.Op == uint64(helperproto.OpResumePair) {
			if syscall.Errno(-report.Status) == syscall.ETIMEDOUT {
				return report, fmt.Errorf("%s: gate timed out: %w", name, syscall.ETIMEDOUT)
			}
			if syscall.Errno(-report.Status) == syscall.EPROTO {
				return report, fmt.Errorf("%s: clock script mismatch: %w", name, syscall.EPROTO)
			}
		}
		return report, fmt.Errorf("%s: %w: %w", name, ErrRefused, syscall.Errno(-report.Status))
	}
	return report, nil
}

// roundTrip publishes the request and returns the report.
func (m *Dataplane) roundTrip(request helperproto.Request) (helperproto.Report, error) {
	m.sequence++
	m.channel.Request = request
	helperproto.Publish(&m.channel.RequestSequence, m.sequence)
	err := helperproto.Await(&m.channel.ReplySequence, m.sequence)
	return m.channel.Report, err
}

// record keeps a failure unless one is kept already and returns the
// first failure kept.
func (m *Dataplane) record(err error) error {
	if m.failure.CompareAndSwap(nil, &err) {
		return err
	}
	return *m.failure.Load()
}

// describe ends the helper and returns the error with how the helper
// ended.
func (m *Dataplane) describe(err error) error {
	return m.helperError(errors.Join(err, m.stop()))
}

// helperError returns the error with how the helper ended, or nil for no
// error.
func (m *Dataplane) helperError(err error) error {
	if err == nil {
		return nil
	}
	state := m.state()
	if state != nil {
		err = errors.Join(err, m.waiter.Wait())
	}
	return &HelperError{Err: err, State: state, Stderr: m.stderr.String()}
}

// ended returns a failure with how the helper ended, unless it carries
// that already.
func (m *Dataplane) ended(err error) error {
	if _, ok := errors.AsType[*HelperError](err); ok {
		return err
	}
	return m.helperError(err)
}

// stop kills the helper, with any process it started, unless it exited,
// and waits for its exit.
func (m *Dataplane) stop() error {
	if m.hasExited() {
		return nil
	}
	// The group outlives a helper that exited while a process it started
	// still runs.
	if err := syscall.Kill(-m.command.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("kill: %w", err)
	}
	<-m.exited
	return nil
}

// hasExited reports whether the helper exited.
func (m *Dataplane) hasExited() bool {
	select {
	case <-m.exited:
		return true
	default:
		return false
	}
}

// state returns how the helper ended, or nil while it runs.
func (m *Dataplane) state() *os.ProcessState {
	if !m.hasExited() {
		return nil
	}
	return m.command.ProcessState
}

// close ends the helper and unmaps the storage when the test ends, and
// fails the test with any failure of the helper or of a delivery.
//
// A helper still running is asked to quit, so a failure kept while it ran
// comes with how it ended.
func (m *Dataplane) close(t testing.TB) {
	if m.abandoned.Load() {
		m.closeAbandoned(t)
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	defer func() {
		if err := m.unmap(); err != nil {
			t.Errorf("close the dataplane: %v", err)
		}
	}()
	failure := m.failure.Load()
	if failure == nil {
		if err := m.quit(); err != nil {
			t.Errorf("%v", err)
		}
		return
	}
	if !m.hasExited() {
		// The failure is the one to report; the end comes with it.
		if err := m.quit(); err != nil {
			t.Logf("dataplane helper did not quit cleanly: %v", err)
		}
	}
	t.Errorf("%v", m.ended(*failure))
}

// quit asks the helper to quit and returns the failure of an unclean end.
//
// Every packet this process built must be free by then; the harness's
// pool frees the mbufs it still lends as it quits.
func (m *Dataplane) quit() error {
	var failures []error
	if _, err := m.roundTrip(helperproto.Request{Op: uint64(helperproto.OpQuit)}); err != nil {
		return m.describe(fmt.Errorf("quit: %w", err))
	}
	<-m.exited
	if free := shmalloc.FreeSize(m.packets); free != m.packetsFree {
		failures = append(failures, fmt.Errorf("quit: %d bytes of packet memory are still allocated", m.packetsFree-free))
	}
	if !m.state().Success() {
		failures = append(failures, errors.New("quit: the helper ended uncleanly"))
	}
	// The error builder attaches the wait's own failure.
	if m.waiter.Wait() != nil {
		failures = append(failures, errors.New("quit: the wait for the helper failed"))
	}
	return m.helperError(errors.Join(failures...))
}

// closeAbandoned kills an abandoned dataplane's helper, so a request still
// in flight fails at once, and keeps the storage mapped.
//
// Any failure kept before the kill fails the test. A request in flight is
// waited for to keep how it ended; its failure fails the test too unless
// it came from the kill alone. A helper that ended otherwise than by the
// kill fails it as well.
func (m *Dataplane) closeAbandoned(t testing.TB) {
	before := m.failure.Load()
	if err := m.stop(); err != nil {
		t.Errorf("abandoned dataplane: %v", m.helperError(err))
	}
	// The kill ends a request in flight.
	m.mu.Lock()
	defer m.mu.Unlock()
	t.Logf("abandoned dataplane helper ended: %v", m.state())
	failure := m.failure.Load()
	if failure != before && m.byKill(*failure) {
		failure = before
	}
	switch {
	case failure != nil:
		t.Errorf("abandoned dataplane: %v", m.ended(*failure))
	case m.hasExited() && !m.killed():
		t.Errorf("abandoned dataplane: %v", m.helperError(errors.New("ended before the kill")))
	}
}

// byKill reports whether a failure came from the kill alone: an exchange
// with the helper broken by its end, on a helper the kill ended.
func (m *Dataplane) byKill(err error) bool {
	if _, ok := errors.AsType[*HelperError](err); !ok || !m.killed() {
		return false
	}
	return errors.Is(err, io.EOF)
}

// killed reports whether the helper exited by the kill signal.
func (m *Dataplane) killed() bool {
	state := m.state()
	if state == nil {
		return false
	}
	status, ok := state.Sys().(syscall.WaitStatus)
	return ok && status.Signaled() && status.Signal() == syscall.SIGKILL
}

// unmap releases the dataplane storage.
func (m *Dataplane) unmap() error {
	var err error
	m.channel = nil
	if m.storage != nil {
		err = errors.Join(err, m.storage.Close())
	}
	if m.memory != nil {
		err = errors.Join(err, m.memory.Close())
		m.memory = nil
	}
	if m.file != nil {
		err = errors.Join(err, m.file.Close())
		m.file = nil
	}
	return err
}
