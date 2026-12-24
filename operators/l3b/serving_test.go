package l3boperator_test

import (
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type servingClient struct {
	pb.L3BServiceClient
	t       *testing.T
	target  op.ServingTarget
	fault   string
	modules int
	virtual int
}

func (m *servingClient) GetModuleConfigStatus(_ context.Context, req *pb.GetModuleConfigStatusRequest, _ ...grpc.CallOption) (*pb.GetModuleConfigStatusResponse, error) {
	require.Equal(m.t, m.target.Module.Name, req.Name)
	if m.fault == "echo pages" {
		m.modules++
		page := &pb.PublicationStatusPage{
			Object: m.target.Module, AcceptedToken: m.target.ModuleToken, TargetPublication: m.target.Publication,
			Adoption: pb.Adoption_ADOPTION_NOT_APPLICABLE,
			End:      &pb.PageEnd{Complete: m.modules == 4097},
		}
		if !page.End.Complete {
			page.End.NextCursor = []byte(strconv.Itoa(m.modules))
		}
		return &pb.GetModuleConfigStatusResponse{Page: page}, nil
	}
	idx := m.modules % 2
	m.modules++
	require.Equal(m.t, []string{"", "workers"}[idx], string(req.Cursor))
	p := &pb.PublicationStatusPage{
		Object:            m.target.Module,
		AcceptedToken:     m.target.ModuleToken,
		TargetPublication: m.target.Publication,
		Cohort:            []byte("cohort"),
		Adoption:          pb.Adoption_ADOPTION_ADOPTED,
		Workers: []*pb.WorkerStatus{{
			WorkerId:    []byte{byte(idx + 1)},
			Adoption:    pb.Adoption_ADOPTION_ADOPTED,
			Publication: m.target.Publication,
		}},
		End: &pb.PageEnd{Complete: true},
	}
	if idx == 0 {
		p.End = &pb.PageEnd{NextCursor: []byte("workers")}
	} else {
		switch m.fault {
		case "mixed module":
			p.TargetPublication = []byte("other")
			p.Workers[0].Publication = p.TargetPublication
		case "worker duplicate":
			p.Workers[0].WorkerId = []byte{1}
		case "missing end":
			p.End = nil
		case "new cohort":
			if m.modules == 4 {
				p.Cohort = []byte("replacement")
			}
		}
	}
	return &pb.GetModuleConfigStatusResponse{Page: p}, nil
}

func (m *servingClient) GetVirtualServiceStatus(_ context.Context, req *pb.GetVirtualServiceStatusRequest, _ ...grpc.CallOption) (*pb.GetVirtualServiceStatusResponse, error) {
	v := m.target.Services[0]
	require.Equal(m.t, v.Ref.Name, req.Name)
	require.Equal(m.t, v.Ref.Incarnation, req.Incarnation)
	page := m.virtual
	m.virtual++
	if page == 0 {
		require.Empty(m.t, req.Cursor)
	} else {
		require.Equal(m.t, strconv.Itoa(page), string(req.Cursor))
	}
	idx := page
	if m.fault == "counters first" {
		idx--
	}
	require.Less(m.t, idx, len(v.Reals))
	pub := m.target.Publication
	if idx == 1 && m.fault == "mixed VS" {
		pub = []byte("other")
	}
	s := &pb.VsRuntime{Publication: pub, HealthActivationId: v.Activation, Wlc: &pb.WlcStatus{Mode: v.Scheduler}}
	for _, scope := range []pb.ReadinessScope{
		pb.ReadinessScope_READINESS_SCOPE_SELECTION,
		pb.ReadinessScope_READINESS_SCOPE_SESSION,
		pb.ReadinessScope_READINESS_SCOPE_PUBLICATION,
		pb.ReadinessScope_READINESS_SCOPE_SERVING,
	} {
		s.Readiness = append(s.Readiness, &pb.ReadinessGroup{
			Scope:        scope,
			Availability: pb.Availability_AVAILABILITY_AVAILABLE,
			Ready:        new(true),
			Provenance:   pub,
		})
	}
	if v.Scheduler == pb.Scheduler_SCHEDULER_WLC {
		result := s.Wlc
		result.Availability = pb.Availability_AVAILABILITY_AVAILABLE
		result.Applicable = new(true)
		result.Adoption = pb.Adoption_ADOPTION_ADOPTED
		result.Cohort = []byte("cohort")
		result.Freshness = pb.WlcFreshness_WLC_FRESHNESS_FRESH
		result.SampleId = []byte("sample")
		result.InputPublication = []byte("input")
		result.ResultPublication = []byte("result")
		s.Readiness = append(s.Readiness, &pb.ReadinessGroup{
			Scope: pb.ReadinessScope_READINESS_SCOPE_WLC, Availability: pb.Availability_AVAILABILITY_AVAILABLE,
			Ready: new(true), Provenance: pub,
		})
		switch m.fault {
		case "equal weights":
			result.ConfirmationId = []byte("confirmed")
		case "retained weights":
			result.Freshness = pb.WlcFreshness_WLC_FRESHNESS_DEGRADED
		case "fallback despite ready":
			result.Freshness = pb.WlcFreshness_WLC_FRESHNESS_FALLBACK
		case "missing freshness":
			result.Freshness = pb.WlcFreshness_WLC_FRESHNESS_UNSPECIFIED
		}
	}
	if idx < 0 {
		return &pb.GetVirtualServiceStatusResponse{Page: &pb.VsStatusPage{
			Vs: v.Ref, Parent: v.Parent, AcceptedToken: v.Token, VsState: s,
			End: &pb.PageEnd{NextCursor: []byte("1")},
		}}, nil
	}
	p := &pb.VsStatusPage{
		Vs:            v.Ref,
		Parent:        v.Parent,
		AcceptedToken: v.Token,
		VsState:       s,
		Reals: []*pb.RealRuntime{{
			Real:             v.Reals[idx],
			AdminEnabled:     true,
			Health:           pb.Availability_AVAILABILITY_AVAILABLE,
			HealthEligible:   new(idx == 1),
			EffectiveEnabled: new(idx == 1),
			SelectorWeight:   new(uint32(idx)),
			Publication:      pub,
		}},
		End: &pb.PageEnd{NextCursor: []byte(strconv.Itoa(page + 1))},
	}
	if idx == len(v.Reals)-1 {
		p.End = &pb.PageEnd{Complete: true}
	}
	if idx == 1 {
		p.Reals[0].DeadlineMs = new(uint64(42))
		switch m.fault {
		case "cursor loop":
			p.End = &pb.PageEnd{NextCursor: req.Cursor}
		case "missing Ready":
			s.Readiness[3].Ready = nil
		case "missing real":
			p.Reals = nil
		case "expired":
			p.Reals[0].DeadlineMs = new(uint64(41))
		case "missing sample":
			s.Wlc.SampleId = nil
		case "missing input":
			s.Wlc.InputPublication = nil
		case "missing result":
			s.Wlc.ResultPublication = nil
		case "changed input":
			s.Wlc.InputPublication = []byte("other")
		case "changed result":
			s.Wlc.ResultPublication = []byte("other")
		case "confirmation between pages":
			s.Wlc.SampleId = []byte("next sample")
			s.Wlc.ConfirmationId = []byte("confirmed")
		}
	}
	return &pb.GetVirtualServiceStatusResponse{Page: p}, nil
}

// Test_CheckServing_WLC verifies that every page identifies the applied sample
// even when a newer unrelated publication is current.
func Test_CheckServing_WLC(t *testing.T) {
	for _, tc := range []struct {
		name  string
		ready bool
	}{
		{"new weights without confirmation", true},
		{"equal weights", true},
		{"retained weights", true},
		{"confirmation between pages", true},
		{"changed input", false},
		{"changed result", false},
		{"missing sample", false},
		{"missing input", false},
		{"missing result", false},
		{"missing freshness", false},
		{"fallback despite ready", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			target := servingFixture()
			target.Services[0].Scheduler = pb.Scheduler_SCHEDULER_WLC
			client := &servingClient{t: t, target: target, fault: tc.name}
			until, err := op.CheckServing(t.Context(), client, target, func() uint64 { return 41 })
			if tc.ready {
				require.NoError(t, err)
				require.EqualValues(t, 42, until)
			} else {
				require.ErrorIs(t, err, op.ErrIncomplete)
				require.Zero(t, until)
			}
		})
	}
}

