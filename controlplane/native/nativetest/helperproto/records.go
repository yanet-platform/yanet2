//go:build linux && (amd64 || arm64)

package helperproto

import (
	"errors"
	"math"
	"slices"
	"time"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/shm"
)

// Bytes references a byte string relative to its field in a publication.
type Bytes = shm.Slice[byte]

// Frames references an ordered table of byte strings.
type Frames = shm.Slice[Bytes]

// Calls references prepare-probe observations in execution order.
type Calls = shm.Slice[PrepareCall]

// Startup describes the storage and topology the client asks to initialize.
//
// The client resolves zero sizes to 64 MiB of control-plane memory and 4 MiB
// of dataplane memory, and zero workers to one, before publishing. Without
// assignments, workers poll device zero on queues numbered by worker index.
// An empty plugin directory loads only built-ins; a zero redirect limit
// selects the dataplane default.
type Startup struct {
	Workers                                    int
	CPMemory, DPMemory                         uint64
	PacketRecircLimit                          uint16
	ReclaimLostPackets                         bool
	Devices, Modules, DeviceTypes, ObjectTypes Frames
	PluginDir, Fault                           Bytes
	Assignments                                shm.Slice[Assignment]
}

// Packets describes a worker invocation, including segmented input or hashes.
type Packets struct {
	Worker                int
	Device, PacketFlags   uint16
	Egress, ExactTailroom bool
	Input                 Frames
	Segments              shm.Slice[Frames]
	Hashes                shm.Slice[uint32]
	Tailroom              shm.Slice[uint16]
	Headroom              shm.Slice[uint16]
}

// Benchmark carries the inputs and restoration settings of a benchmark.
type Benchmark struct {
	Rounds, MarkCapacity        uint64
	ResetPayload, ResetGeometry bool
	DeviceIDs, Lengths          shm.Slice[uint16]
	Input                       Frames
}

// FrameLocations locates the seeds and the end of the native packet slots.
type FrameLocations struct {
	Offsets    shm.Slice[uint64]
	MarkOffset uint64
}

// RoundOutput describes both result lists and their descriptor observations.
type RoundOutput struct {
	OutstandingMbufs, HeldMbufs        uint64
	Output, Drop                       Frames
	OutputFlags, InputSlack            shm.Slice[uint16]
	OutputDescriptors, DropDescriptors shm.Slice[PacketDescriptor]
}

// Probe selects a prepare hook and its optional recording buffer.
type Probe struct {
	Module       Bytes
	PreparedSize uint64
	Record       bool
}

// The operation's typed fields immediately follow the common header.
type messageHeader struct {
	op        Op
	reply     bool
	refused   bool
	ErrorText Bytes
	Errno     uint64
	Marks     shm.Slice[Range]
}

// Message borrows a publication in this endpoint's mapping. A failed field
// read yields no data and records the error before the operation can run.
type Message struct {
	*messageHeader
	Version   int
	data      []byte
	end       int
	remaining uintptr
	Err       error
}

type body interface {
	Startup | Packets | Benchmark | FrameLocations | RoundOutput | Probe | Calls | Frames | Bytes | Empty | scalar
}

type scalar interface {
	uint64 | int | int64 | bool | time.Duration
}

// Empty is the body of a command or reply with no operation-specific fields.
type Empty struct{}

type command[Input, Output body] struct {
	definition *commandDefinition
	_          func(Input, Output)
}

// PacketCommand describes a dispatch producing packet result lists.
type PacketCommand = command[Packets, RoundOutput]

type commandDefinition struct {
	Opcode                Op
	InputSize, OutputSize int
}

var commands [256]commandDefinition

func define[Input, Output body](opcode Op) command[Input, Output] {
	var input Input
	var output Output
	commands[opcode] = commandDefinition{opcode, int(unsafe.Sizeof(input)), int(unsafe.Sizeof(output))}
	return command[Input, Output]{definition: &commands[opcode]}
}

