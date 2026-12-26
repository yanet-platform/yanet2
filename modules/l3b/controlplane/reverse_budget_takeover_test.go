//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"context"
	flatbuffers "github.com/google/flatbuffers/go"
	"net/netip"
	"sync/atomic"
	"testing"
	"time"
	"unsafe"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/xnetip"
	"github.com/yanet-platform/yanet2/common/go/xgrpc"
	fb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bfb/v2"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/status"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	unrdup "github.com/yanet-platform/yanet2/modules/unrdup/controlplane"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupconfig"
	pb "github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupfb/v1"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

// Test_L3B_ReverseBudgetTakeover verifies that a live worker's last debit
// survives replacement while a reader still holds the old generation.
func Test_L3B_ReverseBudgetTakeover(t *testing.T) {
	checkLateBudget(t, "takeover")
}

// Test_L3B_BudgetLate verifies two debits by one worker across rejection, cancellation and transfer.
func Test_L3B_BudgetLate(t *testing.T) {
	for _, phase := range []string{"generation", "first check", "last check", "reservation", "cancel generation", "cancel before", "cancel after", "success"} {
		t.Run(phase, func(t *testing.T) { checkLateBudget(t, phase) })
	}
}

func checkLateBudget(t *testing.T, phase string) {
	t.Helper()
	const name = "takeover"
	vip := netip.MustParseAddr("192.0.2.20")
	local := netip.MustParseAddr("203.0.113.2")
	peer := netip.MustParseAddr("203.0.113.1")
	protocol := layers.IPProtocolUDP
	dataplane, _, _ := reverseDeliveryPipeline(t, sessionConfig(), vip, protocol)
	instance := dataplane.Instance()
	// Remove the unversioned fixture before attaching the RPC publisher.
	require.NoError(t, dataplane.UpdateFunction(cpconfig.FunctionConfig{Name: "test", Chains: []cpconfig.FunctionChainConfig{{Weight: 1, Chain: cpconfig.ChainConfig{Name: "test"}}}}))
	require.NoError(t, cpconfig.DeleteModule(instance, "unrdup", "reverse", cpconfig.WithDelivery(dataplane.Deliver)))
	attach := func(deliver cpconfig.Deliver) *unrdup.UnrdupService {
		t.Helper()
		owner, err := agent.Attach(instance, "unrdup", 16<<20)
		require.NoError(t, err)
		return unrdup.NewUnrdupService(unrdup.NewBackend(owner, cpconfig.WithDelivery(deliver)))
	}
	previous := attach(dataplane.Deliver)
	config := pb.ConfigObject(&unrdupconfig.Config{
		SourceV4: xnetip.MustParseNetwork4("203.0.113.2/32"),
		Services: []unrdupconfig.Service{{
			Incarnation:       [32]byte{7},
			ModuleIncarnation: [32]byte{4},
			VIP:               vip,
			Peers:             []netip.Addr{peer},
			Locals:            []netip.Addr{local},
			Ingress:           "port0",
			FanoutRate:        1,
			FanoutBurst:       3,
			Endpoints:         []unrdupconfig.Endpoint{{Port: 443, Proto: uint8(protocol), VSIncarnation: [32]byte{5}}},
		}},
	})
	created, err := budgetRPC(t.Context(), previous.UpdateConfig, pb.GetRootAsUpdateConfigRequest, (*pb.UpdateConfigResponse).UnPack, &pb.UpdateConfigRequestT{Name: name, Config: config})
	require.NoError(t, err)
	// Reuse the published VS and sink, replacing only the distributor position.
	require.NoError(t, dataplane.UpdateFunction(cpconfig.FunctionConfig{
		Name: "test",
		Chains: []cpconfig.FunctionChainConfig{{
			Weight: 1,
			Chain: cpconfig.ChainConfig{Name: "test", Modules: []cpconfig.ChainModuleConfig{
				{Type: "unrdup", Name: name},
				{Type: "l3b", Name: "test"},
				{Type: "forward", Name: "sink"},
			}},
		}},
	}))
	reader, err := instance.Pin()
	require.NoError(t, err)
	defer reader.Release()
	old := (*layout.UnrdupModuleConfig)(unsafe.Pointer(reader.LookupModule("unrdup", name)))
	require.NotNil(t, old)
	bucket := old.Services.Get()
	require.NotNil(t, bucket)
	start := bucket.LastMs
	_, message := reverseICMPFrames(t, netip.MustParseAddr("198.51.100.7"), vip, netip.MustParseAddr("203.0.113.9"), protocol, 53001, 443)
	clone := reverseICMPClone(t, message, local, peer)
	spend := func(now uint64) {
		t.Helper()
		result, err := dataplane.TimedSegmentedRound(0, 0, []uint64{now, now}, nil, [][]byte{message})
		require.NoError(t, err)
		require.Equal(t, [][]byte{clone}, result.Output)
	}
	read := func(service *unrdup.UnrdupService, revision []byte, policy *pb.ConfigT) *pb.BudgetT {
		t.Helper()
		response, err := budgetRPC(t.Context(), service.ShowConfig, pb.GetRootAsShowConfigRequest, (*pb.ShowConfigResponse).UnPack, &pb.ShowConfigRequestT{Name: name})
		require.NoError(t, err)
		require.Equal(t, revision, response.Revision)
		require.True(t, fb.Equal(policy, response.Config))
		require.True(t, response.Observed.Adopted)
		require.Len(t, response.Observed.Budgets, 1)
		budget := response.Observed.Budgets[0]
		require.True(t, fb.Equal(policy.Services[0].Vip, budget.Vip))
		require.True(t, budget.Available)
		require.True(t, budget.FanoutReady)
		require.NotNil(t, budget.CreditMilli)
		require.NotNil(t, budget.LastMs)
		return budget
	}
	spend(start)
	before := read(previous, created.Revision, config)
	require.EqualValues(t, 2000, *before.CreditMilli)
	if phase == "takeover" {
		var deliveries int
		var fenced bool
		current := attach(dataplane.BeforeSwitch(func(*layout.DpConfig, *layout.CpConfigGen) {
			deliveries++
			fenced = bucket.Active == 0 && bucket.Locked == 0
		}))
		require.True(t, fb.Equal(before, read(current, created.Revision, config)))
		updated := fb.Clone(config, pb.GetRootAsConfig)
		updated.Services[0].FanoutRate = 5
		updated.Services[0].FanoutBurst = 8
		request := &pb.UpdateConfigRequestT{Name: name, Config: updated, ExpectedRevision: created.Revision}
		_, err = budgetRPC(t.Context(), previous.UpdateConfig, pb.GetRootAsUpdateConfigRequest, (*pb.UpdateConfigResponse).UnPack, request)
		require.Equal(t, codes.Unavailable, status.Code(err))
		require.Same(t, reader.Gen, instance.Cp.CpConfigGen.Load())

		// The new publisher must not transfer its earlier read of two tokens.
		spend(start)
		require.EqualValues(t, 1000, bucket.Credit)
		require.Equal(t, start, bucket.LastMs)
		accepted, err := budgetRPC(t.Context(), current.UpdateConfig, pb.GetRootAsUpdateConfigRequest, (*pb.UpdateConfigResponse).UnPack, request)
		require.NoError(t, err)
		require.Equal(t, 1, deliveries)
		require.True(t, fenced, "old reservations must stop before worker delivery")
		require.NotEqual(t, created.Revision, accepted.Revision)
		carried := read(current, accepted.Revision, updated)
		transition := *carried.LastMs
		require.GreaterOrEqual(t, transition, start)
		// The old rate earns one thousandth per millisecond, capped at three.
		credit := min(uint64(3000), 1000+(transition-start))
		if credit == 3000 {
			credit = 8000
		}
		require.Equal(t, credit, *carried.CreditMilli)
		installed := instance.Cp.CpConfigGen.Load()
		require.NotSame(t, reader.Gen, installed)
		_, err = budgetRPC(t.Context(), current.UpdateConfig, pb.GetRootAsUpdateConfigRequest, (*pb.UpdateConfigResponse).UnPack, request)
		require.Equal(t, codes.Aborted, status.Code(err))
		_, err = budgetRPC(t.Context(), current.DeleteConfig, pb.GetRootAsDeleteConfigRequest, (*pb.DeleteConfigResponse).UnPack, &pb.DeleteConfigRequestT{
			Name:             name,
			ExpectedRevision: created.Revision,
		})
		require.Equal(t, codes.Aborted, status.Code(err))
		require.Equal(t, 1, deliveries)
		require.Same(t, installed, instance.Cp.CpConfigGen.Load())
		require.True(t, fb.Equal(carried, read(current, accepted.Revision, updated)))
		spend(transition)
		after := read(current, accepted.Revision, updated)
		require.Equal(t, credit-1000, *after.CreditMilli)
		require.Same(t, &old.CpModule, reader.LookupModule("unrdup", name))
		require.Equal(t, created.Revision, old.Revision[:])
		require.Zero(t, bucket.Active)
		require.Zero(t, bucket.Locked)
		require.EqualValues(t, 1000, bucket.Credit)
		require.Equal(t, start, bucket.LastMs)
		reader.Release()
		require.True(t, fb.Equal(after, read(current, accepted.Revision, updated)))
		// A further 200 ms at the new rate funds exactly one more attempt.
		spend(transition + 200)
		latest, err := instance.Pin()
		require.NoError(t, err)
		defer latest.Release()
		active := (*layout.UnrdupModuleConfig)(unsafe.Pointer(latest.LookupModule("unrdup", name)))
		require.NotNil(t, active)
		remaining := active.Services.Get()
		require.NotNil(t, remaining)
		require.Equal(t, transition+200, remaining.LastMs)
		require.Equal(t, credit-1000, remaining.Credit)
		return
	}

	owner, err := agent.Attach(instance, "unrdup", 16<<20)
	require.NoError(t, err)
	bounded, stop := context.WithTimeout(t.Context(), 5*time.Second)
	defer stop()
	ctx, cancel := context.WithCancel(bounded)
	defer cancel()
	built, resume := make(chan struct{}), make(chan struct{})
	refused := status.Error(codes.Unavailable, "test refusal at "+phase)
	var debit, balance uint64
	var candidate *layout.CpConfigGen
	var checks int
	var proposed, reserved, installed, published, released, delivered bool
	oldFree := func() bool {
		return atomic.LoadUint32(&bucket.Locked) == 0 && bucket.Active == 1 && instance.Cp.CpConfigGen.Load() == reader.Gen
	}
	check := func(point string) cpconfig.UpdateOption {
		return cpconfig.WithInstallCheck(func() error {
			if oldFree() && bucket.LastMs == debit && bucket.Credit == balance {
				checks++
			}
			if phase == point {
				return refused
			}
			return nil
		})
	}
	deliver := dataplane.BeforeSwitch(func(_ *layout.DpConfig, generation *layout.CpConfigGen) {
		delivered = published && released && generation == candidate && bucket.Active == 0 && atomic.LoadUint32(&bucket.Locked) == 0
		if phase == "cancel after" {
			cancel()
		}
	})
	current := unrdup.NewUnrdupService(unrdup.NewBackend(owner,
		cpconfig.WithGenerationCheck(func(previous, next *layout.CpConfigGen) error {
			if previous == reader.Gen && oldFree() {
				candidate = next
			}
			close(built)
			select {
			case <-resume:
			case <-bounded.Done():
				return bounded.Err()
			}
			if phase == "generation" {
				return refused
			}
			return nil
		}),
		check("first check"), check("last check"),
		cpconfig.WithInstallReservation(func() error {
			reserved = oldFree() && checks == 2
			if phase == "cancel before" {
				cancel()
			}
			if phase == "reservation" {
				return refused
			}
			return nil
		}, func() {
			released = atomic.LoadUint32(&bucket.Locked) == 0 && (published && bucket.Active == 0 || !published && bucket.Active == 1)
		}),
		cpconfig.WithInstall(func() {
			installed = reserved && instance.Cp.CpConfigGen.Load() == reader.Gen && atomic.LoadUint32(&bucket.Locked) == 1 && bucket.Active == 1
		}),
		cpconfig.WithPublished(func() {
			published = installed && instance.Cp.CpConfigGen.Load() == candidate && atomic.LoadUint32(&bucket.Locked) == 1 && bucket.Active == 1
		}),
		cpconfig.WithDelivery(func(dp *layout.DpConfig, generation *layout.CpConfigGen) error {
			proposed = true
			return deliver(dp, generation)
		}),
	))
	updated := fb.Clone(config, pb.GetRootAsConfig)
	updated.Services[0].FanoutRate, updated.Services[0].FanoutBurst = 5, 8
	request := &pb.UpdateConfigRequestT{Name: name, Config: updated, ExpectedRevision: created.Revision}
	var result *pb.UpdateConfigResponseT
	var failure error
	done := make(chan struct{})
	go func() {
		defer close(done)
		result, failure = budgetRPC(ctx, current.UpdateConfig, pb.GetRootAsUpdateConfigRequest, (*pb.UpdateConfigResponse).UnPack, request)
	}()
	defer func() {
		stop()
		<-done
	}()
	select {
	case <-built:
	case <-done:
		t.Fatalf("generation check not reached: %v", failure)
	case <-bounded.Done():
		t.Fatal(bounded.Err())
	}
	require.NotNil(t, candidate)
	require.NotSame(t, reader.Gen, candidate)
	require.True(t, oldFree())
	// Give each accrual interval a nonzero length to expose double counting.
	after := func(previous uint64) uint64 {
		t.Helper()
		for {
			now, err := objectshm.MonotonicMillis()
			require.NoError(t, err)
			if now > previous {
				return now
			}
			require.NoError(t, bounded.Err())
			time.Sleep(time.Millisecond)
		}
	}
	debit = after(start)
	spend(debit)
	// Refill caps at the configured burst.
	balance = min(uint64(3000), 2000+(debit-start)) - 1000
	require.Equal(t, balance, bucket.Credit)
	require.Equal(t, debit, bucket.LastMs)
	after(debit)
	if phase == "cancel generation" {
		cancel()
	}
	close(resume)
	<-done
	require.NoError(t, bounded.Err())
	require.Zero(t, atomic.LoadUint32(&bucket.Locked))
	require.Equal(t, balance, bucket.Credit)
	require.Equal(t, debit, bucket.LastMs)
	wantChecks := 2
	if phase == "generation" || phase == "cancel generation" {
		require.False(t, proposed)
		wantChecks = 0
	} else if phase == "first check" {
		wantChecks = 1
	}
	require.Equal(t, wantChecks, checks)
	require.Equal(t, phase == "reservation" || phase == "cancel before" || phase == "cancel after" || phase == "success", reserved)
	require.Equal(t, reserved, released)
	if phase != "success" && phase != "cancel after" {
		if phase == "cancel before" || phase == "cancel generation" {
			require.Equal(t, codes.Canceled, status.Code(failure), "%v", failure)
		} else {
			require.ErrorIs(t, failure, refused)
		}
		require.Nil(t, result)
		require.False(t, installed || published || delivered)
		require.True(t, oldFree())
		retained := read(current, created.Revision, config)
		require.Equal(t, balance, *retained.CreditMilli)
		require.Equal(t, debit, *retained.LastMs)
		spend(debit)
		require.Equal(t, balance-1000, bucket.Credit)
		return
	}
	require.NoError(t, failure)
	require.True(t, installed && published && delivered)
	if phase == "cancel after" {
		require.ErrorIs(t, ctx.Err(), context.Canceled)
	}
	require.NotEqual(t, created.Revision, result.Revision)
	carried := read(current, result.Revision, updated)
	transition := *carried.LastMs
	require.Greater(t, transition, debit)
	credit := min(uint64(3000), balance+(transition-debit))
	if credit == 3000 {
		credit = 8000
	}
	require.Equal(t, credit, *carried.CreditMilli)
	spend(transition)
	require.Equal(t, credit-1000, *read(current, result.Revision, updated).CreditMilli)
}

func budgetRPC[Req, Resp, T any](ctx context.Context, call func(context.Context, *Req) (*xgrpc.FlatBuffer[Resp], error), root func([]byte, flatbuffers.UOffsetT) *Req, unpack func(*Resp) *T, request fb.Packable) (*T, error) {
	response, err := call(ctx, root(fb.Pack(request), 0))
	if err != nil {
		return nil, err
	}
	codec := encoding.GetCodecV2(xgrpc.FlatBuffersName)
	body, err := codec.Marshal(response)
	if err != nil {
		return nil, err
	}
	defer body.Free()
	view := new(Resp)
	if err := codec.Unmarshal(body, view); err != nil {
		return nil, err
	}
	return unpack(view), nil
}
