// Package helperproto is the protocol between the native control plane's
// tests and the dataplane test helper.
//
// The mailbox and benchmark data rooms live in anonymous files inherited
// at startup. Neither mapping is part of the dataplane's storage.
package helperproto

// StorageFD is the helper's descriptor of the storage.
const StorageFD = 3

// The lifetime pipes signal peer exit independently of standard I/O.
const MailboxFD, FramesFD, HelperLifetimeFD, ClientLifetimeFD = 4, 5, 6, 7

// Version identifies the wire protocol and shared-storage contract.
const Version = 7

// Assignment is the device queue a worker polls.
type Assignment struct {
	// DeviceID indexes the dataplane's devices.
	DeviceID uint16
	QueueID  uint16
}

// Op is a request the helper answers.
type Op uint8

const (
	// OpStart negotiates the version before creating the harness.
	OpStart Op = iota
	// OpDeliver hands a generation the client published to the workers.
	OpDeliver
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
	// OpSegmentedRound runs a round preserving each frame's mbuf segments.
	OpSegmentedRound
	// OpPacketRound runs contiguous packets with optional per-packet hashes.
	OpPacketRound
	// OpBeginRound starts a worker iteration without polling its entries.
	OpBeginRound
	// OpOpenStage runs a device entry in the current iteration.
	OpOpenStage
	// OpAllocationBudget limits additional live mbufs; -1 restores capacity.
	OpAllocationBudget
	// OpPoolCount samples live mbufs without advancing a worker.
	OpPoolCount
	// OpBench times repeated worker rounds over one recycled packet batch.
	OpBench
	// OpBenchReserve allocates writable rooms for the client's seeds.
	OpBenchReserve
	// OpBenchPrepare parses the seeds at their final addresses.
	OpBenchPrepare
	// OpBenchRelease frees the prepared batch.
	OpBenchRelease
	// OpInspectMark samples one byte's current sanitizer shadow by storage offset.
	OpInspectMark
	// The scalar handoff has no request body. Only its refusal uses a record.
	opRewrittenRound
	// OpParseFrames checks each contiguous frame without running a worker.
	OpParseFrames
	opUnknown Op = 255
)

// RefreshesMarks identifies ordinary operations that run against the
// client's current sanitizer shadow. An empty publication clears old marks.
func (m Op) RefreshesMarks() bool {
	switch m {
	case OpDeliver, OpReassign, OpBench, OpBeginRound, OpRound,
		OpPacketRound, OpSegmentedRound, OpStage, OpOpenStage:
		return true
	default:
		return false
	}
}

// Range is a run of storage bytes from an offset of the storage.
type Range struct {
	Offset uint64
	Size   uint64
}

// BenchConfig selects the input devices and packet restoration between rounds.
type BenchConfig struct {
	DeviceIDs     []uint16
	ResetPayload  bool
	ResetGeometry bool
}

// PacketDescriptor describes the head mbuf before disposal.
type PacketDescriptor struct {
	NetworkOffset, TransportOffset uint16
	RecircRemaining                uint16
	Headroom, Tailroom             uint16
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
// Most faults strike at the first request after startup other than quit.
type Fault string

const (
	// FaultNone runs the helper without a fault.
	FaultNone Fault = ""
	// FaultOldVersion advertises the previous protocol in the startup reply.
	FaultOldVersion Fault = "old-version"
	// FaultRefuseVersion requires the previous client version at startup.
	FaultRefuseVersion Fault = "refuse-version"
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
