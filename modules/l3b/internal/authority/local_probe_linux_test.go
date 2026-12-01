package authority

import (
	"net"
	"net/netip"
	"os"
	"runtime"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

type probeDomain struct {
	boot string
	ns   os.FileInfo
}

func sampleDomain() (probeDomain, error) {
	boot, e := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if e != nil || len(boot) != 37 {
		return probeDomain{}, status.Error(codes.Unavailable, "no boot identity")
	}
	ns, e := os.Stat("/proc/thread-self/ns/time")
	if e != nil {
		return probeDomain{}, status.Error(codes.Unavailable, "no time namespace")
	}
	return probeDomain{string(boot), ns}, nil
}

type localResult struct {
	real                   ProbeTarget
	assignment, activation string
	domain                 probeDomain
	start, end             unix.Timespec
}

func localAttempt(p *InstanceParticipant, key netip.AddrPort, scope *pb.OpenHealthStreamRequest) (r localResult, err error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	r.real, err = p.ReadProbeTarget(1, 2, key)
	if err != nil {
		return
	}
	r.assignment, r.activation = string(scope.AssignmentId), string(scope.ActivationId)
	r.domain, err = sampleDomain()
	if err != nil {
		return
	}
	if unix.ClockGettime(unix.CLOCK_BOOTTIME, &r.start) != nil {
		return r, status.Error(codes.Unavailable, "no probe start")
	}
	conn, e := net.DialTimeout("tcp4", r.real.Key.String(), 500*time.Millisecond)
	if e != nil {
		return r, e
	}
	defer conn.Close()
	if unix.ClockGettime(unix.CLOCK_BOOTTIME, &r.end) != nil {
		return r, status.Error(codes.Unavailable, "no probe completion")
	}
	return
}
func checkLocalResult(p *InstanceParticipant, id uint64, r localResult) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	d, e := sampleDomain()
	var now unix.Timespec
	if e != nil || r.domain.ns == nil || r.domain.boot != d.boot || !os.SameFile(d.ns, r.domain.ns) || unix.ClockGettime(unix.CLOCK_BOOTTIME, &now) != nil {
		return status.Error(codes.Unavailable, "unproved BOOTTIME domain")
	}
	scope := &pb.OpenHealthStreamRequest{
		AssignmentId: []byte(r.assignment),
		ActivationId: []byte(r.activation),
	}
	if err := p.CheckHealthAssignment(1, 2, id, "checker", scope); err != nil {
		return err
	}
	target, e := p.ReadProbeTarget(1, 2, r.real.Key)
	if status.Code(e) == codes.NotFound {
		return status.Error(codes.Aborted, "obsolete real")
	}
	if e != nil {
		return e
	}
	if target != r.real {
		return status.Error(codes.Aborted, "obsolete real")
	}
	if r.start.Nano() > r.end.Nano() || r.end.Nano() > now.Nano() || now.Nano()-r.start.Nano() >= int64(4*time.Second) {
		return status.Error(codes.Unavailable, "unproved probe age")
	}
	return nil
}
func exerciseCatalogueProbe(t *testing.T, p, reader *InstanceParticipant, id uint64, scope *pb.OpenHealthStreamRequest, key netip.AddrPort) {
	fresh, e := localAttempt(p, key, scope)
	require.NoError(t, e)
	require.NoError(t, checkLocalResult(reader, id, fresh))
	old := fresh
	b, e := net.Listen("tcp4", "127.0.0.1:0")
	require.NoError(t, e)
	defer b.Close()
	bk := b.Addr().(*net.TCPAddr).AddrPort()
	require.NoError(t, p.replaceProbeReal(1, 2, old.real, bk))
	require.NoError(t, p.replaceProbeReal(1, 2, old.real, bk))
	mid, e := localAttempt(reader, bk, scope)
	require.NoError(t, e)
	require.NoError(t, checkLocalResult(p, id, mid))
	_, e = reader.ReadProbeTarget(1, 2, key)
	require.Equal(t, codes.NotFound, status.Code(e))
	require.Equal(t, codes.Aborted, status.Code(checkLocalResult(reader, id, old)))
	require.Equal(t, old.real.VS, mid.real.VS)
	require.NotEqual(t, old.real.Incarnation, mid.real.Incarnation)
	require.NoError(t, checkLocalResult(p, id, mid))
	// An identical repeat of an already published replacement is idempotent:
	// replace_probe_real returns success when the history still carries exactly
	// this predecessor pair and the same successor key.
	require.NoError(t, p.replaceProbeReal(1, 2, old.real, bk))
	stalePredecessor := mid.real
	stalePredecessor.Incarnation++
	require.Equal(t, codes.Aborted, status.Code(p.replaceProbeReal(1, 2, stalePredecessor, bk)))
	require.Equal(t, codes.ResourceExhausted, status.Code(p.replaceProbeReal(1, 2, mid.real, key)))
	next, e := p.AdvanceHealthAssignment(1, 2, id, "checker", scope)
	require.NoError(t, e)
	require.Equal(t, codes.Aborted, status.Code(checkLocalResult(reader, id, mid)))
	fresh, e = localAttempt(p, bk, next)
	require.NoError(t, e)
	require.NoError(t, checkLocalResult(reader, id, fresh))
	fresh.domain = probeDomain{}
	require.Equal(t, codes.Unavailable, status.Code(checkLocalResult(reader, id, fresh)))
}
