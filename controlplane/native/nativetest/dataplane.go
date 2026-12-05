//go:build linux && (amd64 || arm64)

package nativetest

import (
	"bytes"
	"encoding/gob"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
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
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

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

// defaultReplyTimeout bounds the wait for any reply of the helper.
const defaultReplyTimeout = 10 * time.Second

// The helper's places in the module's build directory: the module's own
// build of yanet2, and the build of yanet2 as its meson subproject of that
// name.
const (
	helperBuildPath      = "tests/native/dataplane-helper"
	helperSubprojectPath = "subprojects/yanet2/tests/native/dataplane-helper"
)

// shadowGranule is the bytes one shadow byte of AddressSanitizer stands
// for.
const shadowGranule = 8

// reportTimeout bounds the wait for a helper that is writing a sanitizer
// report to finish it and exit; symbolizing a report takes seconds.
const reportTimeout = 60 * time.Second

// reportStart matches the first line of a sanitizer report.
var reportStart = regexp.MustCompile(`==[0-9]+==ERROR: |: runtime error: `)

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
	// Otherwise it holds one entry per worker, each on one of the devices;
	// the helper refuses any other.
	Assignments []helperproto.Assignment
	// ReplyTimeout bounds the wait for each reply of the helper; zero
	// means 10 s. A helper that does not answer in time is killed.
	ReplyTimeout time.Duration
	// Fault makes the helper fail on purpose, for the client's own tests;
	// the fault constants of the protocol say how and when.
	Fault helperproto.Fault
}

// RoundResult holds the frames a round put out and dropped.
type RoundResult struct {
	Output [][]byte
	Drop   [][]byte
	// OutstandingMbufs counts pool allocations remaining after this round.
	OutstandingMbufs uint64
}

func roundResult(reply *helperproto.Reply) *RoundResult {
	return &RoundResult{Output: reply.Output, Drop: reply.Drop, OutstandingMbufs: reply.OutstandingMbufs}
}

