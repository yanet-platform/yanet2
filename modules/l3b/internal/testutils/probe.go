package testutils

import (
	"net"
	"net/netip"
	"os"
	"runtime"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sys/unix"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
)

// ProbeDomain pins the BOOTTIME/time-namespace identity around a probe.
type ProbeDomain struct {
	Boot string
	Ns   os.FileInfo
}

// SampleDomain reads the current BOOTTIME domain and time-namespace identity.
func SampleDomain() (ProbeDomain, error) {
	boot, e := os.ReadFile("/proc/sys/kernel/random/boot_id")
	if e != nil || len(boot) != 37 {
		return ProbeDomain{}, status.Error(codes.Unavailable, "no boot identity")
	}
	ns, e := os.Stat("/proc/thread-self/ns/time")
	if e != nil {
		return ProbeDomain{}, status.Error(codes.Unavailable, "no time namespace")
	}
	return ProbeDomain{string(boot), ns}, nil
}

// LocalResult carries one local probe attempt's outcome.
type LocalResult struct {
	Real                   authority.ProbeTarget
	Assignment, Activation string
	Domain                 ProbeDomain
	Start, End             unix.Timespec
}

// LocalAttempt performs one bounded local probe against key in scope.
func LocalAttempt(p *authority.InstanceParticipant, key netip.AddrPort, scope *pb.OpenHealthStreamRequest) (r LocalResult, err error) {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	r.Real, err = p.ReadProbeTarget(1, 2, key)
	if err != nil {
		return
	}
	r.Assignment, r.Activation = string(scope.AssignmentId), string(scope.ActivationId)
	r.Domain, err = SampleDomain()
	if err != nil {
		return
	}
	if unix.ClockGettime(unix.CLOCK_BOOTTIME, &r.Start) != nil {
		return r, status.Error(codes.Unavailable, "no probe start")
	}
	conn, e := net.DialTimeout("tcp4", r.Real.Key.String(), 500*time.Millisecond)
	if e != nil {
		return r, e
	}
	defer conn.Close()
	if unix.ClockGettime(unix.CLOCK_BOOTTIME, &r.End) != nil {
		return r, status.Error(codes.Unavailable, "no probe completion")
	}
	return
}

// CheckLocalResult rechecks assignment, real, domain and probe-age invariants.
func CheckLocalResult(p *authority.InstanceParticipant, id uint64, r LocalResult) error {
	runtime.LockOSThread()
	defer runtime.UnlockOSThread()
	d, e := SampleDomain()
	var now unix.Timespec
	if e != nil || r.Domain.Ns == nil || r.Domain.Boot != d.Boot || !os.SameFile(d.Ns, r.Domain.Ns) || unix.ClockGettime(unix.CLOCK_BOOTTIME, &now) != nil {
		return status.Error(codes.Unavailable, "unproved BOOTTIME domain")
	}
	scope := &pb.OpenHealthStreamRequest{
		AssignmentId: []byte(r.Assignment),
		ActivationId: []byte(r.Activation),
	}
	if err := p.CheckHealthAssignment(1, 2, id, "checker", scope); err != nil {
		return err
	}
	target, e := p.ReadProbeTarget(1, 2, r.Real.Key)
	if status.Code(e) == codes.NotFound {
		return status.Error(codes.Aborted, "obsolete real")
	}
	if e != nil {
		return e
	}
	if target != r.Real {
		return status.Error(codes.Aborted, "obsolete real")
	}
	if r.Start.Nano() > r.End.Nano() || r.End.Nano() > now.Nano() || now.Nano()-r.Start.Nano() >= int64(4*time.Second) {
		return status.Error(codes.Unavailable, "unproved probe age")
	}
	return nil
}

// requireNoError keeps testify imported; not used in product paths.
var _ = require.NoError
