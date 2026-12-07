package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "modules/l3b/dataplane/l3b_backing_linux.h"
*/
import "C"

import (
	"errors"
	"fmt"
	"os"

	"golang.org/x/sys/unix"
)

// StartWithBacking sends an attachment descriptor after recording the launch
// pidfd. The participant receives a private channel on descriptor 3.
//
// The caller must select the instance and pre-associated slot before launch.
// Keep the backing and stdio descriptors open and unchanged until this call
// returns, and keep all backing descriptors close-on-exec. The flag and file
// checks do not synchronize concurrent changes to those descriptors.
// This neither transfers ownership nor enrolls the child. Reap any returned
// process, including on handoff failure.
func (m *ProcessRoster) StartWithBacking(index int, executable string, arguments []string, stdio [3]*os.File, backing *os.File) (*os.Process, error) {
	return m.startWithBacking(index, executable, arguments, stdio, backing, nil, nil)
}

// startWithBacking launches one participant with the backing channel on
// descriptor 3 and the caller's extra descriptors after it.
//
// The extra descriptors are inherited in the given order starting at 4, so the
// argument that names the number and the file that lands there cannot drift: the
// caller passes both, and this function keeps the order.
func (m *ProcessRoster) startWithBacking(index int, executable string, arguments []string, stdio [3]*os.File, backing *os.File, env []string, extra []*os.File) (*os.Process, error) {
	if backing == nil {
		return nil, errors.New("l3b backing is missing")
	}
	descriptor, err := backing.SyscallConn()
	if err != nil {
		return nil, fmt.Errorf("l3b backing descriptor: %w", err)
	}
	var flagError error
	err = descriptor.Control(func(raw uintptr) {
		flags, err := unix.FcntlInt(raw, unix.F_GETFD, 0)
		if err != nil {
			flagError = err
		} else if flags&unix.FD_CLOEXEC == 0 {
			flagError = errors.New("l3b backing must be close-on-exec")
		}
	})
	if err := errors.Join(err, flagError); err != nil {
		return nil, fmt.Errorf("check l3b backing descriptor: %w", err)
	}
	backingInfo, err := backing.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat l3b backing: %w", err)
	}
	for _, stream := range stdio {
		if stream == nil {
			continue
		}
		streamInfo, err := stream.Stat()
		if err != nil {
			return nil, fmt.Errorf("stat l3b child stdio: %w", err)
		}
		if os.SameFile(backingInfo, streamInfo) {
			return nil, errors.New("l3b backing cannot be child stdio")
		}
	}
	channels, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("l3b backing channel: %w", err)
	}
	defer unix.Close(channels[0])
	for _, descriptor := range extra {
		if descriptor == nil {
			return nil, errors.New("l3b participant extra descriptor is missing")
		}
	}
	child := os.NewFile(uintptr(channels[1]), "l3b-child-channel")
	files := []*os.File{stdio[0], stdio[1], stdio[2], child}
	files = append(files, extra...)
	process, err := m.start(index, executable, arguments, &os.ProcAttr{
		Env:   env,
		Files: files,
	})
	_ = child.Close()
	if err != nil {
		return process, err
	}
	state := m.state
	state.mutex.Lock()
	defer state.mutex.Unlock()
	if state.sealed {
		return process, ErrExitUnproved
	}
	var sendError error
	err = descriptor.Control(func(raw uintptr) {
		sendError = unix.Sendmsg(channels[0], []byte{C.L3B_BACKING_MESSAGE}, unix.UnixRights(int(raw)), nil, unix.MSG_DONTWAIT|unix.MSG_NOSIGNAL)
	})
	if handoffError := errors.Join(err, sendError); handoffError != nil {
		return process, fmt.Errorf("send l3b backing descriptor: %w", handoffError)
	}
	return process, nil
}

// ReceiveBacking receives one close-on-exec descriptor and closes the channel.
//
// Call on the inherited, connected channel before starting any helpers. The
// caller still must validate the descriptor against its independent profile.
func ReceiveBacking(channel int) (*os.File, error) {
	descriptor, err := C.l3b_receive_backing(C.int(channel))
	if descriptor < 0 {
		if errors.Is(err, unix.EPROTO) {
			return nil, fmt.Errorf("invalid l3b backing handoff: %w", err)
		}
		return nil, fmt.Errorf("receive l3b backing descriptor: %w", err)
	}
	return os.NewFile(uintptr(descriptor), "l3b-backing"), nil
}
