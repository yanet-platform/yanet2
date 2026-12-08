//go:build cgo && linux && (amd64 || arm64)

// Command dataplane-helper runs the dataplane test harness as a process of
// its own, for the native control plane's tests.
//
// The client creates the storage, sizes it and passes its descriptor, and
// sends the options; the helper lays the harness out in the storage,
// replies ready and then answers one mailbox request at a time until quit
// or the end of the client's lifetime pipe. It runs the harness and writes no
// configuration, so once it is ready the client is the only allocator of
// the control-plane zone.
// A panic aborts it with every stack on its error output.
package main

import (
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime/debug"
	"syscall"
	"time"

	"golang.org/x/sys/unix"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// holdArg starts the helper as the process the linger fault leaves behind.
const holdArg = "--hold-error-output"

func main() {
	// A panic is a crash of the helper, never a reply.
	debug.SetTraceback("crash")
	if len(os.Args) == 2 && os.Args[1] == holdArg {
		hold()
	}
	exitCode := run()
	if exitCode == 0 {
		prepareExit()
	}
	os.Exit(exitCode)
}

// hold keeps inherited stderr open until the client's lifetime pipe reaches EOF.
func hold() {
	if _, err := io.Copy(io.Discard, os.Stdin); err != nil {
		report("hold: %v", err)
		os.Exit(1)
	}
	os.Exit(0)
}

// run serves the client and returns the helper's exit status: zero after
// a clean quit, 1 for a failure and 3 for the exit fault. Status 2 on
// startup identifies a legacy helper reading its options from stdin.
func run() int {
	// A subprocess must not keep the transport alive after the helper exits.
	for descriptor := int(helperproto.StorageFD); descriptor <= int(helperproto.ClientLifetimeFD); descriptor++ {
		unix.CloseOnExec(descriptor)
	}
	mailbox, err := helperproto.OpenMailbox(os.NewFile(uintptr(helperproto.MailboxFD), "helper mailbox"))
	if err != nil {
		report("open mailbox: %v", err)
		return 1
	}
	// Both the mailbox and the lifetime observer live until process exit.
	clientLifetime := os.NewFile(uintptr(helperproto.ClientLifetimeFD), "client lifetime")
	go func() {
		_, _ = io.Copy(io.Discard, clientLifetime)
		mailbox.ClientExited()
	}()
	if _, err := mailbox.WaitRequest(false); err != nil {
		report("read options: %v", err)
		return 1
	}
	EnableLog("warn")
	m, err := open(mailbox)
	if err != nil {
		report("%v", err)
		if err := mailbox.Respond(helperproto.Refuse(err)); err != nil {
			report("reply: %v", err)
		}
		return 1
	}
	m.mailbox = mailbox
	m.clientLifetime = clientLifetime
	m.frameFile = os.NewFile(uintptr(helperproto.FramesFD), "helper frames")
	version := helperproto.Version
	if m.fault == helperproto.FaultOldVersion {
		version--
	}
	if err := mailbox.Respond(helperproto.Start.Result(func(reply *helperproto.Message, optimized *bool) {
		reply.Version = version
		*optimized = BuildOptimized()
	})); err != nil {
		report("reply: %v", err)
		if err := m.close(); err != nil {
			report("%v", err)
		}
		return 1
	}
	return m.serve()
}

// report writes a line to the helper's error output.
func report(format string, args ...any) {
	fmt.Fprintf(os.Stderr, "dataplane helper: "+format+"\n", args...)
}

// helper is the harness running in the client's storage.
type helper struct {
	harness *Harness
	batch   *PreparedBatch
	rooms   *helperproto.FrameMapping
	prepare func() (*PreparedBatch, error)
	storage *helperproto.StorageMapping
	fault   helperproto.Fault
	// cpStart is the storage offset of the control-plane zone.
	cpStart        uint64
	mailbox        *helperproto.Mailbox
	frameFile      *os.File
	clientLifetime *os.File
}

// open lays the harness out in the storage the descriptor names.
func open(mailbox *helperproto.Mailbox) (*helper, error) {
	message, err := mailbox.ReadStartup()
	if err != nil {
		return nil, err
	}
	options := helperproto.Start.Input(message)
	fault := helperproto.Fault(helperproto.Get(message, &options.Fault))
	if message.Err != nil {
		return nil, message.Err
	}
	if fault == helperproto.FaultRefuseVersion {
		return nil, fmt.Errorf("dataplane client protocol version %d, want %d: %w", message.Version, helperproto.Version-1, syscall.EPROTONOSUPPORT)
	}
	file := os.NewFile(uintptr(helperproto.StorageFD), "storage")
	size := options.CpMemory + options.DpMemory
	if size < options.DpMemory {
		return nil, errors.Join(errors.New("dataplane storage size overflows"), file.Close())
	}
	storage, err := helperproto.MapStorage(file, size, shmalloc.MaxAlign)
	// The mapping holds the storage from here on.
	if closeErr := file.Close(); closeErr != nil {
		err = errors.Join(err, fmt.Errorf("close storage: %w", closeErr))
	}
	if err != nil {
		if storage != nil {
			err = errors.Join(err, storage.Close())
		}
		return nil, err
	}

	var workers []WorkerSpec
	for _, assignment := range helperproto.Get(message, &options.Assignments) {
		workers = append(workers, WorkerSpec{DeviceID: assignment.DeviceId, QueueID: assignment.QueueId})
	}
	config := Config{
		CPMemory:           options.CpMemory,
		DPMemory:           options.DpMemory,
		WorkerCount:        uint64(options.Workers),
		ReclaimLostPackets: options.ReclaimLostPackets,
		PacketRecircLimit:  options.PacketRecircLimit,
		Devices:            message.ReadStrings(&options.Devices),
		Modules:            message.ReadStrings(&options.Modules),
		DevicesToLoad:      message.ReadStrings(&options.DeviceTypes),
		ObjectsToLoad:      message.ReadStrings(&options.ObjectTypes),
		PluginDir:          string(helperproto.Get(message, &options.PluginDir)),
		Workers:            workers,
		Storage:            storage.Bytes,
	}
	if message.Err != nil {
		return nil, errors.Join(message.Err, storage.Close())
	}
	harness, err := NewHarness(config)
	if err != nil {
		return nil, errors.Join(err, storage.Close())
	}
	return &helper{harness: harness, storage: storage, fault: fault, cpStart: options.DpMemory}, nil
}

// serve answers requests until quit and returns the helper's exit status.
func (m *helper) serve() int {
	for {
		inline, err := m.mailbox.WaitRequest(m.batch != nil)
		if err != nil {
			if errors.Is(err, io.EOF) {
				report("client lifetime ended before quit")
			} else {
				report("read request: %v", err)
			}
			if err := m.close(); err != nil {
				report("%v", err)
			}
			return 1
		}
		var reply func(*helperproto.Message)
		if inline {
			var elapsed time.Duration
			elapsed, err = m.runRewritten()
			if err == nil {
				m.mailbox.RespondElapsed(elapsed)
				continue
			}
		} else {
			var request *helperproto.Message
			request, err = m.mailbox.Read()
			if err == nil {
				if request.Opcode() == helperproto.OpQuit {
					return m.quit()
				}
				reply, err = m.answer(request)
			}
		}
		if err != nil {
			reply = helperproto.Refuse(err)
		}
		if err := m.mailbox.Respond(reply); err != nil {
			report("reply: %v", err)
			if err := m.close(); err != nil {
				report("%v", err)
			}
			return 1
		}
	}
}

// begin checks the decoded request and its marks before changing the
// worker's sanitizer shadow.
func (m *helper) begin(request *helperproto.Message) error {
	marks := helperproto.Get(request, &request.Marks)
	if request.Err != nil {
		return request.Err
	}
	if err := m.validateMarks(marks); err != nil {
		return err
	}
	if err := m.inject(); err != nil {
		return err
	}
	if request.Opcode().RefreshesMarks() {
		poison(m.storage.Bytes, m.cpStart, marks)
	}
	return nil
}

// answer consumes all borrowed inputs before the reply reuses their mapping.
func (m *helper) answer(request *helperproto.Message) (func(*helperproto.Message), error) {
	switch request.Opcode() {
	case helperproto.OpDeliver:
		offset := *helperproto.Deliver.Input(request)
		if err := m.begin(request); err != nil {
			return nil, err
		}
		if m.fault == helperproto.FaultReadPastGeneration {
			m.fault = helperproto.FaultNone
			if err := readPast(m.storage.Bytes, offset+GenerationSize); err != nil {
				return nil, err
			}
		}
		return nil, m.harness.Deliver(offset)
	case helperproto.OpRound:
		return m.packets(request, helperproto.Round)
	case helperproto.OpPacketRound:
		return m.packets(request, helperproto.PacketRound)
	case helperproto.OpStage:
		return m.packets(request, helperproto.Stage)
	case helperproto.OpOpenStage:
		return m.packets(request, helperproto.OpenStage)
	case helperproto.OpSegmentedRound:
		return m.packets(request, helperproto.SegmentedRound)
	case helperproto.OpParseFrames:
		frames := request.FrameBytes(helperproto.ParseFrames.Input(request), false)
		if err := m.begin(request); err != nil {
			return nil, err
		}
		accepted, err := parseFrames(frames)
		if err != nil {
			return nil, err
		}
		return helperproto.ParseFrames.Result(func(reply *helperproto.Message, output *helperproto.Bytes) {
			helperproto.Put(reply, output, accepted)
		}), nil
	case helperproto.OpBeginRound:
		worker := *helperproto.BeginRound.Input(request)
		if err := m.begin(request); err != nil {
			return nil, err
		}
		return nil, m.harness.BeginRound(worker)
	case helperproto.OpAllocationBudget:
		budget := *helperproto.AllocationBudget.Input(request)
		if err := m.begin(request); err != nil {
			return nil, err
		}
		return nil, m.harness.SetAllocationBudget(budget)
	case helperproto.OpInspectMark:
		offset := *helperproto.InspectMark.Input(request)
		if err := m.begin(request); err != nil {
			return nil, err
		}
		if offset < m.cpStart || offset >= uint64(len(m.storage.Bytes)) {
			return nil, errors.New("sanitizer probe outside the control-plane zone")
		}
		poisoned := unaddressable(&m.storage.Bytes[offset])
		return helperproto.InspectMark.Result(helperproto.Scalar(poisoned)), nil
	case helperproto.OpBench:
		bench := helperproto.Bench.Input(request)
		options := benchOptions(request, bench)
		frames := request.FrameBytes(&bench.Input, false)
		if err := m.begin(request); err != nil {
			return nil, err
		}
		elapsed, err := m.harness.MeasureRounds(bench.Rounds, frames, options)
		return helperproto.Bench.Result(helperproto.Scalar(elapsed)), err
	case helperproto.OpBenchReserve:
		return m.reserve(request)
	case helperproto.OpTime:
		nanoseconds := *helperproto.SetTime.Input(request)
		if err := m.begin(request); err != nil {
			return nil, err
		}
		m.harness.SetCurrentTime(time.Unix(0, nanoseconds))
		return nil, nil
	case helperproto.OpProbePrepare:
		probe := helperproto.ProbePrepare.Input(request)
		module := string(helperproto.Get(request, &probe.Module))
		if err := m.begin(request); err != nil {
			return nil, err
		}
		return nil, m.harness.ProbePrepare(module, probe.PreparedSize, probe.Record)
	}

	// The remaining commands carry only the common header.
	if err := m.begin(request); err != nil {
		return nil, err
	}
	switch request.Opcode() {
	case helperproto.OpPoolCount:
		return helperproto.PoolCount.Result(helperproto.Scalar(m.harness.OutstandingMbufs())), nil
	case helperproto.OpBenchPrepare:
		if m.prepare == nil {
			return nil, errors.New("no reserved benchmark batch")
		}
		batch, err := m.prepare()
		m.prepare = nil
		m.batch = batch
		return nil, err
	case helperproto.OpBenchRelease:
		if m.rooms == nil {
			return nil, errors.New("no reserved benchmark rooms")
		}
		// Explicit release means the client has unmapped its rooms.
		if err := m.disposeRooms(); err != nil {
			return nil, err
		}
		return nil, m.frameFile.Truncate(0)
	case helperproto.OpPrepareCalls:
		calls, err := m.harness.PrepareCalls()
		return helperproto.PrepareCalls.Result(func(reply *helperproto.Message, output *helperproto.Calls) {
			helperproto.Put(reply, output, calls)
		}), err
	case helperproto.OpReassign:
		return nil, m.harness.Reassign()
	default:
		return nil, fmt.Errorf("unknown request %d", request.Opcode())
	}
}

func (m *helper) reserve(request *helperproto.Message) (func(*helperproto.Message), error) {
	if m.rooms != nil {
		return nil, errors.New("benchmark rooms are already reserved")
	}
	bench := helperproto.BenchReserve.Input(request)
	options := benchOptions(request, bench)
	lengths := helperproto.Get(request, &bench.Lengths)
	if err := m.begin(request); err != nil {
		return nil, err
	}
	slots, err := m.harness.NewBenchSlots(lengths, options)
	if err != nil {
		return nil, err
	}
	offsets, packetEnd := slots.Locations()
	layout, err := helperproto.NewFrameLayout(offsets, lengths, packetEnd, bench.MarkCapacity)
	if err != nil {
		return nil, err
	}
	if err := m.frameFile.Truncate(layout.Size()); err != nil {
		return nil, err
	}
	m.rooms, err = layout.Map(m.frameFile)
	if err != nil {
		return nil, errors.Join(err, m.frameFile.Truncate(0))
	}
	m.prepare = func() (*PreparedBatch, error) {
		return slots.Prepare(m.rooms.PacketSlots)
	}
	return helperproto.BenchReserve.Result(func(reply *helperproto.Message, plan *helperproto.FrameLocations) {
		plan.MarkOffset = packetEnd
		helperproto.Put(reply, &plan.Offsets, offsets)
	}), nil
}

func (m *helper) packets(request *helperproto.Message, command helperproto.PacketCommand) (func(*helperproto.Message), error) {
	input := command.Input(request)
	if request.Opcode() == helperproto.OpSegmentedRound {
		segments := request.Segments(&input.Segments)
		tailroom := helperproto.Get(request, &input.Tailroom)
		headroom := helperproto.Get(request, &input.Headroom)
		if input.ExactTailroom && tailroom == nil {
			tailroom = []uint16{}
		}
		if err := m.begin(request); err != nil {
			return nil, err
		}
		result, err := m.harness.SegmentedFrames(int(input.Worker), input.Device, tailroom, headroom, segments...)
		if err != nil {
			return nil, err
		}
		return command.Result(func(reply *helperproto.Message, output *helperproto.RoundOutput) {
			m.roundOutput(reply, output, result.Output, result.Drop)
			helperproto.Put(reply, &output.OutputDescriptors, result.OutputDescriptors)
			helperproto.Put(reply, &output.DropDescriptors, result.DropDescriptors)
			helperproto.Put(reply, &output.InputSlack, result.InputSlack)
		}), nil
	}
	frames := request.FrameBytes(&input.Input, false)
	hashes := helperproto.Get(request, &input.Hashes)
	if err := m.begin(request); err != nil {
		return nil, err
	}
	var result *FrameResult
	var err error
	switch request.Opcode() {
	case helperproto.OpRound:
		result, err = m.harness.HandleFramesOnDevice(int(input.Worker), input.Device, frames...)
	case helperproto.OpPacketRound:
		result, err = m.harness.HandlePacketFrames(int(input.Worker), hashes, frames...)
	default:
		if request.Opcode() == helperproto.OpStage {
			if err := m.harness.BeginRound(int(input.Worker)); err != nil {
				return nil, err
			}
		}
		stage := Stage{
			Worker: int(input.Worker), DeviceID: input.Device,
			Output: input.Egress, PacketFlags: input.PacketFlags,
		}
		result, err := m.harness.RunStage(stage, frames...)
		if err != nil {
			return nil, err
		}
		return command.Result(func(reply *helperproto.Message, output *helperproto.RoundOutput) {
			m.roundOutput(reply, output, result.Output, result.Drop)
			output.HeldMbufs = result.OutstandingMbufs
			helperproto.Put(reply, &output.OutputFlags, result.OutputFlags)
		}), nil
	}
	if err != nil {
		return nil, err
	}
	return command.Result(func(reply *helperproto.Message, output *helperproto.RoundOutput) {
		m.roundOutput(reply, output, result.Output, result.Drop)
	}), nil
}

func (m *helper) validateMarks(marks []helperproto.Range) error {
	size := uint64(len(m.storage.Bytes))
	for _, mark := range marks {
		if mark.Offset < m.cpStart || mark.Offset > size || mark.Size > size-mark.Offset {
			return fmt.Errorf("sanitizer range %#x+%#x outside the control-plane zone", mark.Offset, mark.Size)
		}
	}
	return nil
}

func (m *helper) runRewritten() (time.Duration, error) {
	if m.batch == nil {
		return 0, errors.New("no prepared benchmark batch")
	}
	var marks []helperproto.Range
	if m.rooms.MarkCount != nil {
		count := *m.rooms.MarkCount
		if count > uint64(len(m.rooms.Marks)) {
			return 0, errors.New("sanitizer marks exceed reserved capacity")
		}
		marks = m.rooms.Marks[:count]
	}
	if err := m.validateMarks(marks); err != nil {
		return 0, err
	}
	if err := m.inject(); err != nil {
		return 0, err
	}
	poison(m.storage.Bytes, m.cpStart, marks)
	return m.batch.RunRewritten()
}

func benchOptions(request *helperproto.Message, bench *helperproto.Benchmark) benchConfig {
	return benchConfig{
		DeviceIDs:     helperproto.Get(request, &bench.DeviceIds),
		ResetPayload:  bench.ResetPayload,
		ResetGeometry: bench.ResetGeometry,
	}
}

func (m *helper) roundOutput(reply *helperproto.Message, result *helperproto.RoundOutput, output, drop [][]byte) {
	result.OutstandingMbufs = m.harness.OutstandingMbufs()
	reply.Frames(&result.Output, output)
	reply.Frames(&result.Drop, drop)
}

// inject shows the fault the helper was started with, at its first
// request but quit; an error refuses that request.
func (m *helper) inject() error {
	fault := m.fault
	switch fault {
	case helperproto.FaultNone, helperproto.FaultExit, helperproto.FaultReadPastGeneration:
		return nil
	}
	m.fault = helperproto.FaultNone
	switch fault {
	case helperproto.FaultCrash:
		// No core dump: the crash is known and a dump takes time.
		if err := unix.Prctl(unix.PR_SET_DUMPABLE, 0, 0, 0, 0); err != nil {
			report("keep the crash from dumping core: %v", err)
		}
		panic("injected crash")
	case helperproto.FaultLinger:
		// The process lives on, holding the error output, until killed or
		// until the client's lifetime pipe closes.
		holder := exec.Command("/proc/self/exe", holdArg)
		holder.Stdin = m.clientLifetime
		holder.Stderr = os.Stderr
		if err := holder.Start(); err != nil {
			return fmt.Errorf("start a process holding the error output: %w", err)
		}
		report("injected exit leaving a process behind")
		os.Exit(1)
	case helperproto.FaultHang:
		report("injected hang")
		for {
			// The pause ends at every signal the runtime gets.
			_ = unix.Pause()
		}
	case helperproto.FaultError:
		return errors.New("injected error")
	case helperproto.FaultLeak:
		if err := m.harness.LeakMbuf(); err != nil {
			return fmt.Errorf("leak: %w", err)
		}
	case helperproto.FaultSanitizer:
		return readPoisonedFromC()
	}
	return nil
}

// quit frees the harness, refusing quit when mbufs are left outstanding,
// and returns the helper's exit status.
func (m *helper) quit() int {
	outstanding := m.harness.OutstandingMbufs()
	err := m.close()
	if outstanding != 0 {
		err = errors.Join(fmt.Errorf("%d mbufs outstanding at quit", outstanding), err)
	}
	if err != nil {
		report("%v", err)
		if err := m.mailbox.Respond(helperproto.Refuse(err)); err != nil {
			report("reply: %v", err)
		}
		return 1
	}
	if err := m.mailbox.Respond(nil); err != nil {
		report("reply: %v", err)
		return 1
	}
	if m.fault == helperproto.FaultExit {
		return 3
	}
	return 0
}

// close frees the harness and unmaps the storage, which stays the
// client's.
func (m *helper) close() error {
	err := m.disposeRooms()
	m.harness.Free()
	return errors.Join(err, m.storage.Close(), m.frameFile.Close())
}

// disposeRooms drops local ownership without changing a live client extent.
func (m *helper) disposeRooms() error {
	if m.batch != nil {
		m.batch.Free()
		m.batch = nil
	}
	m.prepare = nil
	if m.rooms != nil {
		if err := m.rooms.Close(); err != nil {
			return err
		}
		m.rooms = nil
	}
	return nil
}