// Test_CheckServing_SingleRecordPages verifies that the final real is checked
// even when the server returns more than 4096 pages.
func Test_CheckServing_SingleRecordPages(t *testing.T) {
	target := servingFixture()
	for idx := 2; idx < 4097; idx++ {
		target.Services[0].Reals = append(target.Services[0].Reals, &pb.RealRef{
			Key:         &pb.RealKey{DestinationAddress: []byte{10, 0, byte(idx >> 8), byte(idx)}},
			Incarnation: []byte(strconv.Itoa(idx)),
		})
	}
	client := &servingClient{t: t, target: target, fault: "counters first"}
	_, err := op.CheckServing(t.Context(), client, target, func() uint64 { return 41 })
	require.NoError(t, err)
	require.Equal(t, 4098, client.virtual)
}

func Test_ReadDetached_EchoPages(t *testing.T) {
	target := servingFixture()
	client := &servingClient{t: t, target: target, fault: "echo pages"}
	require.NoError(t, target.ReadDetached(t.Context(), client, nil))
	require.Equal(t, 4097, client.modules)
}

func servingFixture() op.ServingTarget {
	ref := func(name string) *pb.ObjectRef {
		return &pb.ObjectRef{Name: name, Incarnation: []byte(name)}
	}
	return op.ServingTarget{
		Module:      ref("module"),
		ModuleToken: []byte("mt"),
		Publication: []byte("p"),
		Services: []op.ServingVS{{
			Ref:        ref("vs"),
			Parent:     ref("service"),
			Token:      []byte("vt"),
			Activation: []byte("activation"),
			Scheduler:  pb.Scheduler_SCHEDULER_HASH,
			Reals: []*pb.RealRef{
				{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, 1}}, Incarnation: []byte("a")},
				{Key: &pb.RealKey{DestinationAddress: []byte{192, 0, 2, 2}}, Incarnation: []byte("b")},
			},
		}},
	}
}

