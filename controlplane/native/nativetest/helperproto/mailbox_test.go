//go:build linux && (amd64 || arm64)

package helperproto_test

import (
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"reflect"
	"syscall"
	"testing"
	"time"
	"unsafe"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/yanet-platform/yanet2/controlplane/native/nativetest/helperproto"
)

// mailboxes maps an anonymous file twice so that the endpoints never share
// Go pointers or mapping addresses.
func mailboxes(t *testing.T) (*helperproto.Mailbox, *helperproto.Mailbox) {
	t.Helper()
	client, err := helperproto.NewMailbox()
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, client.Close()) })
	file, err := os.OpenFile(fmt.Sprintf("/proc/self/fd/%d", client.File().Fd()), os.O_RDWR, 0)
	require.NoError(t, err)
	helper, err := helperproto.OpenMailbox(file)
	require.NoError(t, err)
	t.Cleanup(func() { require.NoError(t, helper.Close()) })
	return client, helper
}

// serveMailbox keeps both mappings alive until the helper leaves its wait.
func serveMailbox(t *testing.T, client *helperproto.Mailbox, serve func() error) {
	t.Helper()
	var group errgroup.Group
	group.Go(func() error {
		defer client.HelperExited()
		return serve()
	})
	t.Cleanup(func() {
		client.ClientExited()
		require.NoError(t, group.Wait())
	})
}

// Test_Mailbox_PayloadOwnership verifies that large mark sets and segmented
// requests survive remapping, and subsequent requests cannot alter a result.
func Test_Mailbox_PayloadOwnership(t *testing.T) {
	client, helper := mailboxes(t)
	marks := make([]helperproto.Range, 10000)
	for idx := range marks {
		marks[idx] = helperproto.Range{Offset: uint64(idx) * 4096, Size: uint64(idx) + 1}
	}
	segments := [][][]byte{{{1, 2}, {3}}, {{4}}}
	fill := func(writer *helperproto.Message, packets *helperproto.Packets) {
		writer.Segmented(&packets.Segments, segments)
	}
	serveMailbox(t, client, func() error {
		for idx := range 2 {
			if _, err := helper.WaitRequest(false); err != nil {
				return err
			}
			request, err := helper.Read()
			if err != nil {
				return err
			}
			packets := helperproto.SegmentedRound.Input(request)
			if packets != helperproto.SegmentedRound.Input(request) {
				return errors.New("request body moved within one publication")
			}
			if !reflect.DeepEqual(request.Segments(&packets.Segments), segments) || !reflect.DeepEqual(helperproto.Get(request, &request.Marks), marks) {
				return errors.New("request or marks changed")
			}
			if err := helper.Respond(helperproto.SegmentedRound.Result(func(writer *helperproto.Message, result *helperproto.RoundOutput) {
				writer.Frames(&result.Output, [][]byte{{byte(idx)}})
			})); err != nil {
				return err
			}
		}
		return nil
	})
	round := func() [][]byte {
		var frames [][]byte
		err := client.Call(helperproto.SegmentedRound.Bind(fill, func(reply *helperproto.Message, result *helperproto.RoundOutput) {
			frames = reply.FrameBytes(&result.Output, true)
		}), marks, time.Second)
		require.NoError(t, err)
		return frames
	}
	first, second := round(), round()
	require.Equal(t, [][]byte{{0}}, first)
	require.Equal(t, [][]byte{{1}}, second)
}

// Test_Mailbox_InvalidSpan verifies that malformed relative targets and
// repeated reads beyond the published extent cannot enlarge a request.
func Test_Mailbox_InvalidSpan(t *testing.T) {
	for _, fault := range []string{"outside payload", "length overflow", "unaligned table", "repeated table"} {
		t.Run(fault, func(t *testing.T) {
			client, helper := mailboxes(t)
			serveMailbox(t, client, func() error {
				for idx := range 2 {
					if _, err := helper.WaitRequest(false); err != nil {
						return err
					}
					request, err := helper.Read()
					if err != nil {
						return err
					}
					input := helperproto.SegmentedRound.Input(request)
					if idx == 0 {
						switch fault {
						case "outside payload":
							input.Segments.Ptr.Set((*helperproto.Frames)(unsafe.Pointer(input)))
						case "length overflow":
							input.Segments.Len = math.MaxUint64
						case "unaligned table":
							input.Segments.Ptr.Set((*helperproto.Frames)(unsafe.Add(unsafe.Pointer(input.Segments.Ptr.Get()), 1)))
						case "repeated table":
							request.Segments(&input.Segments)
						}
					}
					request.Segments(&input.Segments)
					failure := request.Err
					response := helperproto.SegmentedRound.Result(func(*helperproto.Message, *helperproto.RoundOutput) {})
					if failure != nil {
						response = helperproto.Refuse(failure)
					}
					if err := helper.Respond(response); err != nil {
						return err
					}
				}
				return nil
			})
			for idx := range 2 {
				err := client.Call(helperproto.SegmentedRound.Bind(func(writer *helperproto.Message, input *helperproto.Packets) {
					writer.Segmented(&input.Segments, [][][]byte{{make([]byte, 16)}})
				}, nil), nil, time.Second)
				if idx == 0 {
					require.ErrorIs(t, err, helperproto.ErrRefused)
				} else {
					require.NoError(t, err)
				}
			}
		})
	}
}

