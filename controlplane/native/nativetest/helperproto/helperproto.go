//go:build linux && (amd64 || arm64)

// Package helperproto is the protocol between the native control plane's
// tests and the dataplane test helper.
//
// The protocol's records and values are defined once, in the helper's C
// header tests/native/dataplane_helper/protocol.h. The meson target
// native-layout generates their views from it with shmgen into
// zz_layout_<arch>.go, with a test of their sizes and offsets, as it
// generates the layout package, and writes the protocol's version, a hash
// of those views, into zz_layout_version_<arch>.go; none of the files is
// committed. The views of the dataplane structures the client builds and
// reads in place, an mbuf, a packet and the harness's configuration, come
// from there too.
package helperproto

import (
	"io"
	"runtime"
	"sync/atomic"
	"unsafe"

	"golang.org/x/sys/unix"
)

// Version identifies the protocol the helper publishes.
const Version = ProtocolVersion

// Channel is the request and report the client and the helper share.
type Channel = DataplaneHelperChannel

// Request is an operation and the words it reads.
type Request = DataplaneHelperRequest

// Report is the helper's answer to a request.
type Report = DataplaneHelperReport

// Range is a run of storage bytes from an offset of the storage.
type Range = DataplaneHelperRange

// Assignment is the device queue a worker polls.
type Assignment struct {
	// DeviceID indexes the dataplane's devices.
	DeviceID uint16
	QueueID  uint16
}

// PacketDescriptor is what the dataplane keeps about a packet beside its
// bytes, read from its head mbuf before its disposal.
type PacketDescriptor struct {
	NetworkOffset   uint16
	TransportOffset uint16
	RecircRemaining uint16
	// Headroom is the room left to prepend headers, past the packet's own
	// descriptor; Tailroom the room left behind the first segment.
	Headroom      uint16
	Tailroom      uint16
	TransportType uint16
}

// PrepareCall is one call of the prepare probe's recording hook: the
// module context, its configuration and the prepared buffer the hook was
// handed, as storage offsets.
type PrepareCall struct {
	ModuleEctx uint64
	Module     uint64
	Buffer     uint64
}

// ChannelOf returns the channel at the end of the storage.
func ChannelOf(storage []byte) *Channel {
	offset := (uintptr(len(storage)) - unsafe.Sizeof(Channel{})) &^ 63
	return (*Channel)(unsafe.Pointer(&storage[offset]))
}

// spins is how many times a waiter reads its word before it sleeps, so a
// peer on another CPU answers to a waiter still running.
var spins = 32768

func init() {
	if runtime.NumCPU() == 1 {
		spins = 0
	}
}

const (
	futexWait = 0
	futexWake = 1
)

// Publish stores the sequence and wakes the peer sleeping on the word.
func Publish(word *uint32, sequence uint32) {
	atomic.StoreUint32(word, sequence)
	unix.Syscall6(unix.SYS_FUTEX, uintptr(unsafe.Pointer(word)), futexWake, 1, 0, 0, 0)
}

// Close marks the word closed and wakes the peer sleeping on it.
func Close(word *uint32) {
	atomic.OrUint32(word, Closed)
	unix.Syscall6(unix.SYS_FUTEX, uintptr(unsafe.Pointer(word)), futexWake, 1, 0, 0, 0)
}

// Await waits until the word holds the sequence, or returns io.EOF once it
// is closed short of it: a peer may answer and then exit.
func Await(word *uint32, sequence uint32) error {
	for spin := 0; ; spin++ {
		value := atomic.LoadUint32(word)
		switch {
		case value&^Closed == sequence:
			return nil
		case value&Closed != 0:
			return io.EOF
		case spin < spins:
			continue
		}
		unix.Syscall6(unix.SYS_FUTEX, uintptr(unsafe.Pointer(word)), futexWait, uintptr(value), 0, 0, 0)
	}
}