// Each handoff uses the same definition on both sides of the mailbox.
var (
	Start            = define[Startup, bool](OpStart)
	Deliver          = define[uint64, Empty](OpDeliver)
	Round            = define[Packets, RoundOutput](OpRound)
	SetTime          = define[int64, Empty](OpTime)
	Quit             = define[Empty, Empty](OpQuit)
	ProbePrepare     = define[Probe, Empty](OpProbePrepare)
	PrepareCalls     = define[Empty, Calls](OpPrepareCalls)
	Reassign         = define[Empty, Empty](OpReassign)
	Stage            = define[Packets, RoundOutput](OpStage)
	SegmentedRound   = define[Packets, RoundOutput](OpSegmentedRound)
	PacketRound      = define[Packets, RoundOutput](OpPacketRound)
	BeginRound       = define[int, Empty](OpBeginRound)
	OpenStage        = define[Packets, RoundOutput](OpOpenStage)
	AllocationBudget = define[int, Empty](OpAllocationBudget)
	PoolCount        = define[Empty, uint64](OpPoolCount)
	Bench            = define[Benchmark, time.Duration](OpBench)
	BenchReserve     = define[Benchmark, FrameLocations](OpBenchReserve)
	BenchPrepare     = define[Empty, Empty](OpBenchPrepare)
	BenchRelease     = define[Empty, Empty](OpBenchRelease)
	InspectMark      = define[uint64, bool](OpInspectMark)
	ParseFrames      = define[Frames, Bytes](OpParseFrames)
)

// Request fills a publication and consumes its borrowed reply before return.
type Request struct {
	op         Op
	fill, read func(*Message)
}

// Opcode identifies the operation bound to the writer and reader.
func (m Request) Opcode() Op { return m.op }

// Write fills the request under the client's current ownership.
func (m Request) Write(message *Message) {
	if m.fill == nil || !message.Matches(m.op, false) {
		message.Err = errors.New("invalid request writer")
		return
	}
	m.fill(message)
}

// Consume reads an owned result before another publication can replace it.
func (m Request) Consume(message *Message) {
	if m.read == nil || !message.Matches(m.op, true) {
		message.Err = errors.New("unexpected reply opcode")
		return
	}
	m.read(message)
}

// Bind pairs a request writer with a reply reader for this operation.
func (m command[Input, Output]) Bind(fill func(*Message, *Input), read func(*Message, *Output)) Request {
	if m.definition == nil {
		return Request{}
	}
	return Request{op: m.definition.Opcode, fill: func(message *Message) {
		if fill != nil {
			fill(message, fields[Input](message))
		}
	}, read: func(message *Message) {
		if read != nil {
			read(message, fields[Output](message))
		}
	}}
}

// Input borrows the fixed fields without changing indirect field positions.
func (m command[Input, Output]) Input(message *Message) *Input {
	if m.definition == nil || !message.Matches(m.definition.Opcode, false) {
		message.Err = errors.New("wrong command for shared request")
		return new(Input)
	}
	return fields[Input](message)
}

// Result fills a successful reply to this command.
func (m command[Input, Output]) Result(fill func(*Message, *Output)) func(*Message) {
	return func(message *Message) {
		if m.definition == nil || !message.Matches(m.definition.Opcode, true) {
			message.Err = errors.New("wrong command for shared reply")
			return
		}
		fill(message, fields[Output](message))
	}
}

// Scalar writes a fixed-width value into a typed command or reply.
func Scalar[T scalar](value T) func(*Message, *T) {
	return func(_ *Message, field *T) { *field = value }
}

// Receive copies a fixed-width reply before the next publication.
func Receive[T scalar](destination *T) func(*Message, *T) {
	return func(_ *Message, field *T) { *destination = *field }
}

const headerSize = int(unsafe.Sizeof(messageHeader{}))

func fields[T body](m *Message) *T {
	var empty T
	if unsafe.Sizeof(empty) == 0 || m.Err != nil {
		return new(T)
	}
	return (*T)(unsafe.Pointer(&m.data[headerSize]))
}

// Matches reports whether a body belongs to this publication and direction.
func (m *Message) Matches(opcode Op, reply bool) bool { return m.op == opcode && m.reply == reply }

// Opcode identifies the request being dispatched.
func (m *messageHeader) Opcode() Op { return m.op }