// Test_Mailbox_RewrittenRound verifies that a full refusal can interrupt a
// series of scalar replies without leaving a stale refusal or elapsed time.
func Test_Mailbox_RewrittenRound(t *testing.T) {
	client, helper := mailboxes(t)
	serveMailbox(t, client, func() error {
		for idx := range 3 {
			if idx == 1 {
				if _, err := helper.WaitRequest(true); err != nil {
					return err
				}
				if _, err := helper.Read(); err != nil {
					return err
				}
				if err := helper.Respond(nil); err != nil {
					return err
				}
			}
			inline, err := helper.WaitRequest(true)
			if err != nil {
				return err
			}
			if !inline {
				return errors.New("expected an inline benchmark round")
			}
			if idx == 1 {
				if err := helper.Respond(helperproto.Refuse(syscall.EINVAL)); err != nil {
					return err
				}
			} else {
				helper.RespondElapsed(time.Duration(idx))
			}
		}
		return nil
	})
	for idx := range 3 {
		if idx == 1 {
			// A nested command must not supply the next inline refusal's opcode.
			require.NoError(t, client.Call(helperproto.BeginRound.Bind(nil, nil), nil, time.Second))
		}
		elapsed, err := client.RewrittenRound(time.Second)
		if idx == 1 {
			require.ErrorIs(t, err, syscall.EINVAL)
			require.ErrorIs(t, err, helperproto.ErrRefused)
		} else {
			require.NoError(t, err)
			require.Equal(t, time.Duration(idx), elapsed)
		}
	}
}

// Test_Mailbox_MalformedRefusalEndsExchange verifies that neither handoff
// accepts a malformed refusal or publishes another command after it.
func Test_Mailbox_MalformedRefusalEndsExchange(t *testing.T) {
	invalidExtent := func(length uint64) func(*helperproto.Message) {
		return func(reply *helperproto.Message) {
			reply.String(&reply.ErrorText, "refused")
			reply.ErrorText.Len = length
		}
	}
	errnoOnly := func(reply *helperproto.Message) { reply.ErrorNumber = 22 }
	for _, tc := range []struct {
		name   string
		inline bool
		fill   func(*helperproto.Message)
	}{
		{"ordinary empty with target", false, invalidExtent(0)},
		{"inline empty with target", true, invalidExtent(0)},
		{"ordinary oversized", false, invalidExtent(math.MaxUint64)},
		{"inline oversized", true, invalidExtent(math.MaxUint64)},
		{"ordinary errno without text", false, errnoOnly},
		{"inline errno without text", true, errnoOnly},
		{"ordinary refusal without text", false, helperproto.Refuse(errors.New(""))},
		{"inline refusal without text", true, helperproto.Refuse(errors.New(""))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, helper := mailboxes(t)
			serveMailbox(t, client, func() error {
				inline, err := helper.WaitRequest(tc.inline)
				if err != nil {
					return err
				}
				if !inline {
					if _, err := helper.Read(); err != nil {
						return err
					}
				}
				return helper.Respond(tc.fill)
			})
			var err error
			if tc.inline {
				_, err = client.RewrittenRound(time.Second)
			} else {
				err = client.Call(helperproto.BeginRound.Bind(nil, nil), nil, time.Second)
			}
			require.Error(t, err)
			require.NotErrorIs(t, err, helperproto.ErrRefused)
			nextErr := client.Call(helperproto.Quit.Bind(nil, nil), nil, time.Second)
			require.ErrorIs(t, nextErr, err)
		})
	}
}

// Test_Mailbox_WrongReply verifies that even a well-formed response cannot
// complete a different kind of exchange or a different command.
func Test_Mailbox_WrongReply(t *testing.T) {
	wrongOpcode := func(helper *helperproto.Mailbox) error {
		return helper.Respond(func(reply *helperproto.Message) {
			helperproto.Refuse(syscall.EINVAL)(reply)
			// The opcode is the first byte of the variable-size record.
			_, reply.Err = helper.File().WriteAt([]byte{byte(helperproto.OpBenchRelease)}, int64(os.Getpagesize()))
		})
	}
	for _, tc := range []struct {
		name    string
		inline  bool
		respond func(*helperproto.Mailbox) error
	}{
		{"elapsed for ordinary call", false, func(helper *helperproto.Mailbox) error {
			helper.RespondElapsed(time.Second)
			return nil
		}},
		{"wrong ordinary opcode", false, wrongOpcode},
		{"ordinary refusal for inline round", true, wrongOpcode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			client, helper := mailboxes(t)
			serveMailbox(t, client, func() error {
				inline, err := helper.WaitRequest(tc.inline)
				if err != nil {
					return err
				}
				if !inline {
					if _, err := helper.Read(); err != nil {
						return err
					}
				}
				return tc.respond(helper)
			})
			var err error
			if tc.inline {
				_, err = client.RewrittenRound(time.Second)
			} else {
				err = client.Call(helperproto.PoolCount.Bind(nil, nil), nil, time.Second)
			}
			require.Error(t, err)
			require.NotErrorIs(t, err, helperproto.ErrRefused)
			require.ErrorIs(t, client.Call(helperproto.Quit.Bind(nil, nil), nil, time.Second), err)
		})
	}
}

