package authority

import (
	commonpb "github.com/yanet-platform/yanet2/common/commonpb/v1"
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"google.golang.org/protobuf/types/known/emptypb"
)

func Test_PreparedPairKeepsEmptyRoot(t *testing.T) {
	testPreparedFront(t, 16, 32, 2048)
}

func Test_NativePolicyArena(t *testing.T) {
	for idx, extent := range []uint64{2048, 1 << 20, 1 << 20} {
		profile, err := NewInstanceProfile(19, 1, 3, 2, []uint64{128, extent})
		require.NoError(t, err)
		o, err := NewInstanceOwner(profile)
		require.NoError(t, err)
		defer o.Close()
		o.state.native.view.slots.incarnation = 1
		o.state.native.view.authority.identity_high_water = 1
		p, err := AttachParticipant(o.state.file, profile)
		require.NoError(t, err)
		defer p.Close()
		root, err := p.PublishInitialCatalogue(0, 1, 1)
		require.NoError(t, err)
		rules := []*aclpb.Rule{{Counter: "a", Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_DENY}}}, {Counter: "b", Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}}
		binding := &pb.PolicyBinding{Source: []byte("s"), Key: []byte("k"), Revision: []byte("v"), Policy: &pb.PolicyBinding_Rules{Rules: &pb.NativeRules{Rules: rules}}}
		if idx == 2 {
			rules[0], rules[1] = rules[1], rules[0]
		}
		r, err := p.ReservePolicy(0, 1, 1, binding)
		if idx == 0 {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
			require.Equal(t, uint8(rules[0].Actions[0].Kind), r.firstDecision)
			require.NoError(t, p.CheckPolicy(0, 1, 1, binding, r))
			rules[0], rules[1] = rules[1], rules[0]
			require.Error(t, p.CheckPolicy(0, 1, 1, binding, r))
		}
		seen, err := p.ReadCatalogue(0, 1, 1, &root)
		require.NoError(t, err)
		require.Equal(t, root, seen)
	}
}

func Test_StandardSessionFrontKeepsEmptyRoot(t *testing.T) {
	testPreparedFront(t, 65536, 131072, 8<<20)
}

func Test_AddressPolicyArena(t *testing.T) {
	for idx, extent := range []uint64{4096, 32 << 20, 32 << 20} {
		profile, err := NewInstanceProfile(19, 1, 3, 2, []uint64{128, extent})
		require.NoError(t, err)
		o, err := NewInstanceOwner(profile)
		require.NoError(t, err)
		defer o.Close()
		o.state.native.view.slots.incarnation = 1
		o.state.native.view.authority.identity_high_water = 1
		p, err := AttachParticipant(o.state.file, profile)
		require.NoError(t, err)
		defer p.Close()
		root, err := p.PublishInitialCatalogue(0, 1, 1)
		require.NoError(t, err)
		n4 := []*commonpb.IPv4Network{{Addr: &commonpb.IPv4Address{Addr: 0xc0000200}, Mask: &commonpb.IPv4Address{Addr: 0xffffff00}}}
		n6 := []*commonpb.IPv6Network{{Addr: &commonpb.IPv6Address{Hi: 0x20010000ee000000, Lo: 0xab00000000000000}, Mask: &commonpb.IPv6Address{Hi: 0xffffffffffffffff, Lo: 0xff00000000000000}}}
		rules := []*aclpb.Rule{{Counter: "addr", Sources4: n4, Destinations4: n4, Sources6: n6, Destinations6: n6, Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_PASS}}}, {Counter: "fallback", Actions: []*aclpb.Action{{Kind: aclpb.ActionKind_ACTION_KIND_DENY}}}}
		if idx == 2 {
			rules[0], rules[1] = rules[1], rules[0]
		}
		binding := &pb.PolicyBinding{Source: []byte("s"), Key: []byte("k"), Revision: []byte("v"), Policy: &pb.PolicyBinding_Rules{Rules: &pb.NativeRules{Rules: rules}}}
		var q [5][34]byte
		q[0][0] = 4
		copy(q[0][1:], []byte{192, 0, 2, 1})
		copy(q[0][17:], []byte{192, 0, 2, 2})
		q[1] = q[0]
		q[1][19] = 3
		q[2][0] = 6
		for _, j := range []int{1, 17} {
			q[2][j] = 0x20
			q[2][j+1] = 1
			q[2][j+4] = 0xee
			q[2][j+8] = 0xab
			q[2][j+15] = 3
		}
		q[3] = q[2]
		q[3][9]++
		q[4] = q[2]
		q[4][17]++
		for j := range q {
			q[j][33] = 255
		}
		_, err = p.policyReservation(0, 1, 1, binding, nil, q[:]...)
		if idx == 0 {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
			for j := range q {
				want := byte(1)
				if idx == 1 && (j == 0 || j == 2) {
					want = 0
				}
				require.Equal(t, want, q[j][33], "probe %d", j)
			}
		}
		seen, err := p.ReadCatalogue(0, 1, 1, &root)
		require.NoError(t, err)
		require.Equal(t, root, seen)
	}
}

