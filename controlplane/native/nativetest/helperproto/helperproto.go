// Package helperproto is the protocol between the native control plane's
// tests and the dataplane test helper.
//
// Both ends speak encoding/gob over the helper's input and output: the
// client sends the options, the helper replies ready, and then the client
// sends one request at a time and reads its reply. Both sides import this
// package, so it needs no cgo.
package helperproto

import (
	"encoding/binary"
	"errors"
)

// StorageFD is the helper's descriptor of the storage.
const StorageFD = 3

// Options is the dataplane the helper runs on the storage.
type Options struct {
	Workers  int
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
	// those types; empty loads only the helper's built-in types.
	PluginDir string
	// Assignments holds each worker's device queue, in worker order;
	// empty leaves every worker on device 0 at the queue of its index.
	Assignments []Assignment
	Fault       Fault
}

// Assignment is the device queue a worker polls.
type Assignment struct {
	// DeviceID indexes the dataplane's devices.
	DeviceID uint16
	QueueID  uint16
}

// Op is a request the helper answers.
type Op uint8

const (
	// OpDeliver hands a generation the client published to the workers.
	OpDeliver Op = iota + 1
	// OpRound runs one round of frames on a worker and device.
	OpRound
	// OpTime sets the time the next rounds run at.
	OpTime
	// OpQuit frees the harness and ends the helper.
	OpQuit
	// OpProbePrepare runs the harness's ProbePrepare.
	OpProbePrepare
	// OpPrepareCalls runs the harness's PrepareCalls.
	OpPrepareCalls
	// OpReassign runs the harness's Reassign.
	OpReassign
	// OpStage runs one device entry of a worker on frames, after a round
	// that polls no entry.
	OpStage
	// OpClassifier reads a completed trusted classifier graph.
	OpClassifier
)

// Request is a request of the client.
type Request struct {
	Op         Op
	Classifier ClassifierProbe
	// Offset is the storage offset of the generation a delivery hands
	// over.
	Offset uint64
	// Worker, Device and Frames are a round's and a stage's; Output
	// runs a stage's output entry in place of its input one.
	Worker int
	Device uint16
	Frames [][]byte
	Output bool
	// Time is the nanoseconds since the epoch a time request sets.
	Time int64
	// Module, PreparedSize and Record are a prepare probe's arguments.
	Module       string
	PreparedSize uint64
	Record       bool
	// Marks are the runs of the control-plane zone the client's sanitizer
	// holds unaddressable, sent with deliveries, reassignments and rounds
	// and stages and classifier requests in AddressSanitizer builds.
	Marks Ranges
}

// Range is a run of storage bytes from an offset of the storage.
type Range struct {
	Offset uint64
	Size   uint64
}

// rangeBytes is the size of one packed range: its offset, then its size,
// each eight bytes little-endian.
const rangeBytes = 16

// errPackedRanges marks packed ranges that are not a whole count of
// ranges.
var errPackedRanges = errors.New("packed ranges are not a whole count of ranges")

// Ranges are runs of storage bytes that travel packed in one byte string.
//
// The sanitizer marks of a zone run to thousands of ranges, sent with most
// requests; packed, they cost each side one copy, quick in sanitizer builds
// too.
type Ranges []Range

// MarshalBinary packs the ranges in order.
func (m Ranges) MarshalBinary() ([]byte, error) {
	packed := make([]byte, 0, rangeBytes*len(m))
	for _, run := range m {
		packed = binary.LittleEndian.AppendUint64(packed, run.Offset)
		packed = binary.LittleEndian.AppendUint64(packed, run.Size)
	}
	return packed, nil
}

// UnmarshalBinary unpacks ranges MarshalBinary packed.
func (m *Ranges) UnmarshalBinary(packed []byte) error {
	if len(packed)%rangeBytes != 0 {
		return errPackedRanges
	}
	ranges := make(Ranges, len(packed)/rangeBytes)
	for idx := range ranges {
		run := packed[rangeBytes*idx:]
		ranges[idx] = Range{
			Offset: binary.LittleEndian.Uint64(run),
			Size:   binary.LittleEndian.Uint64(run[8:]),
		}
	}
	*m = ranges
	return nil
}

// Reply is the helper's answer to the options or a request.
type Reply struct {
	Rule uint32
	// Err is the text of a refusal, empty when the helper did as asked.
	Err string
	// Output and Drop are the frames a round or a stage put out and
	// dropped.
	Output [][]byte
	Drop   [][]byte
	// Calls are the prepare probe's recorded calls.
	Calls []PrepareCall
}

// ClassifierProbe locates generic classifier roots within one frozen extent.
//
// Nested graph pointers must originate from a completed trusted builder.
type ClassifierProbe struct {
	Extent      Range
	Kind        uint32
	Left        uint64
	Right       uint64
	Table       uint64
	Device      uint32
	Source      [16]byte
	Destination [16]byte
}

// PrepareCall is one call of the prepare probe's recording hook: the
// module context, its configuration and the prepared buffer the hook was
// handed, as storage offsets.
type PrepareCall struct {
	ModuleEctx uint64
	Module     uint64
	Buffer     uint64
}

// Fault is a failure the client's own tests make the helper show on
// purpose.
//
// The exit status strikes at quit and the read past the generation at the
// first delivery; every other fault strikes at the first request but quit.
type Fault string

const (
	// FaultNone runs the helper without a fault.
	FaultNone Fault = ""
	// FaultCrash panics.
	FaultCrash Fault = "crash"
	// FaultLinger exits nonzero, leaving a process it started holding its
	// error output.
	FaultLinger Fault = "linger"
	// FaultHang never answers.
	FaultHang Fault = "hang"
	// FaultExit answers quit and exits nonzero.
	FaultExit Fault = "exit"
	// FaultError refuses the request.
	FaultError Fault = "error"
	// FaultLeak keeps an mbuf of the harness pool.
	FaultLeak Fault = "leak"
	// FaultSanitizer reads unaddressable memory in C.
	FaultSanitizer Fault = "sanitizer"
	// FaultReadPastGeneration reads the byte past the generation of its
	// first delivery.
	FaultReadPastGeneration Fault = "read-past-generation"
)
