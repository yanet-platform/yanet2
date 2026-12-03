// Package authority holds the supervisor's evidence for fencing shared effects.
package authority

import (
	"errors"
	"fmt"
	"os"
	"sync"
	"syscall"

	"golang.org/x/sys/unix"
)

// ErrExitUnproved means the roster still includes a live or unproved process.
var ErrExitUnproved = errors.New("l3b roster exit is not proved")

const (
	notStarted  = -1
	starting    = -2
	unknownExit = -3
)

// ProcessRoster retains the launch pidfds for one fixed set of processes.
//
// The supervisor must include every process that can retain shared effects,
// including separately started helpers. No process outside the roster may
// inherit that authority. A successful check does not settle shared state.
type ProcessRoster struct {
	state *processRosterState
}

type processRosterState struct {
	mutex  sync.Mutex
	pidfds []int
	sealed bool
	proved bool
}

// NewProcessRoster reserves one pidfd position per expected process.
func NewProcessRoster(processes int) *ProcessRoster {
	if processes <= 0 {
		return &ProcessRoster{}
	}
	pidfds := make([]int, processes)
	for index := range pidfds {
		pidfds[index] = notStarted
	}
	return &ProcessRoster{state: &processRosterState{pidfds: pidfds}}
}

// Start captures the pidfd at launch rather than looking it up by numeric PID.
//
// Do not give the child shared authority via inherited files. Grant it only
// after a successful start and a separate admission check. The caller must
// reap any returned process, even when the launch pidfd is unavailable.
func (m *ProcessRoster) Start(index int, executable string, arguments []string, files []*os.File) (*os.Process, error) {
	return m.start(index, executable, arguments, &os.ProcAttr{Files: files})
}

func (m *ProcessRoster) start(index int, executable string, arguments []string, attr *os.ProcAttr) (*os.Process, error) {
	return m.state.Start(index, executable, arguments, attr)
}

func (m *processRosterState) Start(index int, executable string, arguments []string, attr *os.ProcAttr) (*os.Process, error) {
	if m == nil {
		return nil, ErrExitUnproved
	}
	m.mutex.Lock()
	if m.sealed || index < 0 || index >= len(m.pidfds) || m.pidfds[index] != notStarted {
		m.mutex.Unlock()
		return nil, fmt.Errorf("cannot start process in l3b roster slot %d", index)
	}
	m.pidfds[index] = starting
	m.mutex.Unlock()

	pidfd := notStarted
	attr.Sys = &syscall.SysProcAttr{PidFD: &pidfd}
	process, err := os.StartProcess(executable, arguments, attr)
	m.mutex.Lock()
	defer m.mutex.Unlock()
	if err != nil {
		if m.pidfds != nil {
			m.pidfds[index] = notStarted
		}
		return nil, err
	}
	if m.pidfds == nil {
		if pidfd >= 0 {
			_ = unix.Close(pidfd)
		}
		return process, ErrExitUnproved
	}
	if pidfd < 0 {
		m.pidfds[index] = unknownExit
		return process, fmt.Errorf("%w: slot %d has no launch pidfd", ErrExitUnproved, index)
	}
	m.pidfds[index] = pidfd
	if m.sealed {
		return process, fmt.Errorf("%w: roster sealed during launch", ErrExitUnproved)
	}
	return process, nil
}

// ProveExit seals launches and checks that every recorded process has exited.
//
// An incomplete roster or unreadable pidfd never counts as proof. The check
// does not wait, signal, reap, or transfer authority; it can be retried with
// the same roster after shutdown progresses. Shutdown must collect outstanding
// launch results and stop and reap any children they return.
func (m *ProcessRoster) ProveExit() error {
	return m.state.ProveExit()
}

func (m *processRosterState) ProveExit() error {
	if m == nil {
		return ErrExitUnproved
	}
	m.mutex.Lock()
	defer m.mutex.Unlock()
	m.sealed = true
	if m.proved {
		return nil
	}
	if len(m.pidfds) == 0 {
		return ErrExitUnproved
	}
	poll := make([]unix.PollFd, len(m.pidfds))
	for index, pidfd := range m.pidfds {
		if pidfd < 0 {
			return fmt.Errorf("%w: slot %d has no launch pidfd", ErrExitUnproved, index)
		}
		poll[index] = unix.PollFd{Fd: int32(pidfd), Events: unix.POLLIN}
	}
	for {
		_, err := unix.Poll(poll, 0)
		if err == unix.EINTR {
			continue
		}
		if err != nil {
			return fmt.Errorf("%w: poll: %w", ErrExitUnproved, err)
		}
		break
	}
	for index, event := range poll {
		if event.Revents&unix.POLLIN == 0 || event.Revents&(unix.POLLERR|unix.POLLNVAL) != 0 {
			return fmt.Errorf("%w: slot %d", ErrExitUnproved, index)
		}
	}
	m.release()
	m.proved = true
	return nil
}

// Abandon releases the roster's pidfds without authorizing takeover or reuse.
func (m *ProcessRoster) Abandon() {
	m.state.Abandon()
}

func (m *processRosterState) Abandon() {
	if m == nil {
		return
	}
	m.mutex.Lock()
	defer m.mutex.Unlock()
	m.sealed = true
	m.proved = false
	m.release()
}

func (m *processRosterState) release() {
	for _, pidfd := range m.pidfds {
		if pidfd >= 0 {
			_ = unix.Close(pidfd)
		}
	}
	m.pidfds = nil
}
