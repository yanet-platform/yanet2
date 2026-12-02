package guest_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/tests/functional/framework/guest"
	"golang.org/x/sync/errgroup"
)

type request struct {
	Execute   string          `json:"execute"`
	Arguments json.RawMessage `json:"arguments"`
}

// agentServer supplies the real framing and one connection per operation.
func agentServer(t *testing.T, handle func(request) any, beforeSync ...func()) *guest.Client {
	t.Helper()
	return guest.NewClient(agentSocket(t, handle, beforeSync...))
}

// agentSocket serves protocol responses independently of a client's lifecycle.
func agentSocket(t *testing.T, handle func(request) any, beforeSync ...func()) string {
	t.Helper()
	directory, err := os.MkdirTemp("/tmp", "qga-test-")
	require.NoError(t, err)
	t.Cleanup(func() { _ = os.RemoveAll(directory) })
	listener, err := net.Listen("unix", filepath.Join(directory, "agent"))
	require.NoError(t, err)
	ctx, cancel := context.WithCancel(t.Context())
	var tasks errgroup.Group
	t.Cleanup(func() {
		cancel()
		_ = listener.Close()
		require.NoError(t, tasks.Wait())
	})
	tasks.Go(func() error {
		for {
			connection, err := listener.Accept()
			if err != nil {
				if errors.Is(err, net.ErrClosed) {
					return nil
				}
				return err
			}
			func() {
				defer connection.Close()
				stop := context.AfterFunc(ctx, func() { _ = connection.Close() })
				defer stop()
				reader := bufio.NewReader(connection)
				delimiter, err := reader.ReadByte()
				if err != nil {
					return
				}
				if delimiter != 0xff {
					t.Error("missing input flush")
					return
				}
				decoder := json.NewDecoder(reader)
				var first request
				if err := decoder.Decode(&first); err != nil {
					t.Error(err)
					return
				}
				var syncRequest struct {
					ID uint64 `json:"id"`
				}
				if err := json.Unmarshal(first.Arguments, &syncRequest); err != nil {
					t.Error(err)
					return
				}
				for _, hook := range beforeSync {
					hook()
				}
				// A second delimiter restarts even a partially read sync reply.
				_, _ = connection.Write([]byte("stale incomplete reply\xff{\"return\":12\xff"))
				encoder := json.NewEncoder(connection)
				if err := encoder.Encode(map[string]any{"return": syncRequest.ID}); err != nil {
					return
				}
				for {
					var current request
					if err := decoder.Decode(&current); err != nil {
						return
					}
					result := handle(current)
					if result == nil {
						return
					}
					if err := encoder.Encode(map[string]any{"return": result}); err != nil {
						return
					}
				}
			}()
		}
	})
	return filepath.Join(directory, "agent")
}

