//go:build cgo && linux && (amd64 || arm64)

// Command dataplane-helper runs the dataplane test harness as a process of
// its own, for the native control plane's tests.
//
// The client creates the storage and passes its descriptor. The helper maps
// it, publishes its version and base in the channel at the storage's end
// and then answers one request at a time until quit: each request calls the
// harness with the words it carries, and each report carries what the call
// returned. The client builds the packets and the harness's configuration
// in the storage and reads the results there; once the harness is created
// the client is the only allocator of the control-plane zone. The helper
// dies with the client by the parent-death signal the client starts it with.
// A panic aborts the helper with every stack on its error output.
package main

import (
	"fmt"
	"os"
	"runtime/debug"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

func main() {
	// A panic is a crash of the helper, never a reply.
	debug.SetTraceback("crash")
	exitCode := run()
	if exitCode == 0 {
		prepareExit()
	}
	os.Exit(exitCode)
}

// helper is the harness running in the client's storage.
type helper struct {
	harness
	storage []byte
	channel *helperproto.Channel
	// cpStart and cpEnd are the storage offsets of the control-plane zone.
	cpStart uint64
	cpEnd   uint64
}

// run serves the client and returns the helper's exit status: zero after
// a clean quit and 1 for a failure.
func run() int {
	file := os.NewFile(uintptr(helperproto.StorageFD), "storage")
	info, err := file.Stat()
	if err != nil {
		fmt.Fprintf(os.Stderr, "dataplane helper: %v\n", err)
		return 1
	}
	storage, err := helperproto.MapStorage(file, uint64(info.Size()), shmalloc.MaxAlign)
	if err != nil {
		fmt.Fprintf(os.Stderr, "dataplane helper: map the storage: %v\n", err)
		return 1
	}
	m := &helper{storage: storage.Bytes, channel: helperproto.ChannelOf(storage.Bytes)}
	enableLog()
	m.channel.Version = uint64(helperproto.Version)
	m.channel.Base = uint64(uintptr(unsafe.Pointer(&m.storage[0])))
	m.channel.Optimized = optimized()
	helperproto.Publish(&m.channel.ReplySequence, 1)
	for sequence := uint32(2); ; sequence++ {
		if err := helperproto.Await(&m.channel.RequestSequence, sequence); err != nil {
			fmt.Fprintf(os.Stderr, "dataplane helper: %v\n", err)
			return 1
		}
		// The request is the client's again once the reply is published.
		request := m.channel.Request
		// The client allocates in the control-plane zone, which exists
		// once the harness does.
		if m.ut != nil {
			unpoison(m.storage[m.cpStart:m.cpEnd])
		}
		m.channel.Report = m.answer(&request)
		status := m.channel.Report.Status
		if request.Op == uint64(helperproto.OpStart) && status == 0 {
			config := (*helperproto.DataplaneUtConfig)(m.pointer(request.Address))
			m.cpStart, m.cpEnd = config.DpMemory, config.DpMemory+config.CpMemory
		}
		helperproto.Publish(&m.channel.ReplySequence, sequence)
		switch {
		case request.Op == uint64(helperproto.OpStart) && status != 0:
			return 1
		case request.Op == uint64(helperproto.OpQuit):
			return 0
		}
	}
}

// pointer returns the helper's address as a pointer, nil for zero.
func (m *helper) pointer(address uint64) unsafe.Pointer {
	if address == 0 {
		return nil
	}
	return unsafe.Add(unsafe.Pointer(&m.storage[0]), address-uint64(uintptr(unsafe.Pointer(&m.storage[0]))))
}
