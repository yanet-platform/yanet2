//go:build linux && (amd64 || arm64)

// Package helperproto is the protocol between the native control plane's
// tests and the dataplane test helper.
//
// The mailbox and benchmark data rooms live in anonymous files inherited
// at startup. Neither mapping is part of the dataplane's storage.
//
// The protocol's records and values are defined once, in the helper's C
// header tests/native/dataplane_helper/protocol.h. The meson target
// native-layout generates their views from it with shmgen into
// zz_layout_<arch>.go, with a test of their sizes and offsets, as it
// generates the layout package; neither file is committed. The descriptor
// numbers, the doorbell bits and each command's body sizes come from
// there too.
package helperproto

// Version identifies the wire protocol and shared-storage contract.
const Version = int(ProtocolVersion)

// Assignment is the device queue a worker polls.
type Assignment struct {
	// DeviceID indexes the dataplane's devices.
	DeviceID uint16
	QueueID  uint16
}

// Op is a request the helper answers.
type Op = DataplaneHelperOp

const (
	// OpStart negotiates the version before creating the harness.
	OpStart = DataplaneHelperOpStart
	// OpDeliver hands a generation the client published to the workers.
	OpDeliver = DataplaneHelperOpDeliver
	// OpRound runs one round of frames on a worker and device.
	OpRound = DataplaneHelperOpRound
	// OpTime sets the time the next rounds run at.
	OpTime = DataplaneHelperOpTime
	// OpQuit frees the harness and ends the helper.
	OpQuit = DataplaneHelperOpQuit
	// OpProbePrepare runs the harness's ProbePrepare.
	OpProbePrepare = DataplaneHelperOpProbePrepare
	// OpPrepareCalls runs the harness's PrepareCalls.
	OpPrepareCalls = DataplaneHelperOpPrepareCalls
	// OpReassign runs the harness's Reassign.
	OpReassign = DataplaneHelperOpReassign
	// OpStage runs one device entry of a worker on frames, after a round
	// that polls no entry.
	OpStage = DataplaneHelperOpStage
	// OpSegmentedRound runs a round preserving each frame's mbuf segments.
	OpSegmentedRound = DataplaneHelperOpSegmentedRound
	// OpPacketRound runs contiguous packets with optional per-packet hashes.
	OpPacketRound = DataplaneHelperOpPacketRound
	// OpBeginRound starts a worker iteration without polling its entries.
	OpBeginRound = DataplaneHelperOpBeginRound
	// OpOpenStage runs a device entry in the current iteration.
	OpOpenStage = DataplaneHelperOpOpenStage
	// OpAllocationBudget limits additional live mbufs; -1 restores capacity.
	OpAllocationBudget = DataplaneHelperOpAllocationBudget
	// OpPoolCount samples live mbufs without advancing a worker.
	OpPoolCount = DataplaneHelperOpPoolCount
	// OpBench times repeated worker rounds over one recycled packet batch.
	OpBench = DataplaneHelperOpBench
	// OpBenchReserve allocates writable rooms for the client's seeds.
	OpBenchReserve = DataplaneHelperOpBenchReserve
	// OpBenchPrepare parses the seeds at their final addresses.
	OpBenchPrepare = DataplaneHelperOpBenchPrepare
	// OpBenchRelease frees the prepared batch.
	OpBenchRelease = DataplaneHelperOpBenchRelease
	// OpInspectMark samples one byte's current sanitizer shadow by storage offset.
	OpInspectMark = DataplaneHelperOpInspectMark
	// The scalar handoff has no request body. Only its refusal uses a record.
	opRewrittenRound = DataplaneHelperOpRewrittenRound
	// OpParseFrames checks each contiguous frame without running a worker.
	OpParseFrames    = DataplaneHelperOpParseFrames
	opUnknown     Op = 255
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
type Range = DataplaneHelperRange

// BenchConfig selects the input devices and packet restoration between rounds.
type BenchConfig struct {
	DeviceIDs     []uint16
	ResetPayload  bool
	ResetGeometry bool
}

// PacketDescriptor describes the head mbuf before disposal.
type PacketDescriptor = DataplaneHelperPacketDescriptor

// PrepareCall is one call of the prepare probe's recording hook: the
// module context, its configuration and the prepared buffer the hook was
// handed, as storage offsets.
type PrepareCall = DataplaneHelperPrepareCall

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