// Test_Mailbox_RequestStatus verifies that a refusal cannot be used as input.
func Test_Mailbox_RequestStatus(t *testing.T) {
	client, helper := mailboxes(t)
	serveMailbox(t, client, func() error {
		if _, err := helper.WaitRequest(false); err != nil {
			return err
		}
		_, err := helper.Read()
		if err == nil {
			return errors.New("accepted reply status on a request")
		}
		return helper.Respond(helperproto.Refuse(syscall.EINVAL))
	})
	err := client.Call(helperproto.BeginRound.Bind(func(request *helperproto.Message, _ *int) {
		helperproto.Refuse(syscall.EIO)(request)
	}, nil), nil, time.Second)
	require.ErrorIs(t, err, syscall.EINVAL)
}

// Test_Mailbox_ShortRequest verifies that a readable opcode owns its refusal;
// an unidentified publication cannot reuse the previous response identity.
func Test_Mailbox_ShortRequest(t *testing.T) {
	for _, opcode := range []byte{byte(helperproto.OpBeginRound), 255} {
		t.Run(fmt.Sprintf("opcode %d", opcode), func(t *testing.T) {
			client, helper := mailboxes(t)
			serveMailbox(t, client, func() error {
				if _, err := helper.WaitRequest(false); err != nil {
					return err
				}
				if _, err := helper.File().WriteAt([]byte{opcode}, int64(os.Getpagesize())); err != nil {
					return err
				}
				_, err := helper.Read()
				if err == nil {
					return errors.New("accepted invalid request")
				}
				if opcode == 255 {
					if helper.Respond(nil) != err {
						return errors.New("unidentified request did not end the exchange")
					}
					return nil
				}
				return helper.Respond(func(reply *helperproto.Message) {
					if reply.Opcode() != helperproto.OpBeginRound {
						reply.Err = errors.New("lost opcode of short request")
						return
					}
					helperproto.Refuse(syscall.EINVAL)(reply)
				})
			})
			err := client.Call(helperproto.Quit.Bind(nil, nil), nil, time.Second)
			if opcode == 255 {
				require.ErrorIs(t, err, io.EOF)
			} else {
				require.Error(t, err)
				require.NotErrorIs(t, err, helperproto.ErrRefused)
			}
		})
	}
}

// Test_Mailbox_WaitTermination verifies that a missing peer cannot leave an
// inline benchmark blocked after its deadline or an exit notification.
func Test_Mailbox_WaitTermination(t *testing.T) {
	t.Run("helper exit already observed", func(t *testing.T) {
		client, helper := mailboxes(t)
		client.HelperExited()
		called := false
		err := client.Call(helperproto.BenchRelease.Bind(func(*helperproto.Message, *helperproto.Empty) {
			called = true
		}, nil), nil, time.Second)
		require.ErrorIs(t, err, io.EOF)
		require.False(t, called)
		client.ClientExited()
		_, err = helper.WaitRequest(false)
		require.ErrorIs(t, err, io.EOF)
	})
	t.Run("helper misses deadline", func(t *testing.T) {
		client, helper := mailboxes(t)
		err := client.Call(helperproto.SetTime.Bind(helperproto.Scalar(int64(12)), nil), nil, time.Millisecond)
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		err = client.Call(helperproto.Quit.Bind(nil, nil), nil, time.Second)
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		_, err = client.RewrittenRound(time.Second)
		require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		client.ClientExited()
		inline, err := helper.WaitRequest(false)
		require.NoError(t, err)
		require.False(t, inline)
		request, err := helper.Read()
		require.NoError(t, err)
		require.Equal(t, helperproto.OpTime, request.Opcode())
		require.EqualValues(t, 12, *helperproto.SetTime.Input(request))
		_, err = helper.WaitRequest(false)
		require.ErrorIs(t, err, io.EOF)
	})
	t.Run("helper exits before replying", func(t *testing.T) {
		client, helper := mailboxes(t)
		serveMailbox(t, client, func() error {
			_, err := helper.WaitRequest(true)
			return err
		})
		_, err := client.RewrittenRound(time.Second)
		require.ErrorIs(t, err, io.EOF)
	})
}

// Test_Mailbox_RejectsShortFile verifies that an incomplete control page is
// refused before the helper tries to access its shared sequence numbers.
func Test_Mailbox_RejectsShortFile(t *testing.T) {
	file, err := helperproto.NewFile("short-mailbox")
	require.NoError(t, err)
	require.NoError(t, file.Truncate(1))
	_, err = helperproto.OpenMailbox(file)
	require.Error(t, err)
}
