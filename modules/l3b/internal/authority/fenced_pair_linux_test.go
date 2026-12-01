package authority

import (
	"bufio"
	"encoding/binary"
	"fmt"
	"os"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/testutils/sealcut"
	"google.golang.org/protobuf/types/known/emptypb"
)

func Test_FencedPairWriter(t *testing.T) {
	profileFor := func(cut string) *InstanceProfile {
		n := uint64(256)
		if cut == "permits" || strings.HasPrefix(cut, "unsealed-") {
			n = CreateRegistryExtent
		}
		p, e := NewInstanceProfile(19, 2, 4, 14, []uint64{128, 256, 304, 304, 80, 176, 2048, 512, 304, 176, 2048, 128, n, 256})
		require.NoError(t, e)
		return p
	}
	const marker = "--pair-cut"
	if len(os.Args) > 2 && os.Args[len(os.Args)-2] == marker {
		cut := os.Args[len(os.Args)-1]
		profile := profileFor(cut)
		file, err := ReceiveBacking(3)
		require.NoError(t, err)
		p, err := AttachParticipant(file, profile)
		require.NoError(t, err)
		cp, err := ParticipantIncarnation()
		require.NoError(t, err)
		require.Equal(t, uint64(2), cp)
		// Same sealed one-worker test roster as the FD3 move test. Exit proof is solely pidfd-based.
		write := func(off int64, vals ...uint64) {
			b := make([]byte, len(vals)*8)
			for idx, n := range vals {
				binary.NativeEndian.PutUint64(b[idx*8:], n)
			}
			_, err := file.WriteAt(b, off)
			require.NoError(t, err)
		}
		offset := int64(profile.blocks[7].offset)
		token := int64(profile.native.claim_table) + 14*32
		p.state.view.authority.identity_high_water = 6
		write(token, uint64(offset), 3, 1, 4)
		write(int64(profile.native.block_table)+7*24+16, uint64(token))
		write(offset, 3, 1, 1, 1, 0x524f535445520002, 5, 6)
		root, err := p.PublishInitialCatalogue(0, 1, cp)
		require.NoError(t, err)
		binding := &pb.PolicyBinding{Source: []byte("s"), Key: []byte("k"), Revision: []byte("r"), Policy: &pb.PolicyBinding_DenyAll{DenyAll: &emptypb.Empty{}}}
		r, err := p.ReservePolicy(0, 1, cp, binding)
		require.NoError(t, err)
		f, err := p.PrepareInitialFront(0, 1, cp, r, root, "s", "v", 16, 32)
		require.NoError(t, err)
		switch cut {
		case "unsealed-entry":
			sealcut.Arm(11)
		case "unsealed-candidate":
			sealcut.Arm(13)
		}
		entry, err := p.ReserveTuple(0, 1, cp, f, binding)
		require.NoError(t, err)
		var tokens *[64]byte
		if cut == "permits" {
			tokens = new([64]byte)
			for _, k := range []pb.Kind{pb.Kind_KIND_SERVICE, pb.Kind_KIND_VIRTUAL_SERVICE} {
				name := "s"
				if k == pb.Kind_KIND_VIRTUAL_SERVICE {
					name = "v"
				}
				for idx := 0; idx < 3; idx++ {
					grant, e := p.PrepareCreate(1, cp, &pb.PrepareCreateRequest{Kind: k.Enum(), Name: name})
					require.NoError(t, e)
					if idx == 0 {
						if name == "s" {
							copy(tokens[:32], grant.Permit)
						} else {
							copy(tokens[32:], grant.Permit)
						}
					}
				}
			}
			_, e := p.PrepareCreate(1, cp, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: "other"})
			require.NoError(t, e)
		}
		err = p.finishTuplePermits(0, 1, cp, f, binding, entry, true, func() {
			fmt.Println("cut")
			for {
				time.Sleep(time.Hour)
			}
		}, nil, tokens, cut != "before")
		t.Fatalf("writer returned before kill: %v", err)
	}
	for _, cut := range []string{"before", "after", "permits", "unsealed-entry", "unsealed-candidate"} {
		t.Run(cut, func(t *testing.T) {
			profile := profileFor(cut)
			o, err := NewInstanceOwner(profile)
			require.NoError(t, err)
			defer o.Close()
			dp, err := o.StartParticipant(1, "/bin/sleep", []string{"sleep", "60"}, [3]*os.File{})
			require.NoError(t, err)
			defer func() { _ = dp.Kill(); _, _ = dp.Wait() }()
			rd, wr, err := os.Pipe()
			require.NoError(t, err)
			defer rd.Close()
			defer wr.Close()
			exe, err := os.Executable()
			require.NoError(t, err)
			cp, err := o.StartParticipant(0, exe, []string{exe, "-test.run=^Test_FencedPairWriter$", "--", marker, cut}, [3]*os.File{nil, wr, os.Stderr})
			require.NoError(t, err)
			defer func() { _ = cp.Kill(); _, _ = cp.Wait() }()
			_ = wr.Close()
			require.NoError(t, rd.SetReadDeadline(time.Now().Add(15*time.Second)))
			line, err := bufio.NewReader(rd).ReadString('\n')
			require.NoError(t, err)
			require.Equal(t, "cut\n", line)
			require.False(t, o.FinishClose(1))
			require.NoError(t, cp.Kill())
			exit, err := cp.Wait()
			require.NoError(t, err)
			require.Equal(t, syscall.SIGKILL, exit.Sys().(syscall.WaitStatus).Signal())
			require.False(t, o.recoverFencedPair(1, false))
			require.NoError(t, dp.Kill())
			_, err = dp.Wait()
			require.NoError(t, err)
			if strings.HasPrefix(cut, "unsealed-") {
				s := o.state
				require.True(t, o.FinishFencedClose(1))
				snapshot := func() []byte {
					b := make([]byte, int(s.bytes))
					_, e := s.file.ReadAt(b, 0)
					require.NoError(t, e)
					return b
				}
				before := snapshot()
				claim := func(i int) uint64 {
					return binary.NativeEndian.Uint64(before[int(profile.native.block_table)+24*i+16:])
				}
				require.NotZero(t, claim(11))
				for _, i := range []int{12, 13} {
					if cut == "unsealed-entry" {
						require.Zero(t, claim(i))
					} else {
						require.NotZero(t, claim(i))
					}
				}
				require.Zero(t, binary.NativeEndian.Uint64(before[int(profile.blocks[12].offset)+40:]))
				require.Equal(t, uint64(profile.blocks[0].offset), uint64(s.native.view.authority.catalogue.location))
				for idx := 0; idx < 2; idx++ {
					require.False(t, o.recoverFencedPair(1, false))
					require.False(t, o.TakeClosedTuple(1))
					require.False(t, o.settleAcceptedTuple(1, false))
					require.False(t, o.settleOfferedAbort(1))
					require.Equal(t, before, snapshot())
				}
				_, e := AttachParticipant(s.file, profile)
				require.Error(t, e)
				require.NoError(t, o.Close())
				require.False(t, o.recoverFencedPair(1, false))
				return
			}
			if cut == "permits" {
				s := o.state
				require.True(t, o.FinishFencedClose(1))
				require.Equal(t, uint64(profile.blocks[13].offset), uint64(s.native.view.authority.catalogue.location))
				snap := func() []byte {
					b := make([]byte, int(s.bytes))
					_, e := s.file.ReadAt(b, 0)
					require.NoError(t, e)
					return b
				}
				before := snap()
				base := int(profile.blocks[12].offset) + createGrantOffset
				for idx := 0; idx < 7; idx++ {
					require.NotZero(t, binary.NativeEndian.Uint64(before[base+idx*createGrantSize:]))
				}
				intent := &s.native.view.authority.mutation.intent
				id := intent.candidate.identity
				intent.candidate.identity++
				ambiguous := snap()
				for idx := 0; idx < 2; idx++ {
					require.False(t, o.recoverFencedPair(1, false))
					require.Equal(t, ambiguous, snap())
				}
				intent.candidate.identity = id
				require.True(t, o.recoverFencedPair(1, false))
				after := snap()
				want := append([]byte(nil), before[base:base+7*createGrantSize]...)
				for idx := 0; idx < 6; idx++ {
					binary.NativeEndian.PutUint64(want[idx*createGrantSize:], 0)
				}
				require.Equal(t, want, after[base:base+len(want)])
				require.True(t, o.recoverFencedPair(1, false))
				require.Equal(t, after, snap())
				return
			}
			require.True(t, o.recoverFencedPair(1, cut == "after"))
			if cut == "after" {
				s := o.state
				read := func(off int64, n int) []byte {
					b := make([]byte, n)
					_, err := s.file.ReadAt(b, off)
					require.NoError(t, err)
					return b
				}
				word := func(i int, off int64) uint64 {
					return binary.NativeEndian.Uint64(read(int64(profile.blocks[i].offset)+off, 8))
				}
				claims := read(int64(profile.native.block_table), 14*24)
				require.Zero(t, binary.NativeEndian.Uint64(claims[16:]))
				require.NotZero(t, s.native.view.authority.mutation.retired_token)
				require.Equal(t, uint64(0x5253565455500001), word(11, 8))
				require.Equal(t, uint64(s.native.view.authority.mutation.intent.operation), word(12, 32))
				require.Equal(t, uint64(profile.blocks[13].offset), uint64(s.native.view.authority.catalogue.location))
				if os.Args[len(os.Args)-1] == "--owner-death" {
					info, err := s.file.Stat()
					require.NoError(t, err)
					fmt.Printf("retired %d\n", info.Sys().(*syscall.Stat_t).Ino)
					for {
						time.Sleep(time.Hour)
					}
				}
				m := &s.native.view.authority.mutation
				token := m.retired_token
				m.retired_token = 0
				require.False(t, o.recoverFencedPair(1, false))
				require.Equal(t, claims, read(int64(profile.native.block_table), len(claims)))
				require.Equal(t, uint64(0x5253565455500001), word(11, 8))
				m.retired_token = token
				require.True(t, o.recoverFencedPair(1, false))
				require.Equal(t, claims, read(int64(profile.native.block_table), len(claims)))
				require.Equal(t, uint64(0x4143435455500001), word(11, 8))
				require.Zero(t, word(12, 32))
				require.Equal(t, uint64(profile.blocks[13].offset), uint64(s.native.view.authority.catalogue.location))
			} else {
				require.Equal(t, uint64(profile.blocks[0].offset), uint64(o.state.native.view.authority.catalogue.location))
			}
		})
	}
}