// requestOpcode identifies the command before checking its status or body,
// so the helper can address a refusal only when it has read a request.
func requestOpcode(m *messageHeader) (Op, error) {
	if m.reply || commands[m.op].Opcode != m.op {
		return opUnknown, errors.New("unidentified shared request")
	}
	if m.refused || m.Errno != 0 || m.ErrorText.Len != 0 || !m.ErrorText.Ptr.IsNil() {
		return m.op, errors.New("request carries a reply status")
	}
	return m.op, nil
}

type value interface {
	byte | uint16 | uint32 | uint64 | Range | Assignment | PacketDescriptor | PrepareCall
}

type element interface {
	value | Bytes | Frames
}

func allocate[T element](m *Message, field *shm.Slice[T], count int) []T {
	if count == 0 || m.Err != nil {
		return nil
	}
	var element T
	width, align := int(unsafe.Sizeof(element)), int(unsafe.Alignof(element))
	start := (m.end + align - 1) & -align
	if start < m.end || count > (math.MaxInt-start)/width {
		m.Err = errors.New("shared message exceeds address space")
		return nil
	}
	m.end = start + count*width
	if m.end > len(m.data) {
		return nil
	}
	target := (*T)(unsafe.Pointer(&m.data[start]))
	field.Ptr.Set(target)
	field.Len = uint64(count)
	return unsafe.Slice(target, count)
}

// Put copies values into the publication and sets their relative slice.
func Put[T value](writer *Message, field *shm.Slice[T], values []T) {
	copy(allocate(writer, field, len(values)), values)
}

// String copies the bytes of text without a terminator.
func (m *Message) String(field *Bytes, text string) {
	copy(allocate(m, field, len(text)), text)
}

// Strings copies the strings and publishes their references in order.
func (m *Message) Strings(field *Frames, values []string) {
	table := allocate(m, field, len(values))
	clear(table)
	for idx := range table {
		m.String(&table[idx], values[idx])
	}
}

// Frames copies each frame into the publication in packet order.
func (m *Message) Frames(field *Frames, frames [][]byte) {
	table := allocate(m, field, len(frames))
	clear(table)
	for idx := range table {
		Put(m, &table[idx], frames[idx])
	}
}

// Segmented copies packets preserving segment boundaries and order.
func (m *Message) Segmented(field *shm.Slice[Frames], frames [][][]byte) {
	table := allocate(m, field, len(frames))
	clear(table)
	for idx := range table {
		m.Frames(&table[idx], frames[idx])
	}
}

// Get validates and charges a slice at the point where its operation uses it.
func Get[T element](m *Message, field *shm.Slice[T]) []T {
	if m.Err != nil || field.Len == 0 && field.Ptr.IsNil() {
		return nil
	}
	var element T
	target := field.Ptr.Get()
	addr := uintptr(unsafe.Pointer(target))
	base := uintptr(unsafe.Pointer(&m.data[0]))
	offset := addr - base
	width := unsafe.Sizeof(element)
	if field.Len == 0 || offset < uintptr(m.end) || offset >= uintptr(len(m.data)) ||
		addr%unsafe.Alignof(element) != 0 || field.Len > uint64(min(uintptr(len(m.data))-offset, m.remaining)/width) {
		m.Err = errors.New("invalid shared message slice")
		return nil
	}
	m.remaining -= uintptr(field.Len) * width
	return unsafe.Slice(target, field.Len)
}

// ReadStrings returns strings that survive the next publication.
func (m *Message) ReadStrings(field *Frames) []string {
	table := Get(m, field)
	values := make([]string, len(table))
	for idx := range table {
		values[idx] = string(Get(m, &table[idx]))
	}
	return values
}

// FrameBytes copies the frames if owned. Otherwise their bytes are borrowed
// until the next publication.
func (m *Message) FrameBytes(field *Frames, owned bool) [][]byte {
	table := Get(m, field)
	if len(table) == 0 {
		return nil
	}
	frames := make([][]byte, len(table))
	for idx := range table {
		frames[idx] = Get(m, &table[idx])
		if owned {
			frames[idx] = slices.Clone(frames[idx])
		}
	}
	return frames
}

// Segments borrows the ordered packet segments until the next publication.
func (m *Message) Segments(field *shm.Slice[Frames]) [][][]byte {
	table := Get(m, field)
	segments := make([][][]byte, len(table))
	for idx := range table {
		segments[idx] = m.FrameBytes(&table[idx], false)
	}
	return segments
}