func testPreparedFront(t *testing.T, slots, ceiling uint32, extent uint64) {
	t.Helper()
	const marker = "prepared-pair-child"
	profile, err := NewInstanceProfile(19, 1, 3, 7, []uint64{64, 64, 304, 304, 56, 56, extent})
	require.NoError(t, err)
	if os.Args[len(os.Args)-1] != marker {
		owner, err := NewInstanceOwner(profile)
		require.NoError(t, err)
		defer owner.Close()
		exe, err := os.Executable()
		require.NoError(t, err)
		proc, err := owner.StartParticipant(0, exe, []string{exe, "-test.run=^" + t.Name() + "$", "--", marker}, [3]*os.File{nil, os.Stdout, os.Stderr})
		if err != nil && proc != nil {
			_ = proc.Kill()
			_, _ = proc.Wait()
		}
		require.NoError(t, err)
		watchdog := time.AfterFunc(30*time.Second, func() { _ = proc.Kill() })
		defer watchdog.Stop()
		exit, err := proc.Wait()
		require.NoError(t, err)
		require.True(t, exit.Success())
		require.True(t, owner.FinishClose(1))
		return
	}
	file, err := ReceiveBacking(3)
	require.NoError(t, err)
	defer file.Close()
	owner, err := ParticipantIncarnation()
	require.NoError(t, err)
	p, err := AttachParticipant(file, profile)
	require.NoError(t, err)
	defer p.Close()
	foreign, err := AttachParticipant(file, profile)
	require.NoError(t, err)
	defer foreign.Close()
	root, err := p.PublishInitialCatalogue(0, 1, owner)
	require.NoError(t, err)
	r, err := p.ReservePolicy(0, 1, owner, &pb.PolicyBinding{Source: []byte("s"), Key: []byte("k"), Revision: []byte("r"), Policy: &pb.PolicyBinding_DenyAll{DenyAll: &emptypb.Empty{}}})
	require.NoError(t, err)
	stale := root
	stale.Identity++
	_, err = p.PreparePair(0, 1, owner, r, stale, "svc", "vs")
	require.Error(t, err)
	pair, err := p.PreparePair(0, 1, owner, r, root, "svc", "vs")
	require.NoError(t, err)
	require.NoError(t, p.CheckPair(0, 1, owner, pair))
	require.Error(t, foreign.CheckPair(0, 1, owner, pair))
	for idx := range pair.refs {
		bad := pair
		bad.refs[idx].identity++
		require.Error(t, p.CheckPair(0, 1, owner, bad))
		bad.refs[idx].location = 0
		require.Error(t, p.CheckPair(0, 1, owner, bad))
	}
	require.NoError(t, p.CheckPair(0, 1, owner, pair))
	seen, err := p.ReadCatalogue(0, 1, owner, &root)
	require.NoError(t, err)
	require.Equal(t, root, seen)
	_, err = p.ReserveSessionFront(0, 1, owner, pair, ceiling, ceiling)
	require.Error(t, err)
	f, err := p.ReserveSessionFront(0, 1, owner, pair, slots, ceiling)
	require.NoError(t, err)
	require.NoError(t, p.CheckSessionFront(0, 1, owner, f))
	require.Error(t, foreign.CheckSessionFront(0, 1, owner, f))
	linked := f
	linked.standalone = false
	require.Error(t, p.CheckSessionFront(0, 1, owner, linked))
	staleFront := f
	staleFront.ref.identity++
	require.Error(t, p.CheckSessionFront(0, 1, owner, staleFront))
	staleFront.ref.location = 0
	require.Error(t, p.CheckSessionFront(0, 1, owner, staleFront))
	_, err = p.ReserveSessionFront(0, 1, owner, pair, slots, ceiling)
	require.Error(t, err)
	require.NoError(t, p.CheckSessionFront(0, 1, owner, f))
	seen, err = p.ReadCatalogue(0, 1, owner, &root)
	require.NoError(t, err)
	require.Equal(t, root, seen)
	require.Zero(t, seen.Count)
}
