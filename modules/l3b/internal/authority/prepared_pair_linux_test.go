package authority

import (
	"os"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func Test_PreparedPairKeepsEmptyRoot(t *testing.T) {
	testPreparedFront(t, 16, 32, 2048)
}

func Test_StandardSessionFrontKeepsEmptyRoot(t *testing.T) {
	testPreparedFront(t, 65536, 131072, 8<<20)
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
	r, err := p.ReservePair(0, 1, owner)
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
