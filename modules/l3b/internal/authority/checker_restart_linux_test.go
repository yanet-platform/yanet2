package authority_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/binary"
	"encoding/json/jsontext"
	json "encoding/json/v2"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"os/exec"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	cp "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"
)

type checkerClockDomain struct {
	BootID string
	Device uint64
	Inode  uint64
}

type checkerProcessResult struct {
	PID        int
	Domain     checkerClockDomain
	StartedNS  int64
	FinishedNS int64
	LeaseMS    uint32
	Wire       []byte
	Witness    []byte
}

func readCheckerClockDomain(t *testing.T) checkerClockDomain {
	t.Helper()
	boot, err := os.ReadFile("/proc/sys/kernel/random/boot_id")
	require.NoError(t, err)
	bootID := strings.TrimSpace(string(boot))
	require.Len(t, bootID, 36)
	var namespace unix.Stat_t
	require.NoError(t, unix.Stat("/proc/thread-self/ns/time", &namespace))
	return checkerClockDomain{BootID: bootID, Device: uint64(namespace.Dev), Inode: uint64(namespace.Ino)}
}

func checkerBootTimeNS(t *testing.T) int64 {
	t.Helper()
	var timeSpec unix.Timespec
	require.NoError(t, unix.ClockGettime(unix.CLOCK_BOOTTIME, &timeSpec))
	return timeSpec.Nano()
}

// runCheckerChild emits measured and controlled views from the same stream.
func runCheckerChild(t *testing.T, url string) {
	t.Helper()
	input, output := jsontext.NewDecoder(os.Stdin), jsontext.NewEncoder(os.Stdout)
	var template []byte
	require.NoError(t, json.UnmarshalDecode(input, &template))
	view := new(pb.SubmitHealthViewRequest)
	require.NoError(t, proto.Unmarshal(template, view))
	check := view.Checks[0]
	key := check.Real.Key
	address, ok := netip.AddrFromSlice(key.DestinationAddress)
	require.True(t, ok && address == netip.MustParseAddr("127.0.0.1"))
	target := netip.AddrPortFrom(address, uint16(key.GetPort()))
	request, err := proto.Marshal(&pb.OpenHealthStreamRequest{
		AssignmentId: view.Context.AssignmentId,
		ActivationId: view.Context.ActivationId,
	})
	require.NoError(t, err)
	response, err := http.Post(url, "application/protobuf", bytes.NewReader(request))
	require.NoError(t, err)
	defer response.Body.Close()
	require.Equal(t, http.StatusOK, response.StatusCode)
	raw, err := io.ReadAll(response.Body)
	require.NoError(t, err)
	stream := new(pb.OpenHealthStreamResponse)
	require.NoError(t, proto.Unmarshal(raw, stream))
	view.Context.StreamId = stream.StreamId

	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	result := checkerProcessResult{PID: os.Getpid(), Domain: readCheckerClockDomain(t), LeaseMS: stream.ValidForMs}
	result.StartedNS = checkerBootTimeNS(t)
	connection, err := net.DialTimeout("tcp4", target.String(), 500*time.Millisecond)
	result.FinishedNS = checkerBootTimeNS(t)
	require.NoError(t, err)
	require.NoError(t, connection.Close())
	require.Equal(t, result.Domain, readCheckerClockDomain(t))
	success := true
	check.Success = &success
	encodeView := func(startedMS, completedMS uint64) []byte {
		t.Helper()
		check.ProbeStartedMs = startedMS
		check.ProbeCompletedMs = completedMS
		require.NoError(t, view.Validate())
		wire, err := proto.Marshal(view)
		require.NoError(t, err)
		return wire
	}
	result.Witness = encodeView(check.GetProbeStartedMs(), check.GetProbeCompletedMs())
	check.ProbeId = binary.BigEndian.AppendUint64(nil, uint64(result.StartedNS))
	result.Wire = encodeView(
		uint64(result.StartedNS/int64(time.Millisecond)),
		uint64(result.FinishedNS/int64(time.Millisecond)),
	)
	require.NoError(t, json.MarshalEncode(output, result))
	var released bool
	require.NoError(t, json.UnmarshalDecode(input, &released))
	require.True(t, released)
	require.NoError(t, json.MarshalEncode(output, released))
}

