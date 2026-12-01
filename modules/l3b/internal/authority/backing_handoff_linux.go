package authority

/*
#cgo CFLAGS: -D_GNU_SOURCE -I../../../../
#include "objects/l3b/api/l3b_backing_linux.h"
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
	return m.startWithBacking(backingLaunch{
		Index:      index,
		Executable: executable,
		Arguments:  arguments,
		Stdio:      stdio,
		Backing:    backing,
	})
}

type backingLaunch struct {
	Index      int
	Executable string
	Arguments  []string
	Stdio      [3]*os.File
	Backing    *os.File
	ExtraFiles []*os.File
	Env        []string
}

func (m *ProcessRoster) startWithBacking(launch backingLaunch) (*os.Process, error) {
	if launch.Backing == nil {
		return nil, errors.New("l3b backing is missing")
	}
	descriptor, err := launch.Backing.SyscallConn()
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
	backingInfo, err := launch.Backing.Stat()
	if err != nil {
		return nil, fmt.Errorf("stat l3b backing: %w", err)
	}
	for _, stream := range launch.Stdio {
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
	for _, file := range launch.ExtraFiles {
		if file == nil {
			return nil, errors.New("l3b child descriptor is missing")
		}
		info, err := file.Stat()
		if err != nil {
			return nil, fmt.Errorf("stat l3b child descriptor: %w", err)
		}
		if os.SameFile(backingInfo, info) {
			return nil, errors.New("l3b backing cannot be an extra child descriptor")
		}
	}
	channels, err := unix.Socketpair(unix.AF_UNIX, unix.SOCK_SEQPACKET|unix.SOCK_CLOEXEC, 0)
	if err != nil {
		return nil, fmt.Errorf("l3b backing channel: %w", err)
	}
	defer unix.Close(channels[0])
	child := os.NewFile(uintptr(channels[1]), "l3b-child-channel")
	files := append(
		[]*os.File{
			launch.Stdio[0],
			launch.Stdio[1],
			launch.Stdio[2],
			child,
		},
		launch.ExtraFiles...,
	)
	process, err := m.start(
		launch.Index,
		launch.Executable,
		launch.Arguments,
		&os.ProcAttr{
			Env:   launch.Env,
			Files: files,
		},
	)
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
