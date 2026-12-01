package authority

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"github.com/stretchr/testify/require"
	aclpb "github.com/yanet-platform/yanet2/modules/acl/controlplane/aclpb/v1"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"net"
	"net/netip"
	"os"
	"runtime"
	"testing"
	"time"
	"unsafe"
)

// Faults are applied only to this test-owned, quiescent memfd. QEMU exercises
// the real producer; here each damaged field must independently block reuse.
const (
	nativeRuleCounterExtent = 296
	nativeRuleCounterOffset = 248
	nativeSuccessorExtent   = 160
	denyAllCounterExtent    = 104
)

func Test_DualFrontRejectsStaleRoster(t *testing.T) {
	for _, extent := range []uint64{2048, 1856, 2056} {
		t.Run(fmt.Sprint(extent), func(t *testing.T) { testPrivateStripeCapacity(t, extent, denyAllCounterExtent) })
	}
}

func Test_SuccessorDescriptorReserved(t *testing.T) {
	testPrivateStripeCapacity(t, 2048, nativeRuleCounterExtent, nativeSuccessorExtent)
}
func Test_ShortSuccessorDescriptor(t *testing.T) {
	testPrivateStripeCapacity(t, 2048, nativeRuleCounterExtent, nativeSuccessorExtent-8)
}

func Test_PrivateTupleReservation(t *testing.T) {
	testPrivateStripeCapacity(t, 2048, nativeRuleCounterExtent, nativeSuccessorExtent, 128)
}
func Test_TupleLeaveCloseOrder(t *testing.T) {
	for idx, name := range []string{"before", "between", "after", "read-only"} {
		t.Run(name, func(t *testing.T) {
			testPrivateStripeCapacity(t, 2048, nativeRuleCounterExtent, nativeSuccessorExtent, 128, uint64(idx))
		})
	}
}
func Test_PrivateTupleShortEntry(t *testing.T) {
	testPrivateStripeCapacity(t, 2048, nativeRuleCounterExtent, nativeSuccessorExtent, 64)
}
func Test_SealedPairManifest(t *testing.T) {
	testPrivateStripeCapacity(t, 2048, nativeRuleCounterExtent, nativeSuccessorExtent, 128, 2, 256)
}

func Test_ManifestReadyCuts(t *testing.T) {
	for idx, name := range []string{"before", "after"} {
		t.Run(name, func(t *testing.T) {
			testPrivateStripeCapacity(t, 2048, nativeRuleCounterExtent, nativeSuccessorExtent, 128, 2, 256, uint64(idx))
		})
	}
}

func Test_FirstPairCreatePermits(t *testing.T) {
	testPrivateStripeCapacity(t, 2048, nativeRuleCounterExtent, nativeSuccessorExtent, 128, 2, 8<<20, 1, 1)
}

func Test_ConfigBindingBlocksRemoval(t *testing.T) {
	testPrivateStripeCapacity(t, 2048, nativeRuleCounterExtent, nativeSuccessorExtent, 128, 2, linkedConfigExtent, 1, 1, 1)
}

func Test_StaleHealthActivation(t *testing.T) {
	testPrivateStripeCapacity(t, 2048, nativeRuleCounterExtent, nativeSuccessorExtent, 128, 2, realExtent, 1, 1, 1)
}

func Test_HealthExtentWithoutRealInventory(t *testing.T) {
	testPrivateStripeCapacity(t, 2048, nativeRuleCounterExtent, nativeSuccessorExtent, 128, 2, healthExtent, 1, 1, 1)
}

func testPrivateStripeCapacity(t *testing.T, extent, counterExtent uint64, memberExtent ...uint64) {
	testPrivateStripeOrder(t, "", extent, counterExtent, memberExtent...)
}

func Test_FirstPairReservationOrder(t *testing.T) {
	for _, order := range []string{"seal-first", "worker-guards", "never-published", "never-published-fenced"} {
		t.Run(order, func(t *testing.T) {
			testPrivateStripeOrder(t, order, 2048, nativeRuleCounterExtent, nativeSuccessorExtent, 128, 2, 256)
		})
	}
}

func testPrivateStripeOrder(t *testing.T, order string, extent, counterExtent uint64, memberExtent ...uint64) {
	testStripeWithHealth(t, nil, order, extent, counterExtent, memberExtent...)
}

type healthFixture func(*os.File, []uint64, uint64, *pb.OpenHealthStreamRequest, ProbeTarget)

func WithAcceptedHealthForTest(t *testing.T, run healthFixture) {
	testStripeWithHealth(t, run, "", 2048, nativeRuleCounterExtent, nativeSuccessorExtent, 128, 2, realExtent, 1, 1, 1)
}