// Test_CheckerRestartOpenHealthStream verifies that a child-produced view is
// fenced after stream replacement, even with the same timestamps as the new view.
//
// Only the parent owns the backing and supplies a test principal. Loopback
// transport and child clock observations do not prove Gateway auth or provenance.
func Test_CheckerRestartOpenHealthStream(t *testing.T) {
	if url := os.Getenv("L3B_TEST_OPEN_URL"); url != "" {
		runCheckerChild(t, url)
		return
	}
	callbackCompleted := false
	authority.WithAcceptedHealthForTest(t, func(file *os.File, blocks []uint64, config uint64, scope *pb.OpenHealthStreamRequest, target authority.ProbeTarget) {
		b, err := cp.NewPublisherHealthBackend(file, cp.PublisherProfile{Instance: 19, Participants: 2, Guards: 4, ClaimsPerParticipant: 14, BlockBytes: blocks}, 1, 2, config)
		require.NoError(t, err)
		defer b.Close()
		identity := cp.ResolvedIdentity{Username: "checker", AuthMethod: cp.AuthMethodX509}
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			raw, e := io.ReadAll(io.LimitReader(r.Body, 1024))
			req := new(pb.OpenHealthStreamRequest)
			if e != nil || proto.Unmarshal(raw, req) != nil {
				http.Error(w, "bad scope", 400)
				return
			}
			resp, e := b.OpenHealthStream(r.Context(), identity, req)
			if e != nil {
				http.Error(w, e.Error(), 409)
				return
			}
			raw, e = proto.Marshal(resp)
			if e != nil {
				http.Error(w, e.Error(), 500)
				return
			}
			_, _ = w.Write(raw)
		}))
		defer server.Close()
		ctx := t.Context()
		port := uint32(target.Key.Port())
		// Equal across streams, distinct within each pair to detect swapped fields.
		witnessCompletedMS := uint64(checkerBootTimeNS(t) / int64(time.Millisecond))
		require.Positive(t, witnessCompletedMS)
		witnessStartedMS := witnessCompletedMS - 1
		require.Positive(t, witnessStartedMS)
		witnessProbeID := []byte("restart-witness")
		template, err := proto.Marshal(&pb.SubmitHealthViewRequest{
			Context: &pb.HealthContext{
				AssignmentId: scope.AssignmentId, ActivationId: scope.ActivationId,
				ConfigRevision: []byte("local-r1"), Seq: 1,
			},
			Checks: []*pb.CheckerEvidence{{
				Vs: &pb.ObjectRef{Name: "v", Incarnation: binary.BigEndian.AppendUint64(nil, target.VS)},
				Real: &pb.RealRef{
					Key:         &pb.RealKey{DestinationAddress: target.Key.Addr().AsSlice(), Port: &port},
					Incarnation: binary.BigEndian.AppendUint64(nil, target.Incarnation),
				},
				CheckerId:        []byte("test-checker"),
				ProbeId:          witnessProbeID,
				ProbeStartedMs:   witnessStartedMS,
				ProbeCompletedMs: witnessCompletedMS,
				Success:          proto.Bool(true),
			}},
		})
		require.NoError(t, err)
		domain := readCheckerClockDomain(t)
		var stopChecker func()
		defer func() {
			if stopChecker != nil {
				stopChecker()
			}
		}()
		startChecker := func() (checkerProcessResult, func()) {
			childContext, cancel := context.WithTimeout(ctx, 10*time.Second)
			t.Cleanup(cancel)
			command := exec.CommandContext(childContext, os.Args[0], "-test.run=^Test_CheckerRestartOpenHealthStream$")
			command.Env = append(command.Environ(), "L3B_TEST_OPEN_URL="+server.URL)
			command.Stderr = os.Stderr
			input, err := command.StdinPipe()
			require.NoError(t, err)
			output, err := command.StdoutPipe()
			require.NoError(t, err)
			before := checkerBootTimeNS(t)
			require.NoError(t, command.Start())
			wait := sync.OnceValue(command.Wait)
			stopChecker = func() {
				cancel()
				_ = input.Close()
				_ = wait()
			}
			encoder := jsontext.NewEncoder(input)
			reader := bufio.NewReader(output)
			readFrame := func(value any) {
				raw, err := reader.ReadSlice('\n')
				require.NoError(t, err, "checker output: %q", raw)
				require.NoError(t, json.Unmarshal(raw, value), "checker output: %q", raw)
			}
			finish := func() {
				require.NoError(t, json.MarshalEncode(encoder, true))
				var released bool
				readFrame(&released)
				require.True(t, released)
				require.NoError(t, input.Close())
				_, err := io.Copy(io.Discard, reader)
				require.NoError(t, err)
				require.NoError(t, wait())
				cancel()
				stopChecker = nil
			}
			require.NoError(t, json.MarshalEncode(encoder, template))
			var result checkerProcessResult
			readFrame(&result)
			require.Equal(t, command.Process.Pid, result.PID)
			require.Equal(t, domain, result.Domain)
			require.Equal(t, uint32(2000), result.LeaseMS)
			require.LessOrEqual(t, before, result.StartedNS)
			require.LessOrEqual(t, result.StartedNS, result.FinishedNS)
			require.LessOrEqual(t, result.FinishedNS, checkerBootTimeNS(t))
			return result, finish
		}
		decodeView := func(wire []byte, startedMS, completedMS uint64) *pb.SubmitHealthViewRequest {
			t.Helper()
			view := new(pb.SubmitHealthViewRequest)
			require.NoError(t, proto.Unmarshal(wire, view))
			require.NoError(t, view.Validate())
			require.Len(t, view.Context.StreamId, 32)
			require.Len(t, view.Checks, 1)
			require.Equal(t, startedMS, view.Checks[0].GetProbeStartedMs(), "probe start")
			require.Equal(t, completedMS, view.Checks[0].GetProbeCompletedMs(), "probe completion")
			return view
		}
		decodeMeasuredView := func(result checkerProcessResult) *pb.SubmitHealthViewRequest {
			t.Helper()
			view := decodeView(
				result.Wire,
				uint64(result.StartedNS/int64(time.Millisecond)),
				uint64(result.FinishedNS/int64(time.Millisecond)),
			)
			require.Equal(t, binary.BigEndian.AppendUint64(nil, uint64(result.StartedNS)), view.Checks[0].GetProbeId())
			return view
		}
		beforeOpen := checkerBootTimeNS(t)
		oldResult, finishOld := startChecker()
		old := decodeMeasuredView(oldResult)
		oldStream := old.Context.StreamId
		finishOld()
		seq, err := b.ReadHealthStream(ctx, identity, scope, oldStream)
		require.NoError(t, err)
		require.Zero(t, seq)
		newResult, finishNew := startChecker()
		full := decodeMeasuredView(newResult)
		current := full.Context.StreamId
		require.NotEqual(t, oldResult.PID, newResult.PID)
		require.NotEqual(t, oldStream, current)
		oldWitness := decodeView(oldResult.Witness, witnessStartedMS, witnessCompletedMS)
		currentWitness := decodeView(newResult.Witness, witnessStartedMS, witnessCompletedMS)
		require.Equal(t, oldStream, oldWitness.Context.StreamId)
		require.Equal(t, current, currentWitness.Context.StreamId)
		require.Equal(t, witnessProbeID, oldWitness.Checks[0].GetProbeId())
		comparableOldWitness := proto.Clone(oldWitness).(*pb.SubmitHealthViewRequest)
		comparableOldWitness.Context.StreamId = currentWitness.Context.StreamId
		require.True(t, proto.Equal(comparableOldWitness, currentWitness))
		seq, err = b.ReadHealthStream(ctx, identity, scope, current)
		require.NoError(t, err)
		require.Zero(t, seq)
		snapshot := func() []byte {
			info, e := file.Stat()
			require.NoError(t, e)
			buf := make([]byte, info.Size())
			_, e = file.ReadAt(buf, 0)
			require.NoError(t, e)
			return buf
		}
		before := snapshot()
		rejectStale := func(view *pb.SubmitHealthViewRequest, wire []byte) int64 {
			t.Helper()
			response, err := b.SubmitHealthView(ctx, identity, view)
			afterSubmit := checkerBootTimeNS(t)
			require.Nil(t, response)
			require.Equal(t, codes.Aborted, status.Code(err))
			after, err := proto.Marshal(view)
			require.NoError(t, err)
			require.Equal(t, wire, after)
			require.Equal(t, before, snapshot())
			return afterSubmit
		}
		rejectStale(old, oldResult.Wire)
		afterSubmit := rejectStale(oldWitness, oldResult.Witness)
		oldAge := time.Duration(afterSubmit - oldResult.StartedNS)
		t.Logf("BOOTTIME CP pid=%d checker pids=%d/%d old_age=%s lease_elapsed_upper=%s at submit return",
			os.Getpid(), oldResult.PID, newResult.PID, oldAge, time.Duration(afterSubmit-beforeOpen),
		)
		// The lower bound is taken before Open and uses CP's millisecond truncation.
		require.Less(t, afterSubmit/int64(time.Millisecond), beforeOpen/int64(time.Millisecond)+int64(oldResult.LeaseMS))
		require.Less(t, oldAge, 4*time.Second)
		partial := proto.Clone(full).(*pb.SubmitHealthViewRequest)
		partial.Checks = nil
		response, err := b.SubmitHealthView(ctx, identity, partial)
		require.Nil(t, response)
		require.Equal(t, codes.FailedPrecondition, status.Code(err))
		require.Equal(t, before, snapshot())
		response, err = b.SubmitHealthView(ctx, identity, full)
		require.Nil(t, response)
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Equal(t, before, snapshot())
		response, err = b.SubmitHealthView(ctx, identity, currentWitness)
		require.Nil(t, response)
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Equal(t, before, snapshot())
		_, err = b.ReadHealthStream(ctx, identity, scope, oldStream)
		require.Equal(t, codes.Aborted, status.Code(err))
		seq, err = b.ReadHealthStream(ctx, identity, scope, current)
		require.NoError(t, err)
		require.Zero(t, seq)
		finishNew()
		t.Logf("equal-time restart witness: both streams carry start_ms=%d completed_ms=%d, old=Aborted current=Unavailable seq=%d",
			witnessStartedMS, witnessCompletedMS, seq,
		)
		callbackCompleted = true
	})
	require.True(t, callbackCompleted)
}
