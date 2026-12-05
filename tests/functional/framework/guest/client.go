// Package guest controls a Linux guest over the QEMU Guest Agent channel.
package guest

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"
)

// Client serializes requests, including across command polling and snapshots.
//
// Each operation opens and synchronizes a fresh connection. A failed operation
// is never replayed: its effects in the guest may already have happened.
type Client struct {
	path        string
	gate        chan struct{}
	uncertain   bool
	cancelMutex sync.Mutex
	cancel      context.CancelFunc
	aborted     bool
}

// NewClient targets the virtio-serial socket exposed by QEMU.
func NewClient(path string) *Client { return &Client{path: path, gate: make(chan struct{}, 1)} }

// Exclusive excludes guest operations while the caller saves or restores VM state.
func (m *Client) Exclusive(ctx context.Context, action func() error) error {
	select {
	case m.gate <- struct{}{}:
	case <-ctx.Done():
		return ctx.Err()
	}
	defer func() { <-m.gate }()
	if err := ctx.Err(); err != nil {
		return err
	}
	return action()
}

// FreshVM records that the caller has replaced all guest execution state.
func (m *Client) FreshVM(ctx context.Context) error {
	return m.Exclusive(ctx, func() error { m.uncertain = false; m.clearAbort(); return nil })
}

// Restore excludes requests until the restored agent has thawed its filesystems.
func (m *Client) Restore(ctx context.Context, action func() error) error {
	return m.Exclusive(ctx, func() error {
		err := action()
		thawError := m.thawAfter(ctx)
		m.uncertain = err != nil || thawError != nil
		if !m.uncertain {
			m.clearAbort()
		}
		return errors.Join(err, thawError)
	})
}

// SaveSnapshot holds the command boundary through freeze, save and thaw.
func (m *Client) SaveSnapshot(ctx context.Context, save func() error) error {
	return m.operation(ctx, func(ctx context.Context) error {
		if m.uncertain {
			return ErrNeedsReset
		}
		err := m.withSession(ctx, func(ctx context.Context, current *session) error {
			return current.call("guest-fsfreeze-freeze", nil, nil)
		})
		if err == nil {
			err = save()
		}
		thawError := m.thawAfter(ctx)
		if thawError != nil {
			m.uncertain = true
		}
		return errors.Join(err, thawError)
	})
}

func (m *Client) thawAfter(ctx context.Context) error {
	cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := m.withSession(cleanup, func(ctx context.Context, current *session) error {
		return current.call("guest-fsfreeze-thaw", nil, nil)
	}); err != nil {
		return fmt.Errorf("thaw guest filesystems: %w", err)
	}
	return nil
}

// ErrNeedsReset prevents new work after an unobserved guest resource lifetime.
var ErrNeedsReset = errors.New("guest outcome is uncertain; restore a snapshot or recreate the VM")

// Abort cancels the current operation and rejects queued work until VM reset.
// Guest execution retains its original deadline.
func (m *Client) Abort() {
	m.cancelMutex.Lock()
	defer m.cancelMutex.Unlock()
	m.aborted = true
	if m.cancel != nil {
		m.cancel()
	}
}

func (m *Client) setCancel(cancel context.CancelFunc) {
	m.cancelMutex.Lock()
	defer m.cancelMutex.Unlock()
	m.cancel = cancel
	if cancel != nil && m.aborted {
		cancel()
	}
}

func (m *Client) clearAbort() {
	m.cancelMutex.Lock()
	defer m.cancelMutex.Unlock()
	m.aborted = false
}

func (m *Client) session(ctx context.Context, action func(context.Context, *session) error) error {
	return m.operation(ctx, func(ctx context.Context) error { return m.withSession(ctx, action) })
}