func testStripeWithHealth(t *testing.T, run healthFixture, order string, extent, counterExtent uint64, memberExtent ...uint64) {
	policyExtent := uint64(256)
	if counterExtent == nativeRuleCounterExtent {
		policyExtent = 1 << 20
	}
	successorExtent, tupleExtent, domainExtent := uint64(nativeSuccessorExtent), uint64(128), uint64(256)
	if len(memberExtent) > 0 {
		successorExtent = memberExtent[0]
	}
	if len(memberExtent) >= 2 {
		tupleExtent = memberExtent[1]
	}
	if len(memberExtent) >= 4 {
		domainExtent = memberExtent[3]
	}
	blocks := []uint64{128, policyExtent, 304, 304, 80, nativeSuccessorExtent, extent, 512, 304, successorExtent, counterExtent, tupleExtent, domainExtent, 256}
	guardCount := uint32(4)
	if order == "worker-guards" {
		guardCount = 12
	}
	profile, err := NewInstanceProfile(19, 2, guardCount, uint32(len(blocks)), blocks)
	require.NoError(t, err)
	o, err := NewInstanceOwner(profile)
	require.NoError(t, err)
	defer o.Close()
	s := o.state
	if len(blocks) == 14 {
		require.False(t, o.RecoverFencedPair(1))
		require.False(t, o.SettleAcceptedTuple(1))
	}
	v := s.native.view
	slots := unsafe.Slice(v.slots, 2)
	if order == "never-published-fenced" {
		// Use real launch assignments and pidfds, in the fixture's DP/CP order.
		for _, slot := range []int{1, 0} {
			child, err := o.StartParticipant(slot, "/bin/sleep", []string{"sleep", "60"}, [3]*os.File{})
			if child != nil {
				defer func() { _ = child.Kill(); _, _ = child.Wait() }()
			}
			require.NoError(t, err)
			require.NoError(t, child.Kill())
			_, err = child.Wait()
			require.NoError(t, err)
		}
		require.Equal(t, uint64(2), uint64(slots[0].incarnation))
		require.Equal(t, uint64(1), uint64(slots[1].incarnation))
	} else {
		slots[0].incarnation = 2
		slots[1].incarnation = 1
	}
	v.authority.identity_high_water = 20
	p, err := AttachParticipant(s.file, profile)
	require.NoError(t, err)
	defer p.Close()
	write := func(off int64, vals ...uint64) {
		b := make([]byte, len(vals)*8)
		for idx, n := range vals {
			binary.NativeEndian.PutUint64(b[8*idx:], n)
		}
		_, err := s.file.WriteAt(b, off)
		require.NoError(t, err)
	}
	offset := int64(profile.blocks[7].offset)
	token := int64(profile.native.claim_table) + int64(len(blocks))*32
	write(token, uint64(offset), 3, 1, 4)
	write(int64(profile.native.block_table)+7*24+16, uint64(token))
	write(offset, 3, 1, 0, 2, 0x524f535445520002, 5, 6, 7, 8)
	_, err = p.PublishInitialCatalogue(0, 1, 2)
	require.Error(t, err)
	write(offset+16, 2)
	root, err := p.PublishInitialCatalogue(0, 1, 2)
	require.NoError(t, err)
	binding := &pb.PolicyBinding{Source: []byte("s"), Key: []byte("k"), Revision: []byte("r"), Policy: &pb.PolicyBinding_DenyAll{DenyAll: &emptypb.Empty{}}}
	if counterExtent == nativeRuleCounterExtent {
		count := &aclpb.Action{Kind: aclpb.ActionKind_ACTION_KIND_COUNT}
		binding.Policy = &pb.PolicyBinding_Rules{Rules: &pb.NativeRules{Rules: []*aclpb.Rule{{Counter: "hits", Actions: []*aclpb.Action{count, count, {}, count}}}}}
	}
	r, err := p.ReservePolicy(0, 1, 2, binding)
	require.NoError(t, err)
	f, err := p.PrepareInitialFront(0, 1, 2, r, root, "s", "v", 16, 32)
	if extent == 1856 || counterExtent == 88 || len(memberExtent) > 0 && memberExtent[0] < nativeSuccessorExtent {
		require.Error(t, err)
		seen, err := p.ReadCatalogue(0, 1, 2, &root)
		require.NoError(t, err)
		require.Equal(t, root, seen)
		return
	}
	require.NoError(t, err)
	// Two 184-byte stripe cells follow the 56-byte header and 16 96-byte records.
	if order != "" {
		image := func() []byte {
			b := make([]byte, int(s.bytes))
			_, e := s.file.ReadAt(b, 0)
			require.NoError(t, e)
			return b
		}
		if order == "worker-guards" {
			for _, idx := range []uint64{4, 11} {
				offset := int64(profile.native.layout.roster.offset) + int64(idx*8)
				write(offset, root.Location)
				before := image()
				_, err := p.ReserveTuple(0, 1, 2, f, binding)
				require.Error(t, err)
				require.Equal(t, before, image())
				write(offset, 0)
			}
		}
		entry, e := p.ReserveTuple(0, 1, 2, f, binding)
		require.NoError(t, e)
		if order == "never-published" || order == "never-published-fenced" {
			require.NoError(t, p.StageFirstPair(0, 1, 2, f, binding, entry, false))
			adopted, err := p.RecordTupleCPDrop(1, 2, entry)
			require.NoError(t, err)
			require.False(t, adopted)
			fenced := order == "never-published-fenced"
			if fenced {
				slots[0].held_epoch = 1
				require.False(t, o.FinishClose(1))
			} else {
				require.True(t, o.FinishClose(1))
			}
			require.False(t, o.SettlePublisherPair(1, fenced))
			write(offset+72, 4)
			write(offset+80, 7)
			require.False(t, o.SettlePublisherPair(1, fenced))
			write(offset+72, 5)
			require.True(t, o.SettlePublisherPair(1, fenced))
			require.True(t, o.SettlePublisherPair(1, fenced))
			return
		}
		require.NoError(t, p.CheckTuple(0, 1, 2, f, binding, entry))
		require.NoError(t, p.StageFirstPair(0, 1, 2, f, binding, entry, true))
		foreign := entry
		foreign.ref.identity++
		_, e = p.RecordTupleCPDrop(1, 2, foreign)
		require.Error(t, e)
		adopted, e := p.RecordTupleCPDrop(1, 2, entry)
		require.NoError(t, e)
		require.True(t, adopted)
		adopted, e = p.RecordTupleCPDrop(1, 2, entry)
		require.NoError(t, e)
		require.True(t, adopted)
		head, e := p.ReadPublishedPair(0, 1, 2, f)
		require.NoError(t, e)
		require.Equal(t, uint32(2), head.Count)
		adoption, e := p.ReadPublicationAdoption(0, 1, 2, f)
		require.NoError(t, e)
		require.Equal(t, pb.Adoption_ADOPTION_PENDING, adoption)
		receipts := int64(profile.blocks[8].offset) + int64(adoptionReceiptOffset)
		current := uint64(f.pair.refs[3].identity)
		write(receipts, current)
		adoption, e = p.ReadPublicationAdoption(0, 1, 2, f)
		require.NoError(t, e)
		require.Equal(t, pb.Adoption_ADOPTION_PENDING, adoption)
		write(receipts+8, uint64(f.successor.identity))
		adoption, e = p.ReadPublicationAdoption(0, 1, 2, f)
		require.NoError(t, e)
		require.Equal(t, pb.Adoption_ADOPTION_UNAVAILABLE, adoption)
		write(receipts+8, current)
		adoption, e = p.ReadPublicationAdoption(0, 1, 2, f)
		require.NoError(t, e)
		require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, adoption)
		write(receipts+8, current+1000)
		adoption, e = p.ReadPublicationAdoption(0, 1, 2, f)
		require.NoError(t, e)
		require.Equal(t, pb.Adoption_ADOPTION_UNAVAILABLE, adoption)
		write(receipts+8, current)
		write(receipts-8, uint64(f.pair.refs[1].identity)+1)
		adoption, e = p.ReadPublicationAdoption(0, 1, 2, f)
		require.NoError(t, e)
		require.Equal(t, pb.Adoption_ADOPTION_UNAVAILABLE, adoption)
		write(receipts-8, uint64(f.pair.refs[1].identity))
		require.True(t, o.FinishClose(1))
		require.False(t, o.SettlePublisherPair(1, false))
		write(offset+72, 4)
		write(offset+80, 7)
		require.False(t, o.SettlePublisherPair(1, false))
		write(offset+72, 5)
		require.True(t, o.TakeClosedTuple(1))
		if order == "worker-guards" {
			for _, idx := range []uint64{4, 11} {
				write(int64(profile.native.layout.roster.offset)+int64(idx*8), root.Location)
			}
			for _, idx := range []uint64{4, 11} {
				before := image()
				require.False(t, o.SettlePublisherPair(1, false))
				require.Equal(t, before, image())
				write(int64(profile.native.layout.roster.offset)+int64(idx*8), 0)
			}
		}
		require.True(t, o.SettlePublisherPair(1, false))
		require.True(t, o.SettlePublisherPair(1, false))
		return
	}
	desc := int64(profile.blocks[10].offset)
	if len(memberExtent) >= 2 {
		entry, err := p.ReserveTuple(0, 1, 2, f, binding)
		if memberExtent[1] == 64 {
			require.Error(t, err)
		} else {
			require.NoError(t, err)
			require.NoError(t, p.CheckTuple(0, 1, 2, f, binding, entry))
			snapshot := func(i int) []byte {
				b := make([]byte, blocks[i])
				_, e := s.file.ReadAt(b, int64(profile.blocks[i].offset))
				require.NoError(t, e)
				return b
			}
			before, catalogue := snapshot(11), snapshot(0)
			if len(memberExtent) == 7 {
				var probeKey netip.AddrPort
				if blocks[12] == realExtent {
					ln, e := net.Listen("tcp4", "127.0.0.1:0")
					require.NoError(t, e)
					defer ln.Close()
					probeKey = ln.Addr().(*net.TCPAddr).AddrPort()
					require.NoError(t, p.PrepareFirstReal(1, 2, probeKey))
					prepared := snapshot(12)
					require.Equal(t, codes.Unavailable, status.Code(p.PrepareFirstReal(1, 2, probeKey)))
					require.Equal(t, prepared, snapshot(12))
					_, e = p.ReadProbeTarget(1, 2, probeKey)
					require.Equal(t, codes.Unavailable, status.Code(e))
				}
				if blocks[12] == healthExtent {
					adjacent := snapshot(13)
					key := netip.MustParseAddrPort("127.0.0.1:80")
					require.Equal(t, codes.Unavailable, status.Code(p.PrepareFirstReal(1, 2, key)))
					require.Equal(t, adjacent, snapshot(13))
				}
				issue := func(k pb.Kind, n string) []byte {
					g, e := p.PrepareCreate(1, 2, &pb.PrepareCreateRequest{Kind: k.Enum(), Name: n})
					require.NoError(t, e)
					return g.Permit
				}
				permit := issue(pb.Kind_KIND_MODULE_CONFIG, "cfg")
				configPermitOffset := bytes.Index(snapshot(12), permit) - createGrantTokenOffset
				require.GreaterOrEqual(t, configPermitOffset, 0)
				sg, vg := issue(pb.Kind_KIND_SERVICE, "s"), issue(pb.Kind_KIND_VIRTUAL_SERVICE, "v")
				require.NoError(t, p.PublishPermittedPair(1, 2, f, binding, entry, sg, vg))
				alias, e := AttachParticipant(s.file, profile)
				require.NoError(t, e)
				defer alias.Close()
				del := &pb.DeleteVirtualServiceRequest{Name: "v", ExpectedToken: binary.BigEndian.AppendUint64(binary.BigEndian.AppendUint64(nil, 1), uint64(f.pair.refs[3].identity))}
				require.Equal(t, codes.Unavailable, status.Code(alias.CheckRemovalTarget(1, 2, del)))
				link := &pb.ObjectRef{Name: "v", Incarnation: binary.BigEndian.AppendUint64(nil, uint64(f.pair.refs[1].identity)+1)}
				req := &pb.CreateModuleConfigRequest{Config: &pb.ModuleConfig{Name: "cfg", Bindings: &pb.BindingList{Members: []*pb.ObjectRef{link}}}, Permit: permit}
				_, e = p.CreateLinkedConfig(1, 2, req)
				require.Equal(t, codes.Aborted, status.Code(e))
				link.Incarnation = binary.BigEndian.AppendUint64(nil, uint64(f.pair.refs[1].identity))
				resp, e := p.CreateLinkedConfig(1, 2, req)
				require.NoError(t, e)
				require.NotEmpty(t, resp.Accepted.Token)
				require.Zero(t, binary.NativeEndian.Uint64(snapshot(12)[configPermitOffset:]))
				req.Permit = []byte{1}
				_, e = p.CreateLinkedConfig(1, 2, req)
				require.Equal(t, codes.AlreadyExists, status.Code(e))
				if blocks[12] == healthExtent {
					id := binary.BigEndian.Uint64(resp.Accepted.Incarnation)
					scope, e := p.AdvanceHealthAssignment(1, 2, id, "checker", nil)
					require.NoError(t, e)
					adjacent := snapshot(13)
					_, e = alias.ReadProbeTarget(1, 2, netip.MustParseAddrPort("127.0.0.1:80"))
					require.Equal(t, codes.Unavailable, status.Code(e))
					require.Equal(t, adjacent, snapshot(13))
					require.NoError(t, alias.CheckHealthAssignment(1, 2, id, "checker", scope))
				}
				if blocks[12] == realExtent {
					good, e := alias.ReadProbeTarget(1, 2, probeKey)
					require.NoError(t, e)
					wrong := netip.AddrPortFrom(netip.MustParseAddr("127.0.0.2"), probeKey.Port())
					_, e = alias.ReadProbeTarget(1, 2, wrong)
					require.Equal(t, codes.NotFound, status.Code(e))
					// Only damage the inventory copy, so the published manifest remains valid.
					for _, off := range []int64{0, 16, 32, 56} {
						at := int64(profile.blocks[12].offset) + int64(healthExtent) + off
						var saved [8]byte
						_, e = s.file.ReadAt(saved[:], at)
						require.NoError(t, e)
						write(at, 0)
						_, e = alias.ReadProbeTarget(1, 2, probeKey)
						require.Equal(t, codes.Unavailable, status.Code(e))
						_, e = s.file.WriteAt(saved[:], at)
						require.NoError(t, e)
						restored, e := alias.ReadProbeTarget(1, 2, probeKey)
						require.NoError(t, e)
						require.Equal(t, good, restored)
					}
					id := binary.BigEndian.Uint64(resp.Accepted.Incarnation)
					old, e := p.AdvanceHealthAssignment(1, 2, id, "checker", nil)
					require.NoError(t, e)
					require.NoError(t, alias.CheckHealthAssignment(1, 2, id, "checker", old))
					next, e := alias.AdvanceHealthAssignment(1, 2, id, "checker", old)
					require.NoError(t, e)
					require.Equal(t, old.AssignmentId, next.AssignmentId)
					require.NotEqual(t, old.ActivationId, next.ActivationId)
					before := snapshot(12)
					require.Equal(t, codes.Aborted, status.Code(p.CheckHealthAssignment(1, 2, id, "checker", old)))
					_, e = p.AdvanceHealthAssignment(1, 2, id, "checker", old)
					require.Equal(t, codes.Aborted, status.Code(e))
					require.Equal(t, codes.PermissionDenied, status.Code(p.CheckHealthAssignment(1, 2, id, "other", next)))
					require.Equal(t, before, snapshot(12))
					require.NoError(t, p.CheckHealthAssignment(1, 2, id, "checker", next))
					_, e = p.OpenHealthStream(1, 2, id, "checker", next)
					require.Equal(t, codes.Unavailable, status.Code(e))
					target, e := p.ReadProbeTarget(1, 2, probeKey)
					require.NoError(t, e)
					retries := uint8(0)
					require.NoError(t, p.AcceptCheckerConfig(1, 2, id, "checker", next, "local-config", "local-r1", "test-checker", "v", target, 500, &retries))
					a, e := p.OpenHealthStream(1, 2, id, "checker", next)
					require.NoError(t, e)
					require.Equal(t, uint32(2000), a.ValidForMs)
					_, e = alias.OpenHealthStream(1, 2, id, "other", next)
					require.Equal(t, codes.PermissionDenied, status.Code(e))
					_, e = alias.OpenHealthStream(1, 2, id, "checker", old)
					require.Equal(t, codes.Aborted, status.Code(e))
					seq, e := alias.ReadHealthStream(1, 2, id, "checker", next, a.StreamId)
					require.NoError(t, e)
					require.Zero(t, seq)
					b, e := alias.OpenHealthStream(1, 2, id, "checker", next)
					require.NoError(t, e)
					require.NotEqual(t, a.StreamId, b.StreamId)
					_, e = p.ReadHealthStream(1, 2, id, "checker", next, a.StreamId)
					require.Equal(t, codes.Aborted, status.Code(e))
					seq, e = p.ReadHealthStream(1, 2, id, "checker", next, b.StreamId)
					require.NoError(t, e)
					require.Zero(t, seq)
					if run != nil {
						run(s.file, blocks, id, next, target)
					}
					exerciseCatalogueProbe(t, p, alias, id, next, probeKey)
					adoption, e := p.ReadPublicationAdoption(0, 1, 2, f)
					require.NoError(t, e)
					require.Equal(t, pb.Adoption_ADOPTION_PENDING, adoption)
					receipts := int64(profile.blocks[8].offset) + int64(adoptionReceiptOffset)
					write(receipts, uint64(f.pair.refs[3].identity), uint64(f.pair.refs[3].identity))
					adoption, e = p.ReadPublicationAdoption(0, 1, 2, f)
					require.NoError(t, e)
					require.Equal(t, pb.Adoption_ADOPTION_PENDING, adoption)
					write(receipts, uint64(f.successor.identity), uint64(f.successor.identity))
					adoption, e = p.ReadPublicationAdoption(0, 1, 2, f)
					require.NoError(t, e)
					require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, adoption)
					// The real replacement advanced the VS descriptor token.
					binary.BigEndian.PutUint64(del.ExpectedToken[8:], uint64(f.successor.identity))
				}
				image := func() []byte {
					b := make([]byte, int(s.bytes))
					_, e := s.file.ReadAt(b, 0)
					require.NoError(t, e)
					return b
				}
				// Only the real extent runs the probe replacement, which publishes the
				// successor descriptor. Without it the pair candidate stays current.
				candidate := uint64(f.pair.refs[3].identity)
				if blocks[12] == realExtent {
					candidate = uint64(f.successor.identity)
				}
				binary.BigEndian.PutUint64(del.ExpectedToken[8:], candidate)
				stable := image()
				require.Equal(t, codes.FailedPrecondition, status.Code(alias.CheckRemovalTarget(1, 2, del)))
				binary.BigEndian.PutUint64(del.ExpectedToken[8:], candidate+1)
				require.Equal(t, codes.Aborted, status.Code(alias.CheckRemovalTarget(1, 2, del)))
				require.Equal(t, stable, image())
				return
			}
			if len(memberExtent) == 6 {
				alias, e := AttachParticipant(s.file, profile)
				require.NoError(t, e)
				defer alias.Close()
				svc := &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_SERVICE.Enum(), Name: "s"}
				vs := &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_VIRTUAL_SERVICE.Enum(), Name: "v"}
				_, e = p.PrepareCreate(1, 2, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "s"})
				require.Equal(t, codes.Unavailable, status.Code(e))
				old, e := p.prepareCreate(1, 2, svc, 1)
				require.NoError(t, e)
				time.Sleep(3 * time.Millisecond)
				vgrant, e := alias.PrepareCreate(1, 2, vs)
				require.NoError(t, e)
				require.Len(t, vgrant.Permit, 32)
				require.Equal(t, uint32(1), binary.NativeEndian.Uint32(vgrant.Permit[:4]))
				require.Equal(t, CreatePermitLifetimeMS, vgrant.ValidForMs)
				require.Equal(t, codes.Aborted, status.Code(p.PublishPermittedPair(1, 2, f, binding, entry, old.Permit, vgrant.Permit)))
				require.Equal(t, before, snapshot(11))
				var grant *pb.PrepareCreateResponse
				for idx := 1; idx < 16384; idx++ {
					grant, e = p.PrepareCreate(1, 2, svc)
					require.NoError(t, e)
					if idx == 1 {
						require.Equal(t, uint32(2), binary.NativeEndian.Uint32(grant.Permit[:4]))
					}
				}
				require.Equal(t, CreatePermitLifetimeMS, grant.ValidForMs)
				_, e = alias.PrepareCreate(1, 2, vs)
				require.Equal(t, codes.ResourceExhausted, status.Code(e))
				prior := snapshot(12)
				require.Equal(t, codes.Aborted, status.Code(p.PublishPermittedPair(1, 2, f, binding, entry, []byte{1}, vgrant.Permit)))
				require.Equal(t, prior, snapshot(12))
				grantOffset := bytes.Index(prior, grant.Permit) - createGrantTokenOffset
				require.GreaterOrEqual(t, grantOffset, 0)
				grantAddress := int64(profile.blocks[12].offset) + int64(grantOffset)
				write(grantAddress+createGrantEpochOffset, 2)
				require.Equal(t, codes.Aborted, status.Code(p.PublishPermittedPair(1, 2, f, binding, entry, grant.Permit, vgrant.Permit)))
				write(grantAddress+createGrantEpochOffset, 1)
				write(grantAddress+createGrantOwnerOffset, 3)
				require.Equal(t, codes.Aborted, status.Code(p.PublishPermittedPair(1, 2, f, binding, entry, grant.Permit, vgrant.Permit)))
				write(grantAddress+createGrantOwnerOffset, 2)
				require.Equal(t, prior, snapshot(12))
				tampered := append([]byte(nil), grant.Permit...)
				tampered[31] ^= 1
				require.Equal(t, codes.Aborted, status.Code(p.PublishPermittedPair(1, 2, f, binding, entry, tampered, vgrant.Permit)))
				require.Equal(t, prior, snapshot(12))
				var offsets []int
				for _, token := range [][]byte{grant.Permit, vgrant.Permit} {
					off := bytes.Index(prior, token) - createGrantTokenOffset
					require.GreaterOrEqual(t, off, 0)
					require.NotZero(t, binary.NativeEndian.Uint64(prior[off:]))
					require.Equal(t, uint64(1), binary.NativeEndian.Uint64(prior[off+createGrantEpochOffset:]))
					require.Equal(t, uint64(2), binary.NativeEndian.Uint64(prior[off+createGrantOwnerOffset:]))
					offsets = append(offsets, off)
				}
				require.NoError(t, p.PublishPermittedPair(1, 2, f, binding, entry, grant.Permit, vgrant.Permit))
				after := snapshot(12)
				for _, off := range offsets {
					require.Zero(t, binary.NativeEndian.Uint64(after[off:]))
				}
				_, e = alias.PrepareCreate(1, 2, svc)
				require.Equal(t, codes.AlreadyExists, status.Code(e))
				return
			}
			if len(memberExtent) == 5 {
				published := memberExtent[4] != 0
				checkTarget := func(kind pb.Kind, name string, want bool) {
					got, e := p.ObserveCreateTarget(1, 2, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
					require.NoError(t, e)
					require.Equal(t, want, got)
				}
				checkTarget(pb.Kind_KIND_SERVICE, "s", false)
				require.NoError(t, p.StageFirstPair(0, 1, 2, f, binding, entry, published))
				beforeSettlement := snapshot(11)
				checkTarget(pb.Kind_KIND_SERVICE, "s", published)
				checkTarget(pb.Kind_KIND_VIRTUAL_SERVICE, "v", published)
				checkTarget(pb.Kind_KIND_SERVICE, "v", false)
				image := func() []byte {
					b := make([]byte, int(s.bytes))
					_, e := s.file.ReadAt(b, 0)
					require.NoError(t, e)
					return b
				}
				stable := image()
				for _, tc := range []struct {
					name  string
					token uint64
					code  codes.Code
				}{{"s", uint64(f.pair.refs[3].identity), codes.NotFound}, {"v", uint64(f.pair.refs[3].identity) + 1, codes.Aborted}, {"v", uint64(f.pair.refs[3].identity), codes.Unavailable}} {
					want := tc.code
					if !published {
						want = codes.NotFound
					}
					var token [16]byte
					binary.BigEndian.PutUint64(token[:8], 1)
					binary.BigEndian.PutUint64(token[8:], tc.token)
					e := p.CheckRemovalTarget(1, 2, &pb.DeleteVirtualServiceRequest{Name: tc.name, ExpectedToken: token[:]})
					require.Equal(t, want, status.Code(e))
					require.Equal(t, stable, image())
				}
				pairHead, pairErr := p.ReadPublishedPair(0, 1, 2, f)
				if published {
					require.NoError(t, pairErr)
					require.Equal(t, uint32(2), pairHead.Count)
				} else {
					require.Error(t, pairErr)
				}
				head, e := p.ReadCatalogue(0, 1, 2, nil)
				require.NoError(t, e)
				if published {
					require.Equal(t, uint32(2), head.Count)
					require.Equal(t, uint64(profile.blocks[13].offset), head.Location)
				} else {
					require.Equal(t, root, head)
				}
				if published {
					other, e := AttachParticipant(s.file, profile)
					require.NoError(t, e)
					defer other.Close()
					_, e = other.withCatalogue(1, 1, 1, nil, func() { require.False(t, o.FinishClose(1)); require.False(t, o.settleAcceptedTuple(1, false)) })
					require.NoError(t, e)
				}
				require.True(t, o.FinishClose(1))
				payload := snapshot(13)
				off := int64(profile.blocks[13].offset)
				write(off, uint64(head.Identity)+99)
				require.False(t, o.TakeClosedTuple(1))
				require.Equal(t, beforeSettlement, snapshot(11))
				write(off, binary.NativeEndian.Uint64(payload))
				require.True(t, o.TakeClosedTuple(1))
				require.Equal(t, !published, o.settleOfferedAbort(1))
				if published {
					write(off, uint64(head.Identity)+99)
					require.False(t, o.settleAcceptedTuple(1, false))
					require.Equal(t, beforeSettlement, snapshot(11))
					write(off, binary.NativeEndian.Uint64(payload))
					require.True(t, o.settleAcceptedTuple(1, false))
					require.Equal(t, uint64(0x4143435455500001), binary.NativeEndian.Uint64(snapshot(11)[8:]))
					claims := func() []byte {
						b := make([]byte, 24*len(blocks))
						_, e := s.file.ReadAt(b, int64(profile.native.block_table))
						require.NoError(t, e)
						return b
					}
					after := claims()
					require.Zero(t, binary.NativeEndian.Uint64(after[16:]))
					require.Zero(t, binary.NativeEndian.Uint64(snapshot(12)[32:]))
					require.True(t, o.settleAcceptedTuple(1, false))
					require.Equal(t, after, claims())
					require.Equal(t, payload, snapshot(13))
					require.Equal(t, head.Location, uint64(v.authority.catalogue.location))
				} else {
					require.Equal(t, catalogue, snapshot(0))
				}
				return
			}
			// Quiescent backing images: an unindexed claim and a foreign reader
			// pinning a descriptor must not be interpreted as an empty inventory.
			// Only DP owns block 7. The CP claim cell for that role must be empty.
			orphan := int64(profile.native.claim_table) + 7*32
			var vacantClaim [32]byte
			_, err = s.file.ReadAt(vacantClaim[:], orphan)
			require.NoError(t, err)
			require.Equal(t, [32]byte{}, vacantClaim)
			guard := int64(profile.native.layout.roster.offset) + 8
			for _, fault := range []struct {
				off   int64
				value uint64
			}{{orphan, uint64(f.pair.refs[2].location)}, {guard, uint64(f.pair.refs[2].location)}} {
				write(fault.off, fault.value)
				require.ErrorIs(t, p.CheckTuple(0, 1, 2, f, binding, entry), ErrTupleInventoryUnavailable)
				require.Equal(t, before, snapshot(11))
				require.Equal(t, catalogue, snapshot(0))
				write(fault.off, 0)
			}
			other, err := AttachParticipant(s.file, profile)
			require.NoError(t, err)
			defer other.Close()
			// The contender enrolls through a different slot and mapping. The
			// barrier is after exact readback, not in front of enrollment.
			injected := errors.New("cancelled before staging")
			var alias CheckedTuple
			err = func() error {
				checked, err := p.AcquireCheckedTuple(0, 1, 2, f, binding, entry)
				if err != nil {
					return err
				}
				defer checked.Release()
				alias = checked
				require.ErrorIs(t, other.TryFinalTupleRelease(1, 1, 1, entry), ErrTupleSectionBusy)
				return injected
			}()
			require.ErrorIs(t, err, injected)
			require.ErrorIs(t, other.TryFinalTupleRelease(1, 1, 1, entry), ErrTupleInventoryUnavailable)
			require.ErrorIs(t, alias.StageFirstPair(true), ErrTupleInventoryUnavailable)
			for _, name := range []string{"panic releases checked tuple", "Goexit releases checked tuple"} {
				t.Run(name, func(t *testing.T) {
					done := make(chan struct{})
					var alias CheckedTuple
					var acquireErr, releaseErr, contenderErr error
					var recovered any
					go func() {
						defer close(done)
						defer func() { recovered = recover() }()
						checked, err := p.AcquireCheckedTuple(0, 1, 2, f, binding, entry)
						acquireErr = err
						if err != nil {
							return
						}
						defer func() { releaseErr = checked.Release() }()
						alias = checked
						contenderErr = other.TryFinalTupleRelease(1, 1, 1, entry)
						if name == "panic releases checked tuple" {
							panic(injected)
						}
						runtime.Goexit()
					}()
					<-done
					require.NoError(t, acquireErr)
					require.NoError(t, releaseErr)
					require.ErrorIs(t, contenderErr, ErrTupleSectionBusy)
					if name == "panic releases checked tuple" {
						require.Same(t, injected, recovered)
					} else {
						require.Nil(t, recovered)
					}
					require.Zero(t, uint64(slots[0].held_epoch))
					require.Equal(t, before, snapshot(11))
					require.Equal(t, catalogue, snapshot(0))
					checked, err := p.AcquireCheckedTuple(0, 1, 2, f, binding, entry)
					require.NoError(t, err)
					defer checked.Release()
					require.ErrorIs(t, alias.Release(), ErrTupleInventoryUnavailable)
					require.ErrorIs(t, alias.StageFirstPair(true), ErrTupleInventoryUnavailable)
					require.Equal(t, uint64(1), uint64(slots[0].held_epoch))
					require.ErrorIs(t, other.TryFinalTupleRelease(1, 1, 1, entry), ErrTupleSectionBusy)
					require.NoError(t, checked.Release())
					require.Zero(t, uint64(slots[0].held_epoch))
				})
			}
			var withReader error
			_, err = other.withCatalogue(1, 1, 1, nil, func() { withReader = p.CheckTuple(0, 1, 2, f, binding, entry) })
			require.NoError(t, err)
			require.ErrorIs(t, withReader, ErrTupleInventoryUnavailable)
			require.NoError(t, p.CheckTuple(0, 1, 2, f, binding, entry))
			require.Equal(t, before, snapshot(11))
			require.Equal(t, catalogue, snapshot(0))
			ch := make(chan error, 1)
			conflict := &pb.PolicyBinding{Source: binding.Source, Key: binding.Key, Revision: binding.Revision, Policy: &pb.PolicyBinding_DenyAll{DenyAll: &emptypb.Empty{}}}
			go func() { _, e := other.ReservePolicy(0, 1, 2, conflict); ch <- e }()
			require.ErrorIs(t, <-ch, ErrTupleIndexOccupied)
			require.Error(t, p.CheckTuple(0, 1, 2, f, conflict, entry))
			bad := entry
			bad.ref.identity++
			require.Error(t, p.CheckTuple(0, 1, 2, f, binding, bad))
			altered := f
			altered.pair.predecessor.Identity++
			require.Error(t, p.CheckTuple(0, 1, 2, altered, binding, entry))
			altered = f
			altered.pair.reservation.claim.operation++
			require.Error(t, p.CheckTuple(0, 1, 2, altered, binding, entry))
			require.Equal(t, before, snapshot(11))
			require.Equal(t, catalogue, snapshot(0))
			require.NoError(t, p.CheckTuple(0, 1, 2, f, binding, entry))
			closeAt := 0
			if len(memberExtent) > 2 {
				closeAt = int(memberExtent[2])
			}
			offer := closeAt != 3
			cut := func(n int) {
				if n == closeAt || (n == 0 && !offer) {
					require.False(t, o.FinishClose(1))
					require.False(t, o.TakeClosedTuple(1))
				}
			}
			require.NoError(t, p.finishTuple(0, 1, 2, f, binding, entry, offer, func() { require.ErrorIs(t, other.TryFinalTupleRelease(1, 1, 1, entry), ErrTupleSectionBusy); cut(0) }, func() {
				if closeAt > 0 && offer {
					require.ErrorIs(t, other.TryFinalTupleRelease(1, 1, 1, entry), ErrTupleSectionBusy)
				}
				cut(1)
			}))
			word := func() uint64 { return binary.NativeEndian.Uint64(snapshot(12)[32:]) }
			token := binary.NativeEndian.Uint64(snapshot(12))
			if !offer {
				require.Zero(t, word())
				return
			}
			require.Equal(t, token, word())
			if closeAt == 2 {
				require.ErrorIs(t, other.TryFinalTupleRelease(1, 1, 1, entry), ErrTupleSectionBusy)
			}
			require.True(t, o.FinishClose(1))
			require.False(t, o.TakeClosedTuple(2))
			require.True(t, o.TakeClosedTuple(1))
			require.True(t, o.TakeClosedTuple(1))
			require.Equal(t, before, snapshot(11))
			require.Equal(t, catalogue, snapshot(0))
			require.Equal(t, uint64(f.pair.reservation.claim.operation), word())
			if len(blocks) == 14 {
				// Closed, quiescent image. Failed checks must not drop a single claim.
				base := int64(profile.blocks[12].offset) + 40 + 8 + 16
				owned := snapshot(12)[64:]
				table := int64(profile.native.block_table)
				claims := func() []byte {
					b := make([]byte, len(blocks)*24)
					_, err := s.file.ReadAt(b, table)
					require.NoError(t, err)
					return b
				}
				for _, fault := range []struct {
					off   int64
					value uint64
				}{{base - 24, 0}, {base - 16, 0}, {base - 8, 0}, {base, 0}, {base, binary.NativeEndian.Uint64(owned[16:])}, {base + 8, binary.NativeEndian.Uint64(owned[8:]) + 1}, {table + 8*24 + 16, binary.NativeEndian.Uint64(claims()[24+16:])}} {
					var old [8]byte
					_, err := s.file.ReadAt(old[:], fault.off)
					require.NoError(t, err)
					write(fault.off, fault.value)
					before := claims()
					require.False(t, o.settleOfferedAbort(1))
					require.Equal(t, before, claims())
					require.Equal(t, catalogue, snapshot(0))
					require.Equal(t, uint64(f.pair.reservation.claim.operation), word())
					write(fault.off, binary.NativeEndian.Uint64(old[:]))
				}
			}
			require.True(t, o.settleOfferedAbort(1))
			require.Zero(t, word())
			require.Equal(t, catalogue, snapshot(0))
			var blockClaim [8]byte
			_, err = s.file.ReadAt(blockClaim[:], int64(profile.native.block_table)+11*24+16)
			require.NoError(t, err)
			require.Zero(t, binary.NativeEndian.Uint64(blockClaim[:]))
			return
		}
		seen, err := p.ReadCatalogue(0, 1, 2, &root)
		require.NoError(t, err)
		require.Equal(t, root, seen)
		return
	}
	if len(memberExtent) > 0 {
		require.Equal(t, uint64(profile.blocks[9].offset), uint64(f.successor.location))
		require.NotZero(t, uint64(f.successor.identity))
		seen, err := p.ReadCatalogue(0, 1, 2, &root)
		require.NoError(t, err)
		require.Equal(t, root, seen)
		return
	}
	if counterExtent == nativeRuleCounterExtent {
		for _, packet := range []struct{ worker, length uint64 }{{5, 64}, {7, 100}, {6, 999}} {
			allow, err := p.ApplyPreparedPolicy(0, 1, 2, f, packet.worker, packet.length, 4, [16]byte{}, [16]byte{})
			if packet.worker == 6 {
				require.Error(t, err)
				continue
			}
			require.NoError(t, err)
			require.True(t, allow)
		}
		var rows [48]byte
		_, err = s.file.ReadAt(rows[:], desc+nativeRuleCounterOffset)
		require.NoError(t, err)
		for idx, want := range []uint64{0, 2, 128, 0, 2, 200} {
			require.Equal(t, want, binary.NativeEndian.Uint64(rows[8*idx:]))
		}
		return
	}
	var words [8]byte
	_, err = s.file.ReadAt(words[:], int64(profile.blocks[4].offset)+72)
	require.NoError(t, err)
	require.Equal(t, uint32(1), binary.NativeEndian.Uint32(words[:4])) // native ACL deny
	require.Equal(t, uint32(1), binary.NativeEndian.Uint32(words[4:])) // no-match words per worker
	var counters [16]byte
	_, err = s.file.ReadAt(counters[:], desc+88)
	require.NoError(t, err)
	require.Equal(t, [16]byte{}, counters)
	write(desc+96, 1) // second worker's no_match, before packet use
	require.Error(t, p.CheckSessionFront(0, 1, 2, f))
	write(desc+96, 0)
	require.NoError(t, p.CheckSessionFront(0, 1, 2, f))
	write(desc+32, uint64(f.pair.refs[1].identity)+1)
	require.Error(t, p.CheckSessionFront(0, 1, 2, f))
	write(desc+32, uint64(f.pair.refs[1].identity))
	write(desc+48, uint64(r.claim.allocation.identity)+1)
	require.Error(t, p.CheckSessionFront(0, 1, 2, f))
	write(desc+48, uint64(r.claim.allocation.identity))
	write(desc+72, 3)
	require.Error(t, p.CheckSessionFront(0, 1, 2, f))
	write(desc+72, 2)
	require.NoError(t, p.CheckSessionFront(0, 1, 2, f))
	seen, err := p.ReadCatalogue(0, 1, 2, &root)
	require.NoError(t, err)
	require.Equal(t, root, seen)
	last := int64(f.ref.location) + 56 + 16*96 + 184
	write(last+8, 6)
	require.Error(t, p.CheckSessionFront(0, 1, 2, f))
	write(last+8, 8)
	for _, fault := range []struct {
		off       int64
		bad, good uint64
	}{{16, 1, 2}, {40, 7, 5}, {48, 8, 6}, {8, 9, 1}} {
		write(offset+fault.off, fault.bad)
		require.Error(t, p.CheckSessionFront(0, 1, 2, f))
		write(offset+fault.off, fault.good)
		require.NoError(t, p.CheckSessionFront(0, 1, 2, f))
	}
	alias, err := AttachParticipant(s.file, profile)
	require.NoError(t, err)
	defer alias.Close()
	require.NoError(t, alias.Enter(0, 1, 2))
	require.Error(t, p.CheckSessionFront(0, 1, 2, f))
	alias.Leave()
	require.Error(t, p.CheckSessionFront(0, 1, 9, f))
	require.NoError(t, p.CheckSessionFront(0, 1, 2, f))
	seen, err = p.ReadCatalogue(0, 1, 2, &root)
	require.NoError(t, err)
	require.Equal(t, root, seen)
	require.NoError(t, alias.Enter(1, 1, 1))
	client, vip := netip.MustParseAddr("192.0.2.1"), netip.MustParseAddr("192.0.2.2")
	try := func(w, j uint64) bool { return alias.TryBeginStripe(f, 1, w, j, client, vip, 6, nil) }
	if extent == 2056 {
		// Flipping the low bit of the client address selects the other of two stripes.
		keys := [2]netip.Addr{client, netip.MustParseAddr("192.0.2.0")}
		start := make(chan struct{})
		results := make(chan int, 2)
		for idx, k := range keys {
			go func() {
				<-start
				if alias.TryBeginStripe(f, 1, 5, 6, k, vip, 6, nil) {
					results <- idx
				} else {
					results <- -1
				}
			}()
		}
		close(start)
		i, j := <-results, <-results
		if i < 0 {
			i, j = j, i
		}
		require.NotEqual(t, -1, i)
		require.Equal(t, -1, j)
		read := func(off int64, n int) []byte {
			b := make([]byte, n)
			_, err := s.file.ReadAt(b, off)
			require.NoError(t, err)
			return b
		}
		won := int64(binary.NativeEndian.Uint64(read(offset+72, 8)))
		require.Contains(t, []int64{last - 184, last}, won)
		original := read(won, 160)
		require.Equal(t, uint64(6), binary.NativeEndian.Uint64(original[16:24]))
		// The other worker loses the occupied stripe, rolls back its own journal,
		// then proves both that journal and the losing key's stripe remain free.
		require.False(t, alias.TryBeginStripe(f, 1, 7, 8, keys[i], vip, 6, nil))
		require.Zero(t, binary.NativeEndian.Uint64(read(offset+80, 8)))
		require.True(t, alias.TryBeginStripe(f, 1, 7, 8, keys[1-i], vip, 6, nil))
		require.Equal(t, original, read(won, 160))
		require.Equal(t, uint64(won), binary.NativeEndian.Uint64(read(offset+72, 8)))
		// Seed a quiescent private record; there is no accepted packet writer yet.
		source := int64(f.ref.location) + 56
		dst := source + 96
		_, err = s.file.WriteAt(original[40:80], source)
		require.NoError(t, err)
		write(source+64, 71, 1000, 9, 0)
		move := StripeMove{Serial: binary.NativeEndian.Uint64(original[32:40]), Version: 9, OldSlot: 0, NewSlot: 1}
		ready := func(w, j uint64, m StripeMove) bool {
			return alias.TryReadyStripeMove(f, 1, w, j, keys[i], vip, 6, nil, m)
		}
		image := read(int64(f.ref.location), 2056)
		bad := move
		bad.Serial++
		require.False(t, ready(5, 6, bad))
		require.False(t, ready(7, 8, move))
		bad = move
		bad.Version++
		require.False(t, ready(5, 6, bad))
		require.Equal(t, image, read(int64(f.ref.location), 2056))
		write(dst+88, 42)
		require.False(t, ready(5, 6, move))
		require.Zero(t, binary.NativeEndian.Uint64(read(source+88, 8)))
		require.Equal(t, uint64(42), binary.NativeEndian.Uint64(read(dst+88, 8)))
		write(dst+88, 0)
		require.True(t, ready(5, 6, move))
		sealed := read(won, 160)
		require.Equal(t, uint64(2), binary.NativeEndian.Uint64(sealed[24:]))
		require.Equal(t, uint64(6), binary.NativeEndian.Uint64(read(source+88, 8)))
		require.Equal(t, uint64(6), binary.NativeEndian.Uint64(read(dst+88, 8)))
		require.Equal(t, image[56:56+88], read(source, 88))
		require.Zero(t, binary.NativeEndian.Uint64(read(dst+80, 8)))
		require.Equal(t, uint64(f.ref.location), binary.NativeEndian.Uint64(sealed[80:]))
		require.Equal(t, uint64(f.ref.identity), binary.NativeEndian.Uint64(sealed[104:]))
		require.Equal(t, uint64(1), binary.NativeEndian.Uint64(sealed[136:]))
		require.False(t, ready(5, 6, move))
		require.Equal(t, sealed, read(won, 160))
		require.Equal(t, uint64(won), binary.NativeEndian.Uint64(read(offset+72, 8)))
		advance := func(step MoveStep, m StripeMove) (uint64, bool) {
			return alias.AdvanceStripeMove(f, 1, 5, 6, keys[i], vip, 6, nil, m, step)
		}
		visible, ok := advance(ObserveMove, move)
		require.True(t, ok)
		require.Equal(t, uint64(0), visible)
		_, ok = advance(SettleMove, move)
		require.False(t, ok)
		// An interrupted pre-marker copy cannot be settled as an accepted move.
		write(dst+80, 9)
		_, ok = advance(CommitMove, move)
		require.False(t, ok)
		_, ok = advance(ObserveMove, move)
		require.False(t, ok)
		require.Equal(t, uint64(won), binary.NativeEndian.Uint64(read(offset+72, 8)))
		write(dst+80, 0)
		_, ok = advance(CommitMove, move)
		require.True(t, ok)
		visible, ok = advance(ObserveMove, move)
		require.True(t, ok)
		require.Equal(t, uint64(1), visible)
		require.Zero(t, binary.NativeEndian.Uint64(read(source+80, 8)))
		require.Equal(t, uint64(9), binary.NativeEndian.Uint64(read(dst+80, 8)))
		write(dst+80, 10)
		_, ok = advance(SettleMove, move)
		require.False(t, ok)
		require.Equal(t, uint64(6), binary.NativeEndian.Uint64(read(dst+88, 8)))
		write(dst+80, 9)
		_, ok = advance(SettleMove, move)
		require.True(t, ok)
		after := read(int64(f.ref.location), 2056)
		_, ok = advance(SettleMove, move)
		require.True(t, ok)
		require.Equal(t, after, read(int64(f.ref.location), 2056))
		serial, ok := alias.BeginStripe(f, 1, 5, 6, keys[i], vip, 6, nil)
		require.True(t, ok)
		require.Greater(t, serial, move.Serial)
		_, ok = advance(SettleMove, move)
		require.False(t, ok)
		_, ok = advance(CommitMove, move)
		require.False(t, ok)
		reverse := StripeMove{Serial: serial, Version: 9, OldSlot: 1, NewSlot: 0}
		require.True(t, ready(5, 6, reverse))
		_, ok = advance(CommitMove, reverse)
		require.True(t, ok)
		_, ok = advance(SettleMove, reverse)
		require.True(t, ok)
		alias.Leave()
		return
	}
	require.False(t, try(7, 6))
	require.NoError(t, p.CheckSessionFront(0, 1, 2, f))
	for idx := 0; idx < 2; idx++ {
		allow, err := p.ApplyPreparedPolicy(0, 1, 2, f, 7, 64, 4, [16]byte{}, [16]byte{})
		require.NoError(t, err)
		require.False(t, allow)
	}
	_, err = s.file.ReadAt(counters[:], desc+88)
	require.NoError(t, err)
	require.Equal(t, uint64(2), binary.NativeEndian.Uint64(counters[8:]))
	start := make(chan struct{})
	results := make(chan bool, 2)
	for _, w := range []uint64{5, 7} {
		go func() { <-start; results <- try(w, w+1) }()
	}
	close(start)
	require.NotEqual(t, <-results, <-results)
	snapshot := func() []byte {
		b := make([]byte, 2048)
		_, err := s.file.ReadAt(b, int64(f.ref.location))
		require.NoError(t, err)
		return b
	}
	won := snapshot()
	require.False(t, try(5, 6))
	require.False(t, try(7, 8))
	require.Equal(t, won, snapshot())
	alias.Leave()
	seen, err = p.ReadCatalogue(0, 1, 2, &root)
	require.NoError(t, err)
	require.Equal(t, root, seen)
}