// Test_Client_Run_PreservesStatusAndBytes verifies that a nonzero exit preserves
// both output streams and does not trigger a replay of the command.
func Test_Client_Run_PreservesStatusAndBytes(t *testing.T) {
	var launches int
	var lock sync.Mutex
	client := agentServer(t, func(current request) any {
		switch current.Execute {
		case "guest-exec":
			lock.Lock()
			launches++
			lock.Unlock()
			return map[string]any{"pid": 123}
		case "guest-exec-status":
			return guest.Result{Exited: true, ExitCode: 7, Stdout: []byte("out\x00\xff"), Stderr: []byte("err\n")}
		default:
			t.Errorf("unexpected request %s", current.Execute)
			return nil
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	result, err := client.Run(ctx, "/bin/false")
	var exitError *guest.ExitError
	require.ErrorAs(t, err, &exitError)
	require.Equal(t, 7, result.ExitCode)
	require.Equal(t, []byte("out\x00\xff"), result.Stdout)
	require.Equal(t, []byte("err\n"), result.Stderr)
	lock.Lock()
	defer lock.Unlock()
	require.Equal(t, 1, launches)
}

// Test_Client_Run_LostReplyDoesNotReplay verifies that an uncertain launch is
// reported as a transport failure and the next operation uses a new session.
func Test_Client_Run_LostReplyDoesNotReplay(t *testing.T) {
	var launches atomic.Int32
	client := agentServer(t, func(current request) any {
		if current.Execute == "guest-exec" {
			launches.Add(1)
			return nil
		}
		return map[string]any{}
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_, err := client.Run(ctx, "/bin/true")
	require.Error(t, err)
	require.NoError(t, client.Ping(ctx))
	require.Equal(t, int32(1), launches.Load())
	require.ErrorContains(t, client.SaveSnapshot(ctx, func() error { return nil }), "uncertain")
	require.Error(t, client.Restore(ctx, func() error { return errors.New("restore failed") }))
	require.ErrorContains(t, client.SaveSnapshot(ctx, func() error { return nil }), "uncertain")
	require.NoError(t, client.Restore(ctx, func() error { return nil }))
	require.NoError(t, client.SaveSnapshot(ctx, func() error { return nil }))
}

// Test_Client_ReadTail_BoundsBytes verifies that appending after the size query
// cannot expand the requested tail, and invalid UTF-8 bytes survive unchanged.
func Test_Client_ReadTail_BoundsBytes(t *testing.T) {
	data := bytes.Repeat([]byte{0xff, 0x00}, 9000)
	var position int64
	client := agentServer(t, func(current request) any {
		var arguments struct {
			Offset int64 `json:"offset"`
			Whence int   `json:"whence"`
			Count  int64 `json:"count"`
		}
		if err := json.Unmarshal(current.Arguments, &arguments); err != nil {
			t.Error(err)
			return nil
		}
		switch current.Execute {
		case "guest-file-open":
			return 42
		case "guest-file-seek":
			if arguments.Whence == 2 {
				position = int64(len(data))
				data = append(data, []byte("new append")...)
			} else {
				position = arguments.Offset
			}
			return map[string]any{"position": position}
		case "guest-file-read":
			count := min(arguments.Count, 1000)
			part := data[position : position+count]
			position += count
			return map[string]any{"buf-b64": part, "eof": false}
		case "guest-file-close":
			return map[string]any{}
		default:
			t.Errorf("unexpected %s", current.Execute)
			return nil
		}
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	tail, err := client.ReadTail(ctx, "/log", 8192)
	require.NoError(t, err)
	require.True(t, tail.Truncated)
	require.Equal(t, bytes.Repeat([]byte{0xff, 0}, 4096), tail.Data)
}

// Test_Client_Exclusive_CancelQueuedCommand verifies that snapshot exclusion
// prevents a queued command from starting after its deadline is cancelled.
func Test_Client_Exclusive_CancelQueuedCommand(t *testing.T) {
	client := guest.NewClient("unused")
	entered := make(chan struct{})
	release := make(chan struct{})
	var tasks errgroup.Group
	t.Cleanup(func() { close(release); require.NoError(t, tasks.Wait()) })
	tasks.Go(func() error {
		return client.Exclusive(t.Context(), func() error { close(entered); <-release; return nil })
	})
	<-entered
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	cancel()
	_, err := client.Run(ctx, "/bin/true")
	require.True(t, errors.Is(err, context.Canceled))
}

// Test_Client_Abort_InterruptsWait verifies that cancellation stops host waiting
// without treating an unobserved guest exit as a safe snapshot boundary.
func Test_Client_Abort_InterruptsWait(t *testing.T) {
	polling := make(chan struct{})
	release := make(chan struct{})
	open := sync.OnceFunc(func() { close(release) })
	notify := sync.OnceFunc(func() { close(polling) })
	client := agentServer(t, func(current request) any {
		switch current.Execute {
		case "guest-exec":
			return map[string]any{"pid": 123}
		case "guest-exec-status":
			notify()
			<-release
			return guest.Result{Exited: true}
		default:
			return map[string]any{}
		}
	})
	t.Cleanup(open)
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	var tasks errgroup.Group
	t.Cleanup(func() { cancel(); _ = tasks.Wait() })
	tasks.Go(func() error { _, err := client.Run(ctx, "/bin/sleep", "60"); return err })
	<-polling
	client.Abort()
	open()
	require.ErrorIs(t, tasks.Wait(), context.Canceled)
	require.ErrorIs(t, client.Ping(ctx), context.Canceled)
	require.NoError(t, client.Restore(ctx, func() error { return nil }))
	require.NoError(t, client.Ping(ctx))
}

// Test_Client_Ping_CancelDuringSync verifies that handshake cancellation retains
// the context cause instead of reporting only a closed transport.
func Test_Client_Ping_CancelDuringSync(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	client := agentServer(t, func(request) any { return map[string]any{} }, cancel)
	require.ErrorIs(t, client.Ping(ctx), context.Canceled)
}

// Test_Client_ReadTail_CancelClosesHandle verifies that an aborted read closes
// its guest handle through a fresh connection before returning.
func Test_Client_ReadTail_CancelClosesHandle(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	closed := make(chan struct{})
	client := agentServer(t, func(current request) any {
		switch current.Execute {
		case "guest-file-open":
			return 42
		case "guest-file-seek":
			cancel()
			return nil
		case "guest-file-close":
			close(closed)
			return map[string]any{}
		default:
			t.Errorf("unexpected %s", current.Execute)
			return nil
		}
	})
	_, err := client.ReadTail(ctx, "/log", 8192)
	require.ErrorIs(t, err, context.Canceled)
	select {
	case <-closed:
	default:
		t.Fatal("guest handle was not closed")
	}
}

// Test_Client_SaveSnapshot_ThawsAfterFailure verifies that save failure retains
// its cause and thaws while excluding concurrent guest operations.
func Test_Client_SaveSnapshot_ThawsAfterFailure(t *testing.T) {
	for _, tc := range []struct {
		name   string
		cancel bool
	}{
		{name: "save fails"}, {name: "save cancelled", cancel: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var operations []string
			var lock sync.Mutex
			client := agentServer(t, func(current request) any {
				lock.Lock()
				defer lock.Unlock()
				operations = append(operations, current.Execute)
				return map[string]any{}
			})
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			failure := errors.New("save failed")
			err := client.SaveSnapshot(ctx, func() error {
				if tc.cancel {
					cancel()
				}
				queued, stop := context.WithCancel(t.Context())
				stop()
				require.ErrorIs(t, client.Ping(queued), context.Canceled)
				return failure
			})
			require.ErrorIs(t, err, failure)
			lock.Lock()
			defer lock.Unlock()
			require.Equal(t, []string{"guest-fsfreeze-freeze", "guest-fsfreeze-thaw"}, operations)
		})
	}
}

// Test_Client_Run_CollectsExitAfterLostReply verifies that cleanup preserves
// terminal output while returning the original transport failure.
func Test_Client_Run_CollectsExitAfterLostReply(t *testing.T) {
	polls := 0
	client := agentServer(t, func(current request) any {
		if current.Execute == "guest-exec" {
			return map[string]any{"pid": 123}
		}
		polls++
		if polls == 1 {
			return nil
		}
		return guest.Result{Exited: true, ExitCode: 23, Stderr: []byte("final diagnostic")}
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	result, err := client.Run(ctx, "/bin/false")
	require.Error(t, err)
	require.NotErrorIs(t, err, guest.ErrNeedsReset)
	require.True(t, result.Exited)
	require.Equal(t, 23, result.ExitCode)
	require.Equal(t, []byte("final diagnostic"), result.Stderr)
}

// Test_Client_ReadTail_LostOpenRequiresReset verifies that cancellation cannot
// hide the unknown lifetime of a file whose handle reply was lost.
func Test_Client_ReadTail_LostOpenRequiresReset(t *testing.T) {
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	client := agentServer(t, func(current request) any { cancel(); return nil })
	_, err := client.ReadTail(ctx, "/log", 8192)
	require.ErrorIs(t, err, context.Canceled)
	require.ErrorIs(t, err, guest.ErrNeedsReset)
}

// Test_Client_Abort_BetweenRequestsRejectsWork verifies that an operation-wide
// cancellation survives gaps between guest requests until a successful reset.
func Test_Client_Abort_BetweenRequestsRejectsWork(t *testing.T) {
	client := guest.NewClient("unused")
	client.Abort()
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	_, err := client.Run(ctx, "/bin/true")
	require.ErrorIs(t, err, context.Canceled)
}

// Test_Client_SaveSnapshot_AbortDuringSaveThawsAndReturnsCancellation verifies
// that a successful monitor reply cannot hide cancellation during the save.
func Test_Client_SaveSnapshot_AbortDuringSaveThawsAndReturnsCancellation(t *testing.T) {
	thawed := make(chan struct{})
	client := agentServer(t, func(current request) any {
		if current.Execute == "guest-fsfreeze-thaw" {
			close(thawed)
		}
		return map[string]any{}
	})
	ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
	defer cancel()
	err := client.SaveSnapshot(ctx, func() error { client.Abort(); return nil })
	require.ErrorIs(t, err, context.Canceled)
	select {
	case <-thawed:
	default:
		t.Fatal("cancelled save left guest filesystems frozen")
	}
}

// Test_Client_SaveSnapshot_ExcludesLiveRequest verifies that a competing request
// cannot complete until the save and its filesystem cleanup have finished.
func Test_Client_SaveSnapshot_ExcludesLiveRequest(t *testing.T) {
	socket := agentSocket(t, func(request) any { return map[string]any{} })
	synctest.Test(t, func(t *testing.T) {
		client := guest.NewClient(socket)
		entered, release := make(chan struct{}), make(chan struct{})
		open := sync.OnceFunc(func() { close(release) })
		var tasks errgroup.Group
		defer func() { open(); require.NoError(t, tasks.Wait()) }()
		tasks.Go(func() error {
			return client.SaveSnapshot(t.Context(), func() error { close(entered); <-release; return nil })
		})
		<-entered
		var finished atomic.Bool
		tasks.Go(func() error { err := client.Ping(t.Context()); finished.Store(true); return err })
		synctest.Wait()
		require.False(t, finished.Load(), "guest request bypassed the snapshot boundary")
		open()
		require.NoError(t, tasks.Wait())
		require.True(t, finished.Load())
	})
}