// operation owns cancellation across both the request and its cleanup.
func (m *Client) operation(ctx context.Context, action func(context.Context) error) error {
	return m.Exclusive(ctx, func() error {
		ctx, cancel := context.WithCancel(ctx)
		defer cancel()
		m.setCancel(cancel)
		defer m.setCancel(nil)
		if err := ctx.Err(); err != nil {
			return err
		}
		err := action(ctx)
		if ctx.Err() != nil && !errors.Is(err, ctx.Err()) {
			return errors.Join(err, ctx.Err())
		}
		return err
	})
}

// withSession requires the operation gate to remain held until cleanup ends.
func (m *Client) withSession(ctx context.Context, action func(context.Context, *session) error) (err error) {
	defer func() {
		if ctx.Err() != nil {
			err = errors.Join(ctx.Err(), err)
		}
	}()
	connection, err := (&net.Dialer{}).DialContext(ctx, "unix", m.path)
	if err != nil {
		return err
	}
	defer connection.Close()
	if deadline, ok := ctx.Deadline(); ok {
		if err := connection.SetDeadline(deadline); err != nil {
			return err
		}
	}
	stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
	defer stop()
	current := &session{connection: connection, reader: bufio.NewReader(connection)}
	if err := current.synchronize(); err != nil {
		return err
	}
	return action(ctx, current)
}

// Ping checks that the agent is responding without running a guest process.
func (m *Client) Ping(ctx context.Context) error {
	return m.session(ctx, func(ctx context.Context, current *session) error { return current.call("guest-ping", nil, nil) })
}

// Result preserves exit status and output without terminal parsing.
type Result struct {
	Exited       bool   `json:"exited"`
	ExitCode     int    `json:"exitcode"`
	Signal       int    `json:"signal"`
	Stdout       []byte `json:"out-data"`
	Stderr       []byte `json:"err-data"`
	OutTruncated bool   `json:"out-truncated"`
	ErrTruncated bool   `json:"err-truncated"`
}

// ExitError distinguishes a command failure from transport failure.
type ExitError struct{ Result Result }

func (m *ExitError) Error() string {
	if m.Result.Signal != 0 {
		return fmt.Sprintf("guest command killed by signal %d", m.Result.Signal)
	}
	return fmt.Sprintf("guest command exited with code %d", m.Result.ExitCode)
}

// Run executes argv with a guest-side deadline, which also survives host loss.
//
// The deadline kills the command's process group. Deliberately detached work
// must instead be owned by a service. Output is returned on failures as well.
func (m *Client) Run(ctx context.Context, path string, arguments ...string) (Result, error) {
	var result Result
	deadline, ok := ctx.Deadline()
	if !ok {
		return result, errors.New("guest command requires a deadline")
	}
	err := m.operation(ctx, func(ctx context.Context) error {
		if m.uncertain {
			return ErrNeedsReset
		}
		var processID int
		err := m.withSession(ctx, func(ctx context.Context, current *session) error {
			remaining := time.Until(deadline)
			if remaining < time.Millisecond {
				return context.DeadlineExceeded
			}
			argv := []string{"--signal=KILL", "--", fmt.Sprintf("%.9fs", remaining.Seconds()), path}
			argv = append(argv, arguments...)
			// A lost launch/status reply cannot prove that the guest is quiescent.
			mayRun := true
			defer func() {
				if mayRun && !result.Exited {
					m.uncertain = true
				}
			}()
			var started struct {
				PID int `json:"pid"`
			}
			if err := current.call("guest-exec", map[string]any{"path": "/usr/bin/timeout", "arg": argv, "capture-output": true}, &started); err != nil {
				if _, ok := errors.AsType[*AgentError](err); ok {
					mayRun = false
				}
				return err
			}
			processID = started.PID
			if started.PID <= 0 {
				return errors.New("guest agent returned an invalid PID")
			}
			var waitError error
			result, waitError = current.waitExit(ctx, processID)
			if waitError != nil {
				return waitError
			}

			// QGA 8.2 can omit the truncation flag at its exact capture limit.
			if result.OutTruncated || result.ErrTruncated || len(result.Stdout) >= 16<<20 || len(result.Stderr) >= 16<<20 {
				return errors.New("guest command output was truncated")
			}
			if result.ExitCode != 0 || result.Signal != 0 {
				return &ExitError{Result: result}
			}
			return nil
		})
		if m.uncertain && processID > 0 {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), 2*time.Second)
			defer cancel()
			cleanupError := m.withSession(cleanup, func(ctx context.Context, current *session) error {
				collected, err := current.waitExit(ctx, processID)
				if err == nil {
					result = collected
					m.uncertain = false
				}
				return err
			})
			if cleanupError != nil {
				err = errors.Join(err, fmt.Errorf("collect guest command exit: %w", cleanupError))
			}
		}
		if m.uncertain {
			err = errors.Join(err, ErrNeedsReset)
		}
		return err
	})
	return result, err
}

