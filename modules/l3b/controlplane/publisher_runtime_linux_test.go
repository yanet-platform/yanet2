package l3b_test

import (
	"bytes"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	"github.com/yanet-platform/yanet2/common/go/xcfg"
	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v1"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

// Test_PublisherRuntime_Lifetime passes a real backing through the supervisor
// handoff. Only the child owns the module and its separately mapped v1 storage.
func Test_PublisherRuntime_Lifetime(t *testing.T) {
	const child = "publisher-runtime-child"
	if os.Args[len(os.Args)-1] == child {
		testPublisherAttachment(t)
		return
	}
	profile, err := authority.NewInstanceProfile(9, 2, 2, 3, []uint64{128, 256})
	require.NoError(t, err)
	owner, err := authority.NewInstanceOwner(profile)
	require.NoError(t, err)
	defer owner.Close()
	executable, err := os.Executable()
	require.NoError(t, err)
	output, err := os.CreateTemp(t.TempDir(), "child")
	require.NoError(t, err)
	defer output.Close()
	proc, err := owner.StartParticipant(1, executable, []string{executable, "-test.run=^" + t.Name() + "$", "--", child}, [3]*os.File{nil, output, output})
	if err != nil && proc != nil {
		_ = proc.Kill()
		_, _ = proc.Wait()
	}
	require.NoError(t, err)
	watchdog := time.AfterFunc(30*time.Second, func() { _ = proc.Kill() })
	defer watchdog.Stop()
	exit, err := proc.Wait()
	require.NoError(t, err)
	log, err := os.ReadFile(output.Name())
	require.NoError(t, err)
	require.True(t, exit.Success(), "%s", log)
	require.True(t, owner.FinishClose(1))
}

func testPublisherAttachment(t *testing.T) {
	backing, incarnation, err := l3b.ReceivePublisherBacking()
	require.NoError(t, err)
	cfg := l3b.DefaultConfig()
	cfg.InstanceID = xcfg.NewRequired(uint32(0))
	cfg.MemoryPath = xcfg.MustNonEmptyString(filepath.Join(t.TempDir(), "missing"))
	p := l3b.PublisherProfile{Instance: 9, Participants: 2, Guards: 2, ClaimsPerParticipant: 3, BlockBytes: []uint64{128, 256}}
	wrong := p
	wrong.BlockBytes = []uint64{256, 128}
	guest := p
	guest.BlockBytes, guest.ClaimsPerParticipant = []uint64{64, 64}, 2
	checkMappings := func(want int) {
		t.Helper()
		maps, err := os.ReadFile("/proc/self/maps")
		require.NoError(t, err)
		require.Equal(t, want, bytes.Count(maps, []byte("/memfd:yanet-l3b")))
	}
	for _, tc := range []struct {
		file               *os.File
		profile            l3b.PublisherProfile
		slot               uint32
		epoch, incarnation uint64
		message            string
	}{
		{nil, p, 1, 1, incarnation, "missing"},
		{backing, l3b.PublisherProfile{}, 1, 1, incarnation, "invalid"},
		{backing, guest, 1, 1, incarnation, "bootstrap"},
		{backing, wrong, 1, 1, incarnation, "attachment refused"},
		{backing, p, 0, 1, incarnation, "enrollment refused"},
		{backing, p, 1, 2, incarnation, "enrollment refused"},
		{backing, p, 1, 1, incarnation + 1, "enrollment refused"},
		{backing, p, 1, 1, incarnation, cfg.MemoryPath.Unwrap()},
	} {
		module, err := l3b.NewL3BModuleWithPublisher(cfg, tc.file, tc.profile, tc.slot, tc.epoch, tc.incarnation)
		require.Nil(t, module)
		require.ErrorContains(t, err, tc.message)
		checkMappings(0)
	}
	cfg.MemoryPath = xcfg.MustNonEmptyString(testutils.NewStorage(t))
	module, err := l3b.NewL3BModuleWithPublisher(cfg, backing, p, 1, 1, incarnation)
	require.NoError(t, err)
	require.NoError(t, backing.Close())
	checkMappings(1)
	server := grpc.NewServer()
	module.RegisterService(server)
	require.Len(t, server.GetServiceInfo(), 1)
	require.Contains(t, server.GetServiceInfo(), pb.L3BService_ServiceDesc.ServiceName)
	server.Stop()
	_, err = module.ReadPublisherCatalogue(nil)
	require.ErrorIs(t, err, l3b.ErrCatalogueUnpublished)
	started := make(chan struct{})
	done := make(chan error, 1)
	go func() {
		close(started)
		for {
			_, err := module.ReadPublisherCatalogue(nil)
			if err != l3b.ErrCatalogueUnpublished {
				done <- err
				return
			}
		}
	}()
	<-started
	require.NoError(t, module.Close())
	require.ErrorContains(t, <-done, "unavailable")
	checkMappings(0)
}

// Test_DirectorPublisherLaunch starts the built director via the supervisor ABI.
// A deliberately missing later module stops it after a successful l3b attach.
func Test_DirectorPublisherLaunch(t *testing.T) {
	storage := testutils.NewStorage(t)
	for _, tc := range []struct{ blocks, want string }{
		{"128, 256", "failed to initialize blackhole module"},
		{"256, 128", "l3b instance attachment refused"},
	} {
		t.Run(tc.blocks, func(t *testing.T) {
			profile, err := authority.NewInstanceProfile(9, 2, 2, 3, []uint64{128, 256})
			require.NoError(t, err)
			owner, err := authority.NewInstanceOwner(profile)
			require.NoError(t, err)
			defer owner.Close()
			dir := t.TempDir()
			cfg := filepath.Join(dir, "director.yaml")
			require.NoError(t, os.WriteFile(cfg, []byte(fmt.Sprintf(`memory_path: %q
gateway: {instance_id: 0}
modules:
  l3b:
    instance_id: 0
    memory_path: %q
    memory_requirements: 8MB
    publisher:
      slot: 1
      epoch: 1
      profile: {instance: 9, participants: 2, guards: 2, claims_per_participant: 3, block_bytes: [%s]}
  blackhole: {instance_id: 0, memory_path: %q}
`, storage, storage, tc.blocks, filepath.Join(dir, "missing"))), 0600))
			log, err := os.Create(filepath.Join(dir, "launch.log"))
			require.NoError(t, err)
			defer log.Close()
			binary := "../../../build/controlplane/yanet-controlplane"
			proc, err := owner.StartParticipant(1, binary, []string{binary, "-c", cfg}, [3]*os.File{nil, log, log})
			if err != nil && proc != nil {
				_ = proc.Kill()
				_, _ = proc.Wait()
			}
			require.NoError(t, err)
			watchdog := time.AfterFunc(30*time.Second, func() { _ = proc.Kill() })
			defer watchdog.Stop()
			exit, err := proc.Wait()
			require.NoError(t, err)
			out, err := os.ReadFile(log.Name())
			require.NoError(t, err)
			require.Equal(t, 1, exit.ExitCode(), "%s", out)
			require.Contains(t, string(out), tc.want)
			require.True(t, owner.FinishClose(1))
		})
	}
}
