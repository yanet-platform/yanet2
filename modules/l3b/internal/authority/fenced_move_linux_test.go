package authority

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"net/netip"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"google.golang.org/protobuf/types/known/emptypb"
)

func Test_FencedMoveKill(t *testing.T) {
	blockBytes := []uint64{128, 256, 304, 304, 80, 56, 2048, 512}
	profile, err := NewInstanceProfile(19, 2, 4, uint32(len(blockBytes)), blockBytes)
	require.NoError(t, err)
	key, vip := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	write := func(file *os.File, off int64, values ...uint64) {
		b := make([]byte, len(values)*8)
		for idx, n := range values {
			binary.NativeEndian.PutUint64(b[idx*8:], n)
		}
		_, err := file.WriteAt(b, off)
		require.NoError(t, err)
	}
	read := func(file *os.File, off int64) uint64 {
		var b [8]byte
		_, err := file.ReadAt(b[:], off)
		require.NoError(t, err)
		return binary.NativeEndian.Uint64(b[:])
	}
	const marker = "--move-child"
	if len(os.Args) > 2 && os.Args[len(os.Args)-2] == marker {
		cut := os.Args[len(os.Args)-1]
		file, err := ReceiveBacking(3)
		require.NoError(t, err)
		p, err := AttachParticipant(file, profile)
		require.NoError(t, err)
		dp, err := ParticipantIncarnation()
		require.NoError(t, err)
		require.Equal(t, uint64(2), dp)
		// Test setup supplies the sealed roster and private record, not exit proof.
		p.state.view.authority.identity_high_water = 6
		offset := int64(profile.blocks[7].offset)
		token := int64(profile.native.claim_table) + int64(len(blockBytes))*32
		write(file, token, uint64(offset), 3, dp, 4)
		write(file, int64(profile.native.block_table)+7*24+16, uint64(token))
		write(file, offset, 3, dp, 1, 1, 0x524f535445520002, 5, 6)
		root, err := p.PublishInitialCatalogue(0, 1, 1)
		require.NoError(t, err)
		r, err := p.ReservePolicy(0, 1, 1, &pb.PolicyBinding{Source: []byte("s"), Key: []byte("k"), Revision: []byte("r"), Policy: &pb.PolicyBinding_DenyAll{DenyAll: &emptypb.Empty{}}})
		require.NoError(t, err)
		pair, err := p.PreparePair(0, 1, 1, r, root, "s", "v")
		require.NoError(t, err)
		f, err := p.ReserveSessionFront(0, 1, 1, pair, 16, 32)
		require.NoError(t, err)
		require.NoError(t, p.Enter(1, 1, dp))
		if cut == "idle" {
			fmt.Println("stopped at cut")
			for {
				time.Sleep(time.Hour)
			}
		}
		serial, ok := p.BeginStripe(f, 1, 5, 6, key, vip, 6, nil)
		require.True(t, ok)
		cell := int64(read(file, offset+56))
		src := int64(f.ref.location) + 56
		var k [40]byte
		_, err = file.ReadAt(k[:], cell+40)
		require.NoError(t, err)
		_, err = file.WriteAt(k[:], src)
		require.NoError(t, err)
		write(file, src+64, 71, 1000, 9, 0)
		m := StripeMove{Serial: serial, Version: 9, NewSlot: 1}
		require.True(t, p.TryReadyStripeMove(f, 1, 5, 6, key, vip, 6, nil, m))
		if cut != "ready" && cut != "discover-ready" {
			_, ok = p.AdvanceStripeMove(f, 1, 5, 6, key, vip, 6, nil, m, CommitMove)
			require.True(t, ok)
		}
		// Deterministic instruction-boundary image: SETTLED then first unlock.
		if cut == "cleanup" {
			write(file, cell+24, 4)
			write(file, src+88, 0)
		}
		if cut == "ambiguous" {
			write(file, src+96+80, 11)
		}
		if cut == "discover" || cut == "discover-ready" {
			fmt.Println("stopped at cut")
		} else {
			fmt.Println(f.ref.location, f.ref.identity, f.pair.refs[1].location, f.pair.refs[1].identity, r.claim.operation, serial)
		}
		for {
			time.Sleep(time.Hour)
		}
	}
	for _, cut := range []string{"ready", "committed", "cleanup", "ambiguous", "discover", "discover-ready", "idle"} {
		t.Run(cut, func(t *testing.T) {
			o, err := NewInstanceOwner(profile)
			require.NoError(t, err)
			defer o.Close()
			cp, err := o.StartParticipant(0, "/bin/sleep", []string{"sleep", "60"}, [3]*os.File{})
			require.NoError(t, err)
			defer func() { _ = cp.Kill(); _, _ = cp.Wait() }()
			require.NoError(t, cp.Kill())
			_, err = cp.Wait()
			require.NoError(t, err)
			rd, wr, err := os.Pipe()
			require.NoError(t, err)
			defer rd.Close()
			defer wr.Close()
			exe, err := os.Executable()
			require.NoError(t, err)
			dp, err := o.StartParticipant(1, exe, []string{exe, "-test.run=^Test_FencedMoveKill$", "--", marker, cut}, [3]*os.File{nil, wr, os.Stderr})
			require.NoError(t, err)
			defer func() { _ = dp.Kill(); _, _ = dp.Wait() }()
			require.NoError(t, wr.Close())
			require.NoError(t, rd.SetReadDeadline(time.Now().Add(15*time.Second)))
			line, err := bufio.NewReader(rd).ReadString('\n')
			require.NoError(t, err)
			if cut == "discover" || cut == "discover-ready" || cut == "idle" {
				require.Equal(t, "stopped at cut\n", line)
				require.False(t, o.FinishClose(1))
				_, ok := o.DiscoverMove(1)
				require.Equal(t, MoveUnavailable, ok)
				require.NoError(t, dp.Kill())
				exit, err := dp.Wait()
				require.NoError(t, err)
				require.Equal(t, syscall.SIGKILL, exit.Sys().(syscall.WaitStatus).Signal())
				_, ok = o.DiscoverMove(2)
				require.Equal(t, MoveUnavailable, ok)
				require.True(t, o.FinishFencedClose(1))
				if cut == "idle" {
					snapshot := func() []byte {
						b := make([]byte, int(o.state.bytes))
						_, err := o.state.file.ReadAt(b, 0)
						require.NoError(t, err)
						return b
					}
					check := func(want MoveDiscovery) {
						before := snapshot()
						for idx := 0; idx < 2; idx++ {
							m, state := o.DiscoverMove(1)
							require.Equal(t, want, state)
							require.Zero(t, m)
							require.Equal(t, before, snapshot())
						}
						require.False(t, o.RecoverDiscoveredMove(1))
						require.Equal(t, before, snapshot())
					}
					check(MoveIdle)
					for _, off := range []int64{int64(profile.blocks[6].offset) + 56 + 88, int64(profile.blocks[6].offset) + 56 + 16*96 + 176} {
						write(o.state.file, off, 6)
						check(MoveUnavailable)
						write(o.state.file, off, 0)
					}
					check(MoveIdle)
					return
				}
				m, ok := o.DiscoverMove(1)
				require.Equal(t, MoveFound, ok)
				if cut == "discover" {
					require.Equal(t, uint64(3), m.Phase)
				} else {
					require.Equal(t, uint64(2), m.Phase)
				}
				require.Equal(t, uint64(6), m.Journal)
				require.NotZero(t, m.Serial)
				require.Equal(t, uint64(profile.blocks[6].offset), m.FrontOffset)
				locator := int64(profile.blocks[7].offset) + 56
				loc := read(o.state.file, locator)
				write(o.state.file, locator, loc+1)
				_, ok = o.DiscoverMove(1)
				require.Equal(t, MoveUnavailable, ok)
				require.False(t, o.RecoverDiscoveredMove(1))
				write(o.state.file, locator, loc)
				again, ok := o.DiscoverMove(1)
				require.Equal(t, MoveFound, ok)
				require.Equal(t, m, again)
				for _, off := range []int64{int64(loc) + 32, int64(loc) + 88} {
					v := read(o.state.file, off)
					write(o.state.file, off, v-1)
					snapshot := func() []byte {
						b := make([]byte, int(o.state.bytes))
						_, err := o.state.file.ReadAt(b, 0)
						require.NoError(t, err)
						return b
					}
					before := snapshot()
					require.False(t, o.RecoverDiscoveredMove(1))
					require.Equal(t, before, snapshot())
					write(o.state.file, off, v)
				}
				require.True(t, o.RecoverDiscoveredMove(1))
				require.True(t, o.RecoverDiscoveredMove(1))
				src := int64(m.FrontOffset) + 56
				if cut == "discover" {
					require.Zero(t, read(o.state.file, src+80))
					require.Equal(t, uint64(9), read(o.state.file, src+96+80))
				} else {
					require.Equal(t, uint64(9), read(o.state.file, src+80))
					require.Zero(t, read(o.state.file, src+96+80))
				}
				require.Zero(t, read(o.state.file, locator))
				return
			}
			p, err := AttachParticipant(o.state.file, profile)
			require.NoError(t, err)
			defer p.Close()
			var f SessionFront
			f.pair.reservation.state = p.state
			f.pair.reservation.claim.participant = 1
			m := StripeMove{Version: 9, NewSlot: 1}
			_, err = fmt.Sscan(line, &f.ref.location, &f.ref.identity, &f.pair.refs[1].location, &f.pair.refs[1].identity, &f.pair.reservation.claim.operation, &m.Serial)
			require.NoError(t, err)
			recover := func(j uint64, receipt StripeMove) bool { return o.RecoverMove(f, 1, 5, j, key, vip, 6, nil, receipt) }
			require.False(t, o.FinishClose(1))
			require.False(t, recover(6, m))
			require.NoError(t, dp.Kill())
			exit, err := dp.Wait()
			require.NoError(t, err)
			require.Equal(t, syscall.SIGKILL, exit.Sys().(syscall.WaitStatus).Signal())
			bad := m
			bad.Serial++
			require.False(t, recover(6, bad))
			require.False(t, recover(8, m))
			src := int64(f.ref.location) + 56
			if cut == "ambiguous" {
				require.False(t, recover(6, m))
				require.Equal(t, uint64(6), read(o.state.file, src+88))
				return
			}
			require.True(t, recover(6, m))
			require.True(t, recover(6, m))
			old, next := read(o.state.file, src+80), read(o.state.file, src+96+80)
			if cut == "ready" {
				require.Equal(t, uint64(9), old)
				require.Zero(t, next)
			} else {
				require.Zero(t, old)
				require.Equal(t, uint64(9), next)
			}
			require.Zero(t, read(o.state.file, src+88))
			require.Zero(t, read(o.state.file, src+96+88))
			require.Zero(t, read(o.state.file, int64(profile.blocks[7].offset)+56))
		})
	}
}