// Thaw releases filesystems after booting directly from a frozen image.
func (m *Client) Thaw(ctx context.Context) error {
	return m.session(ctx, func(ctx context.Context, current *session) error {
		return current.call("guest-fsfreeze-thaw", nil, nil)
	})
}

// Tail contains at most the requested number of bytes, with explicit omission.
type Tail struct {
	Data      []byte
	Truncated bool
}

// ReadTail reads a bounded tail at the file's observed end, even during appends.
func (m *Client) ReadTail(ctx context.Context, path string, limit int) (Tail, error) {
	var tail Tail
	if limit <= 0 || limit > 1<<20 {
		return tail, errors.New("invalid guest tail limit")
	}
	err := m.operation(ctx, func(ctx context.Context) error {
		if m.uncertain {
			return ErrNeedsReset
		}
		var handle int64
		err := m.withSession(ctx, func(ctx context.Context, current *session) error {
			if err := current.call("guest-file-open", map[string]any{"path": path, "mode": "rb"}, &handle); err != nil {
				if _, ok := errors.AsType[*AgentError](err); !ok {
					m.uncertain = true
					return errors.Join(err, ErrNeedsReset)
				}
				return err
			}
			var position struct {
				Position int64 `json:"position"`
			}
			if err := current.call("guest-file-seek", map[string]any{"handle": handle, "offset": 0, "whence": 2}, &position); err != nil {
				return err
			}
			size := position.Position
			tail.Truncated = size > int64(limit)
			count := min(size, int64(limit))
			if err := current.call("guest-file-seek", map[string]any{"handle": handle, "offset": size - count, "whence": 0}, &position); err != nil {
				return err
			}
			for int64(len(tail.Data)) < count {
				var part struct {
					Data []byte `json:"buf-b64"`
					EOF  bool   `json:"eof"`
				}
				if err := current.call("guest-file-read", map[string]any{"handle": handle, "count": count - int64(len(tail.Data))}, &part); err != nil {
					return err
				}
				if len(part.Data) == 0 {
					return io.ErrUnexpectedEOF
				}
				if int64(len(part.Data)) > count-int64(len(tail.Data)) {
					return errors.New("oversized guest file response")
				}
				tail.Data = append(tail.Data, part.Data...)
			}
			return nil
		})
		if handle > 0 {
			cleanup, cancel := context.WithTimeout(context.WithoutCancel(ctx), time.Second)
			defer cancel()
			closeError := m.withSession(cleanup, func(ctx context.Context, current *session) error {
				return current.call("guest-file-close", map[string]any{"handle": handle}, nil)
			})
			if closeError != nil {
				m.uncertain = true
				err = errors.Join(err, fmt.Errorf("close guest log: %w", closeError), ErrNeedsReset)
			}
		}
		return err
	})
	return tail, err
}

func (m *session) waitExit(ctx context.Context, processID int) (Result, error) {
	var result Result
	for {
		if err := m.call("guest-exec-status", map[string]any{"pid": processID}, &result); err != nil {
			return result, err
		}
		if result.Exited {
			return result, nil
		}
		select {
		case <-ctx.Done():
			return result, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}