func TestCheckServingPolicyDeadline(t *testing.T) {
	target := servingFixture()
	now := uint64(41)
	target.CheckPolicy = func(op.ServingTarget, map[string]bool, []byte) error {
		now = 42
		return nil
	}
	client := &servingClient{t: t, target: target, fault: "valid"}
	deadline, err := op.CheckServing(t.Context(), client, target, func() uint64 { return now })
	require.ErrorIs(t, err, op.ErrIncomplete)
	require.Zero(t, deadline)
}

func TestCheckServingPages(t *testing.T) {
	target := servingFixture()
	for _, fault := range []string{"valid", "mixed module", "mixed VS", "new cohort", "worker duplicate", "missing end", "cursor loop", "missing Ready", "missing real", "expired"} {
		t.Run(fault, func(t *testing.T) {
			client := &servingClient{t: t, target: target, fault: fault}
			deadline, err := op.CheckServing(t.Context(), client, target, func() uint64 { return 41 })
			if fault != "valid" {
				require.ErrorIs(t, err, op.ErrIncomplete)
				require.Zero(t, deadline)
				return
			}
			require.NoError(t, err)
			require.EqualValues(t, 42, deadline)
			require.Equal(t, 4, client.modules)
			require.Equal(t, 2, client.virtual)
		})
	}
}
