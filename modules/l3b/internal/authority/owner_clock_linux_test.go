package authority

import (
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"golang.org/x/sys/unix"
)

// This opt-in integration test runs the independently built producer binary, not a replacement child.
func Test_OwnerObservesProducerClock(t *testing.T) {
	child := os.Getenv("L3B_TEST_CLOCK_CHILD")
	if child == "" {
		t.Skip("requires frozen producer-clock child executable")
	}
	require.True(t, filepath.IsAbs(child))
	WithAcceptedHealthForTest(t, func(file *os.File, blocks []uint64, config uint64, scope *pb.OpenHealthStreamRequest, expected ProbeTarget) {
		profile, e := NewInstanceProfile(19, 2, 4, 14, blocks)
		require.NoError(t, e)
		p, e := AttachParticipant(file, profile)
		require.NoError(t, e)
		defer p.Close()
		initial, e := localAttempt(p, expected.Key, scope)
		require.NoError(t, e)
		require.NoError(t, checkLocalResult(p, config, initial))
		require.Equal(t, expected, initial.real)
		key := initial.real.Key
		stream, e := p.OpenHealthStream(1, 2, config, "checker", scope)
		require.NoError(t, e)
		target, e := p.ReadProbeTarget(1, 2, key)
		require.NoError(t, e)
		runtime.LockOSThread()
		defer runtime.UnlockOSThread()
		domain, e := sampleDomain()
		require.NoError(t, e)
		var ns unix.Stat_t
		require.NoError(t, unix.Stat("/proc/thread-self/ns/time", &ns))
		var before, after unix.Timespec
		out := filepath.Join(t.TempDir(), "sample.json")
		cmd := exec.CommandContext(t.Context(), child, "-test.run=^Test_ProducerClockAcrossRestart$", "--", "producer-clock-child", key.String(), out)
		require.NoError(t, unix.ClockGettime(unix.CLOCK_BOOTTIME, &before))
		log, e := cmd.CombinedOutput()
		require.NoError(t, e, "%s", log)
		require.NoError(t, unix.ClockGettime(unix.CLOCK_BOOTTIME, &after))
		end, e := sampleDomain()
		require.NoError(t, e)
		require.True(t, os.SameFile(domain.ns, end.ns))
		require.Equal(t, domain.boot, end.boot)
		var s struct {
			PID    int
			Domain struct {
				BootID        string
				Device, Inode uint64
			}
			StartedNS, CompletedNS int64
		}
		raw, e := os.ReadFile(out)
		require.NoError(t, e)
		require.NoError(t, json.Unmarshal(raw, &s))
		require.Equal(t, cmd.Process.Pid, s.PID)
		require.Equal(t, strings.TrimSpace(domain.boot), s.Domain.BootID)
		require.Equal(t, uint64(ns.Dev), s.Domain.Device)
		require.Equal(t, uint64(ns.Ino), s.Domain.Inode)
		require.LessOrEqual(t, before.Nano(), s.StartedNS)
		require.LessOrEqual(t, s.StartedNS, s.CompletedNS)
		require.LessOrEqual(t, s.CompletedNS, after.Nano())
		require.Less(t, (after.Nano()+999999)/1000000-s.StartedNS/1000000+2, int64(4000))
		current, e := p.ReadProbeTarget(1, 2, key)
		require.NoError(t, e)
		require.Equal(t, target, current)
		seq, e := p.ReadHealthStream(1, 2, config, "checker", scope, stream.StreamId)
		require.NoError(t, e)
		require.Zero(t, seq)
		t.Logf("owner pid=%d child pid=%d BOOTTIME bracket [%d,%d] attempt [%d,%d] real=%d seq=%d", os.Getpid(), s.PID, before.Nano(), after.Nano(), s.StartedNS, s.CompletedNS, target.Incarnation, seq)
	})
}