var (
	// ErrRefused marks a request the helper answered with an error; the
	// error carries the helper's text.
	ErrRefused = errors.New("dataplane helper refused the request")
)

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
	t       testing.TB
	timeout time.Duration
	// An explicitly selected allocator mapping is borrowed, not unmapped here.
	allocatorInstance *zone.Instance
	allocatorMemory   []byte
	command           *exec.Cmd
	// requests and replies are this process's ends of the helper's input
	// and output.
	requests *os.File
	replies  *os.File
	// encoder and decoder speak the protocol on those ends.
	encoder *gob.Encoder
	decoder *gob.Decoder
	// stderr is the helper's error output, complete once it exited.
	stderr output
	// exited closes when the helper exited and was waited for; the
	// waiter's error is then a failure of that wait other than the
	// helper's exit status.
	exited chan struct{}
	waiter errgroup.Group
	memory []byte
	// cpStart is the storage offset of the control-plane zone.
	cpStart uint64
	storage *zone.Storage
	// abandoned keeps the storage mapped past the end of the test.
	abandoned atomic.Bool
	// marks is the count of runs the last scan of the sanitizer's marks
	// found, which the next scan makes room for.
	marks atomic.Int64

	// mu orders the requests, one at a time.
	mu sync.Mutex
	// failure is the first failure of the helper or of a delivery; every
	// later request returns it and the test fails with it at its end. It
	// is read without the lock, which a request in flight may hold.
	failure atomic.Pointer[error]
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
	path, err := helperPath()
	if err != nil {
		t.Fatalf("%v", fmt.Errorf("dataplane helper: %w; build it with `meson compile -C build` or `make go-test-prepare`, or name one in %s", err, HelperEnv))
	}
	pluginDir, err := pluginPath(config.PluginDir)
	if err != nil {
		t.Fatalf("find the plugin directory: %v", err)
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
	if config.ReplyTimeout == 0 {
		config.ReplyTimeout = defaultReplyTimeout
	}
	size := config.CPMemory + config.DPMemory
	// The shadow is read a granule at a time from the control-plane zone
	// on.
	if config.DPMemory%shadowGranule != 0 {
		t.Fatalf("a dataplane zone of %d bytes is not a multiple of the %d-byte shadow granule", config.DPMemory, shadowGranule)
	}

	file, kept, err := openStorage(int64(size))
	if err != nil {
		t.Fatalf("dataplane storage: %v", err)
	}
	// The helper and the mapping hold the storage from here on.
	defer func() {
		if err := file.Close(); err != nil {
			t.Errorf("close the dataplane storage: %v", err)
		}
	}()
	if kept != "" {
		t.Logf("dataplane storage kept in %s", kept)
	}

	m := &Dataplane{t: t, timeout: config.ReplyTimeout, exited: make(chan struct{})}
	if err := m.start(path, file); err != nil {
		t.Fatalf("start the dataplane helper %s: %v", path, err)
	}
	t.Cleanup(m.close)

	_, err = m.exchange("start", helperproto.Options{
		Workers:           config.Workers,
		PacketRecircLimit: config.PacketRecircLimit,
		CPMemory:          config.CPMemory,
		DPMemory:          config.DPMemory,
		Devices:           config.Devices,
		Modules:           config.Modules,
		DeviceTypes:       config.DeviceTypes,
		ObjectTypes:       config.ObjectTypes,
		PluginDir:         pluginDir,
		Assignments:       config.Assignments,
		Fault:             config.Fault,
	})
	if err != nil {
		// A helper that refused to start exits; its end and its log
		// tell why.
		t.Fatalf("%v", m.record(m.ended(errors.Join(err, m.waitExit()))))
	}
	memory, err := unix.Mmap(int(file.Fd()), 0, int(size), unix.PROT_READ|unix.PROT_WRITE, unix.MAP_SHARED)
	if err != nil {
		t.Fatalf("map the dataplane storage: %v", err)
	}
	m.memory = memory
	storage, err := zone.FromMemory(memory)
	if err != nil {
		t.Fatalf("read the dataplane storage: %v", err)
	}
	m.storage = storage
	m.cpStart = config.DPMemory
	// A fresh mapping holds every block addressable; the free ones are
	// marked before this process takes any.
	if err := markFreeBlocks(storage.Instances[0].Cp, memory); err != nil {
		t.Fatalf("mark the dataplane storage: %v", err)
	}
	return m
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

// start starts the helper on the storage, its descriptor 3, with pipes for
// its input and output.
func (m *Dataplane) start(path string, storage *os.File) error {
	requestsEnd, requests, err := os.Pipe()
	if err != nil {
		return err
	}
	replies, repliesEnd, err := os.Pipe()
	if err != nil {
		return errors.Join(err, requestsEnd.Close(), requests.Close())
	}
	command := exec.Command(path)
	command.Stdin = requestsEnd
	command.Stdout = repliesEnd
	command.Stderr = &m.stderr
	command.ExtraFiles = []*os.File{storage}
	command.Env = helperEnviron()
	// The helper dies with the thread that starts it and leads a process
	// group of its own, so a kill reaches a symbolizer it started too.
	//
	// The parent-death signal follows that thread, which may end before
	// this process does; the end of the helper's input when this process
	// exits is the backstop. The wait gives up on the helper's error output
	// a while after it exited, keeping what arrived, should a process it
	// started still hold that output.
	command.SysProcAttr = &syscall.SysProcAttr{Pdeathsig: syscall.SIGKILL, Setpgid: true}
	command.WaitDelay = m.timeout
	err = command.Start()
	// The helper holds its own copies of its ends.
	err = errors.Join(err, requestsEnd.Close(), repliesEnd.Close())
	if err != nil {
		if command.Process != nil {
			err = errors.Join(err, command.Process.Kill())
		}
		return errors.Join(err, requests.Close(), replies.Close())
	}
	m.command, m.requests, m.replies = command, requests, replies
	m.encoder, m.decoder = gob.NewEncoder(requests), gob.NewDecoder(replies)
	m.waiter.Go(func() error {
		defer close(m.exited)
		// The exit status is the process state's; only another failure
		// of the wait is kept.
		err := command.Wait()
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
// Call once on fresh storage, immediately after the sole allocator attaches,
// before publication or rounds. The caller keeps the alias alive through the
// last request. Linux mapping identity and geometry are checked before its
// allocator is read. Sanitizer marks and offsets then follow the borrowed alias.
func (m *Dataplane) UseAllocatorMapping(instance *zone.Instance) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if m.allocatorInstance != nil {
		return errors.New("allocator mapping already selected")
	}
	if instance == nil || instance.Dp == nil || instance.Cp == nil || instance.Index != 0 {
		return errors.New("allocator mapping must contain instance 0")
	}
	if instance.Dp != m.storage.Instances[0].Dp {
		original, err := mappingIdentity(unsafe.Pointer(&m.memory[0]), uintptr(len(m.memory)))
		if err != nil {
			return err
		}
		alias, err := mappingIdentity(unsafe.Pointer(instance.Dp), uintptr(len(m.memory)))
		if err != nil {
			return err
		}
		if alias != original {
			return errors.New("allocator mapping belongs to different storage")
		}
	}
	if instance.Dp.StorageSize != uint64(len(m.memory)) ||
		instance.Dp.CpConfig.Get() != instance.Cp ||
		uintptr(unsafe.Pointer(instance.Cp))-uintptr(unsafe.Pointer(instance.Dp)) != uintptr(m.cpStart) {
		return errors.New("allocator mapping has different storage geometry")
	}
	memory := unsafe.Slice((*byte)(unsafe.Pointer(instance.Dp)), len(m.memory))
	if instance.Dp != m.storage.Instances[0].Dp {
		if err := markFreeBlocks(instance.Cp, memory); err != nil {
			return fmt.Errorf("allocator mapping: %w", err)
		}
	}
	m.allocatorInstance = instance
	m.allocatorMemory = memory
	return nil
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

// allocationMemory is the mapping whose allocator owns the sanitizer marks.
func (m *Dataplane) allocationMemory() []byte {
	if m.allocatorMemory != nil {
		return m.allocatorMemory
	}
	return m.memory
}

// Deliver hands a generation this process published to the workers, as
// the publication of a dataplane without workers of its own does; it is
// a cpconfig.Deliver.
//
// The helper runs the commit handlers and every worker holds its context
// on return. A failed delivery is kept: the next request returns it and
// the test fails with it at its end.
func (m *Dataplane) Deliver(dp *layout.DpConfig, gen *layout.CpConfigGen) {
	// The failure is kept before the lock goes, so a cleanup that takes
	// the lock finds it.
	m.mu.Lock()
	defer m.mu.Unlock()
	if err := m.deliverLocked(dp, gen); err != nil {
		m.record(err)
	}
}

// deliverLocked is the delivery for a caller holding the request lock.
func (m *Dataplane) deliverLocked(dp *layout.DpConfig, gen *layout.CpConfigGen) error {
	if dp != m.Instance().Dp {
		return errors.New("deliver: the dataplane zone is not this dataplane's")
	}
	memory := m.allocationMemory()
	offset := uintptr(unsafe.Pointer(gen)) - uintptr(unsafe.Pointer(&memory[0]))
	if offset < uintptr(m.cpStart) || offset > uintptr(len(memory)) || unsafe.Sizeof(*gen) > uintptr(len(memory))-offset {
		return errors.New("deliver: generation lies outside the control-plane zone")
	}
	request := &helperproto.Request{Op: helperproto.OpDeliver, Offset: uint64(offset), Marks: m.Marks()}
	if _, err := m.exchangeLocked("deliver", request); err != nil {
		return fmt.Errorf("deliver generation %d: %w", gen.Gen, err)
	}
	return nil
}

// Round runs one round of the frames on a worker, all received on one
// device, and returns the frames it put out and dropped.
//
// A round without frames lets the workers acknowledge the published
// generation and publish the time.
func (m *Dataplane) Round(worker int, device uint16, frames ...[]byte) (*RoundResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	reply, err := m.exchangeLocked("round", &helperproto.Request{
		Op:     helperproto.OpRound,
		Worker: worker,
		Device: device,
		Frames: frames,
		Marks:  m.Marks(),
	})
	if err != nil {
		return nil, err
	}
	return roundResult(reply), nil
}

// SegmentedRound runs a round with each frame's segments kept as separate
// mbufs and returns only the head segment's bytes for outputs and drops.
//
// Every frame is parsed during construction, before the round runs. An empty
// segment list, a zero-length payload or a parse failure refuses the request
// and releases the whole batch; a later valid round can still run.
func (m *Dataplane) SegmentedRound(worker int, device uint16, frames ...[][]byte) (*RoundResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	reply, err := m.exchangeLocked("segmented round", &helperproto.Request{
		Op:       helperproto.OpSegmentedRound,
		Worker:   worker,
		Device:   device,
		Segments: frames,
		Marks:    m.Marks(),
	})
	if err != nil {
		return nil, err
	}
	return roundResult(reply), nil
}

// Stage is a device entry a stage runs: the worker it runs on, the
// device's slot in the published generation, which may lie past the
// topology's ports, and its direction.
type Stage struct {
	Worker int
	Device uint16
	Output bool
}

// RunStage runs a published device entry on the frames, with the entries
// its modules route them to, after a round that polls no entry, and
// returns the frames it put out and dropped.
func (m *Dataplane) RunStage(stage Stage, frames ...[]byte) (*RoundResult, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	reply, err := m.exchangeLocked("stage", &helperproto.Request{
		Op:     helperproto.OpStage,
		Worker: stage.Worker,
		Device: stage.Device,
		Output: stage.Output,
		Frames: frames,
		Marks:  m.Marks(),
	})
	if err != nil {
		return nil, err
	}
	return roundResult(reply), nil
}

// Marks returns the ranges of the control-plane zone this process's
// AddressSanitizer holds unaddressable; other builds hold none.
//
// The helper is sent them before each delivery and round, so the
// dataplane's reads of this process's free blocks and of the bytes of its
// blocks past their requests are reported.
func (m *Dataplane) Marks() []helperproto.Range {
	if !sanitized {
		return nil
	}
	runs := unaddressableRuns(m.allocationMemory(), m.cpStart, int(m.marks.Load()))
	m.marks.Store(int64(len(runs)))
	return runs
}

// SetTime sets the time the next rounds run at and publishes it on every
// worker.
func (m *Dataplane) SetTime(now time.Time) error {
	ns := now.UnixNano()
	if ns < 0 {
		return fmt.Errorf("time: %v precedes the epoch", now)
	}
	_, err := m.exchange("time", &helperproto.Request{Op: helperproto.OpTime, Time: ns})
	return err
}

// ProbePrepare runs the helper harness's ProbePrepare; a refusal comes
// back as the helper's error.
func (m *Dataplane) ProbePrepare(module string, preparedSize uint64, record bool) error {
	_, err := m.exchange("probe prepare", &helperproto.Request{
		Op:           helperproto.OpProbePrepare,
		Module:       module,
		PreparedSize: preparedSize,
		Record:       record,
	})
	return err
}

// PrepareCalls returns the helper harness's PrepareCalls, the offsets
// Offset gives for this process's addresses.
func (m *Dataplane) PrepareCalls() ([]helperproto.PrepareCall, error) {
	reply, err := m.exchange("prepare calls", &helperproto.Request{Op: helperproto.OpPrepareCalls})
	if err != nil {
		return nil, err
	}
	return reply.Calls, nil
}

// Offset returns the storage offset of an address in this process's
// mapping, as the helper reports addresses; an address outside the storage
// fails the test.
func (m *Dataplane) Offset(address unsafe.Pointer) uint64 {
	m.t.Helper()
	memory := m.allocationMemory()
	offset := uintptr(address) - uintptr(unsafe.Pointer(&memory[0]))
	if offset >= uintptr(len(memory)) {
		m.t.Fatalf("address %p lies outside the dataplane storage", address)
	}
	return uint64(offset)
}

// Reassign runs the helper harness's Reassign.
func (m *Dataplane) Reassign() error {
	m.mu.Lock()
	defer m.mu.Unlock()
	_, err := m.exchangeLocked("reassign", &helperproto.Request{Op: helperproto.OpReassign, Marks: m.Marks()})
	return err
}

// Abandon keeps the storage mapped past the end of the test, for a test
// that fails while a publication still runs on it; the helper is killed
// then and its end logged.
func (m *Dataplane) Abandon() {
	m.abandoned.Store(true)
}

// exchange sends the options or a request and returns the reply.
//
// An error reply is returned with the helper's text. A helper that breaks
// the exchange is killed and its failure, with its exit status and error
// output, kept and returned.
func (m *Dataplane) exchange(name string, message any) (*helperproto.Reply, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.exchangeLocked(name, message)
}

// exchangeLocked is the exchange for a caller holding the request lock.
func (m *Dataplane) exchangeLocked(name string, message any) (*helperproto.Reply, error) {
	if failure := m.failure.Load(); failure != nil {
		return nil, *failure
	}
	reply, err := m.roundTrip(message)
	if err != nil {
		return nil, m.record(m.describe(fmt.Errorf("%s: %w", name, err)))
	}
	if reply.Err != "" {
		return nil, fmt.Errorf("%s: %w: %s", name, ErrRefused, reply.Err)
	}
	return reply, nil
}

// roundTrip writes a message and reads its reply within the reply
// timeout.
func (m *Dataplane) roundTrip(message any) (*helperproto.Reply, error) {
	deadline := time.Now().Add(m.timeout)
	if err := m.requests.SetWriteDeadline(deadline); err != nil {
		return nil, err
	}
	if err := m.encoder.Encode(message); err != nil {
		return nil, err
	}
	if err := m.replies.SetReadDeadline(deadline); err != nil {
		return nil, err
	}
	reply := &helperproto.Reply{}
	if err := m.decoder.Decode(reply); err != nil {
		return nil, fmt.Errorf("no reply: %w", err)
	}
	return reply, nil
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

// stop ends the helper; it fails only when the helper does not end.
//
// A helper that has not exited is killed, unless it is writing a
// sanitizer report: it gets the report timeout to finish the report and
// exit first.
func (m *Dataplane) stop() error {
	if m.hasExited() || m.reporting() && m.awaitExit(reportTimeout) {
		return nil
	}
	// The group outlives a helper that exited while a process it started
	// still runs.
	if err := syscall.Kill(-m.command.Process.Pid, syscall.SIGKILL); err != nil && !errors.Is(err, syscall.ESRCH) {
		return fmt.Errorf("kill: %w", err)
	}
	if !m.awaitExit(m.timeout) {
		return fmt.Errorf("no exit within %v of a kill", m.timeout)
	}
	return nil
}

// waitExit waits for the helper's exit within the reply timeout and stops
// it then; it fails when the helper had to be stopped.
func (m *Dataplane) waitExit() error {
	if m.awaitExit(m.timeout) {
		return nil
	}
	return errors.Join(fmt.Errorf("no exit within %v", m.timeout), m.stop())
}

// awaitExit reports whether the helper exits within the timeout.
func (m *Dataplane) awaitExit(timeout time.Duration) bool {
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-m.exited:
		return true
	case <-timer.C:
		return false
	}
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

// reporting reports whether the helper started a sanitizer report.
func (m *Dataplane) reporting() bool {
	return reportStart.MatchString(m.stderr.String())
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
func (m *Dataplane) close() {
	if m.abandoned.Load() {
		m.closeAbandoned()
		return
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	defer m.unmap()
	failure := m.failure.Load()
	if failure == nil {
		if err := m.quit(); err != nil {
			m.t.Errorf("%v", err)
		}
		return
	}
	if !m.hasExited() {
		// The failure is the one to report; the end comes with it.
		if err := m.quit(); err != nil {
			m.t.Logf("dataplane helper did not quit cleanly: %v", err)
		}
	}
	m.t.Errorf("%v", m.ended(*failure))
}

// quit asks the helper to quit and returns the failure of an unclean end.
func (m *Dataplane) quit() error {
	reply, err := m.roundTrip(&helperproto.Request{Op: helperproto.OpQuit})
	if err != nil {
		return m.describe(fmt.Errorf("quit: %w", err))
	}
	var failures []error
	if reply.Err != "" {
		failures = append(failures, fmt.Errorf("quit: %w: %s", ErrRefused, reply.Err))
	}
	if err := m.waitExit(); err != nil {
		failures = append(failures, err)
	}
	if state := m.state(); state != nil && !state.Success() {
		failures = append(failures, errors.New("quit: the helper ended uncleanly"))
	}
	// The error builder attaches the wait's own failure.
	if m.hasExited() && m.waiter.Wait() != nil {
		failures = append(failures, errors.New("quit: the wait for the helper failed"))
	}
	return m.helperError(errors.Join(failures...))
}

// closeAbandoned kills an abandoned dataplane's helper, so a request still
// in flight fails at once, closes the pipes and keeps the storage mapped.
//
// Any failure kept before the kill fails the test. A request in flight is
// waited for to keep how it ended; its failure fails the test too unless
// it came from the kill alone. A helper that ended otherwise than by the
// kill fails it as well.
func (m *Dataplane) closeAbandoned() {
	before := m.failure.Load()
	if err := m.stop(); err != nil {
		m.t.Errorf("abandoned dataplane: %v", m.helperError(err))
	}
	// The kill ends a request in flight, as its reply timeout would.
	m.mu.Lock()
	defer m.mu.Unlock()
	m.t.Logf("abandoned dataplane helper ended: %v", m.state())
	failure := m.failure.Load()
	if failure != before && m.byKill(*failure) {
		failure = before
	}
	switch {
	case failure != nil:
		m.t.Errorf("abandoned dataplane: %v", m.ended(*failure))
	case m.hasExited() && !m.killed():
		m.t.Errorf("abandoned dataplane: %v", m.helperError(errors.New("ended before the kill")))
	}
	if err := errors.Join(m.requests.Close(), m.replies.Close()); err != nil {
		m.t.Errorf("close the abandoned dataplane: %v", err)
	}
}

// byKill reports whether a failure came from the kill alone: an exchange
// with the helper broken by its end, on a helper the kill ended.
func (m *Dataplane) byKill(err error) bool {
	if _, ok := errors.AsType[*HelperError](err); !ok || !m.killed() {
		return false
	}
	broken := []error{io.EOF, io.ErrUnexpectedEOF, syscall.EPIPE, os.ErrClosed}
	return slices.ContainsFunc(broken, func(target error) bool {
		return errors.Is(err, target)
	})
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

// unmap closes this process's ends of the pipes and unmaps the storage.
func (m *Dataplane) unmap() {
	err := errors.Join(m.requests.Close(), m.replies.Close())
	if m.storage != nil {
		err = errors.Join(err, m.storage.Close())
	}
	if m.memory != nil {
		// The allocator of this process poisoned the free blocks it put
		// back; a later mapping at these addresses must start clean.
		Unpoison(m.memory)
		err = errors.Join(err, unix.Munmap(m.memory))
		m.memory = nil
	}
	if err != nil {
		m.t.Errorf("close the dataplane: %v", err)
	}
}
