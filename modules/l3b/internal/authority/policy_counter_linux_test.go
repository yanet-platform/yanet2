package authority_test

import (
	"encoding/binary"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/protobuf/types/known/emptypb"

	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils"
)

const (
	policyCounterHeader  = 88
	policyCounterBinding = 160
	policyCounterOffset  = policyCounterHeader + 2*policyCounterBinding
	policyCounterExtent  = policyCounterOffset + 2*5*8
)

func Test_PrivatePolicyCounterExhaustion(t *testing.T) { testCounterRows(t, 256, policyCounterHeader) }

// Test_PrivatePolicyCount verifies that a prepared VS keeps tagged hits and
// misses separate on each worker, without running actions after a terminal.
func Test_PrivatePolicyCount(t *testing.T) { testCounterRows(t, 1<<20, policyCounterExtent) }

// Test_CurrentPolicy_ProtectedParent verifies that an old VS cannot freeze its
// parent's policy and refused reads leave every borrowed guard intact.
func Test_CurrentPolicy_ProtectedParent(t *testing.T) {
	for idx, name := range []string{
		"current parent replaces policy while old VS remains held",
		"aliased destination guards",
		"destination aliases source guard",
		"occupied destination guard",
		"stale policy allocation identity",
		"incoherent compiled program",
		"explicit absent policy",
		"zero binding with compiled program",
		"incomplete Service descriptor",
		"stale parent incarnation",
	} {
		t.Run(name, func(t *testing.T) {
			require.Zero(t, testutils.CurrentPolicyFailure(uint32(idx)), "native reader checkpoint")
		})
	}
}

func testCounterRows(t *testing.T, policyExtent, counterExtent uint64) {
	t.Helper()
	blocks := []uint64{128, policyExtent, 304, 304, 80, 176, 2048, 512, 304, 176, counterExtent, 128, 256, 256}
	profile, err := authority.NewInstanceProfile(19, 2, 4, 14, blocks)
	require.NoError(t, err)
	const marker = "--counter-rows"
	if os.Args[len(os.Args)-1] != marker {
		o, err := authority.NewInstanceOwner(profile)
		require.NoError(t, err)
		defer o.Close()
		dp, err := o.StartParticipant(1, "/bin/sleep", []string{"sleep", "60"}, [3]*os.File{})
		if dp != nil {
			defer func() { _ = dp.Kill(); _, _ = dp.Wait() }()
		}
		require.NoError(t, err)
		exe, err := os.Executable()
		require.NoError(t, err)
		cp, err := o.StartParticipant(0, exe, []string{exe, "-test.run=^" + t.Name() + "$", "--", marker}, [3]*os.File{nil, os.Stdout, os.Stderr})
		if cp != nil && err != nil {
			_ = cp.Kill()
			_, _ = cp.Wait()
		}
		require.NoError(t, err)
		timer := time.AfterFunc(30*time.Second, func() { _ = cp.Kill() })
		defer timer.Stop()
		exit, err := cp.Wait()
		require.NoError(t, err)
		require.True(t, exit.Success())
		return
	}
	file, err := authority.ReceiveBacking(3)
	require.NoError(t, err)
	defer file.Close()
	cp, err := authority.ParticipantIncarnation()
	require.NoError(t, err)
	require.Equal(t, uint64(2), cp)
	ready, desc, ok := testutils.PrepareCounterRoster(file, policyExtent, counterExtent)
	require.True(t, ok)
	p, err := authority.AttachParticipant(file, profile)
	require.NoError(t, err)
	defer p.Close()
	_, err = p.PublishInitialCatalogue(0, 1, cp)
	require.Error(t, err)
	var word [8]byte
	binary.NativeEndian.PutUint64(word[:], 2)
	_, err = file.WriteAt(word[:], ready)
	require.NoError(t, err)
	root, err := p.PublishInitialCatalogue(0, 1, cp)
	require.NoError(t, err)
	binding := &pb.PolicyBinding{Source: []byte("s"), Key: []byte("k"), Revision: []byte("r"), Policy: &pb.PolicyBinding_DenyAll{DenyAll: &emptypb.Empty{}}}
	tags := [2]string{"z-first", "a-second"}
	if counterExtent == policyCounterExtent {
		count := &aclpb.Action{Kind: aclpb.ActionKind_ACTION_KIND_COUNT}
		destination := []*commonpb.IPv4Network{{Addr: &commonpb.IPv4Address{}, Mask: &commonpb.IPv4Address{}}}
		rules := make([]*aclpb.Rule, len(tags))
		for idx, tag := range tags {
			rules[idx] = &aclpb.Rule{
				Counter: tag,
				Sources4: []*commonpb.IPv4Network{{
					Addr: &commonpb.IPv4Address{Addr: 0xc0000201 + uint32(idx)},
					Mask: &commonpb.IPv4Address{Addr: 0xffffffff},
				}},
				Destinations4: destination,
				Actions:       []*aclpb.Action{count, {}},
			}
		}
		rules[0].Actions = []*aclpb.Action{count, count, {}, count}
		binding.Policy = &pb.PolicyBinding_Rules{Rules: &pb.NativeRules{Rules: rules}}
	}
	r, err := p.ReservePolicy(0, 1, cp, binding)
	require.NoError(t, err)
	front, err := p.PrepareInitialFront(0, 1, cp, r, root, "s", "v", 16, 32)
	if counterExtent == policyCounterHeader {
		require.Error(t, err)
		seen, err := p.ReadCatalogue(0, 1, cp, &root)
		require.NoError(t, err)
		require.Equal(t, root, seen)
		return
	}
	require.NoError(t, err)
	for idx, tag := range tags {
		name := make([]byte, len(tag)+1)
		_, err := file.ReadAt(name, desc+policyCounterHeader+int64(idx)*policyCounterBinding)
		require.NoError(t, err)
		require.Equal(t, tag+"\x00", string(name))
	}
	for _, packet := range []struct {
		worker, length uint64
		source         byte
		allowed        bool
	}{
		{5, 64, 1, true}, {5, 80, 2, true}, {5, 96, 3, false},
		{7, 100, 1, true}, {7, 120, 2, true}, {7, 140, 3, false},
		{6, 999, 1, false},
	} {
		source := [16]byte{192, 0, 2, packet.source}
		allow, err := p.ApplyPreparedPolicy(0, 1, cp, front, packet.worker, packet.length, 4, source, [16]byte{})
		if packet.worker == 6 {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
		}
		require.Equal(t, packet.allowed, allow, "worker %d, source %d", packet.worker, packet.source)
	}
	var rows [2 * 5 * 8]byte
	_, err = file.ReadAt(rows[:], desc+policyCounterOffset)
	require.NoError(t, err)
	for idx, want := range [...]uint64{1, 2, 128, 1, 80, 1, 2, 200, 1, 120} {
		require.Equal(t, want, binary.NativeEndian.Uint64(rows[8*idx:]), "counter word %d", idx)
	}
}
