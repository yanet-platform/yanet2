//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type wrrTransition struct {
	pb.L3BServiceClient
	before func(string, []byte)
	after  func(*pb.AcceptedVersion)
	read   *pb.AcceptedVersion
	lose   int
}

func (m *wrrTransition) GetVirtualService(ctx context.Context, request *pb.GetVirtualServiceRequest, options ...grpc.CallOption) (*pb.GetVirtualServiceResponse, error) {
	result, err := m.L3BServiceClient.GetVirtualService(ctx, request, options...)
	if request.Name == "A1" && result.GetPage().GetComplete() {
		m.read = result.Page.Accepted
	}
	return result, err
}

func (m *wrrTransition) UpdateVirtualService(ctx context.Context, request *pb.UpdateVirtualServiceRequest, options ...grpc.CallOption) (*pb.UpdateVirtualServiceResponse, error) {
	m.before("replace", request.ExpectedToken)
	result, err := m.L3BServiceClient.UpdateVirtualService(ctx, request, options...)
	if err == nil {
		m.after(result.Accepted)
	}
	return result, err
}

func (m *wrrTransition) UpdateRealServerWeight(ctx context.Context, request *pb.UpdateRealServerWeightRequest, options ...grpc.CallOption) (*pb.UpdateRealServerWeightResponse, error) {
	m.before("weight", request.ExpectedToken)
	result, err := m.L3BServiceClient.UpdateRealServerWeight(ctx, request, options...)
	if err == nil {
		m.after(result.Accepted)
		if m.lose > 0 {
			m.lose--
			if m.lose == 0 {
				return nil, status.Error(codes.Unavailable, "lost accepted weight update")
			}
		}
	}
	return result, err
}

func (m *wrrTransition) UpdateRealServerState(ctx context.Context, request *pb.UpdateRealServerStateRequest, options ...grpc.CallOption) (*pb.UpdateRealServerStateResponse, error) {
	m.before("enable", request.ExpectedToken)
	result, err := m.L3BServiceClient.UpdateRealServerState(ctx, request, options...)
	if err == nil {
		m.after(result.Accepted)
	}
	return result, err
}

// Test_Gateway_L3BWRRTransition keeps a disabled survivor at its new weight
// before enabling it, including when a committed weight reply is lost.
func Test_Gateway_L3BWRRTransition(t *testing.T) {
	for _, tc := range []struct {
		name     string
		retained uint32
		lose     int
	}{
		{"exact reservation", 200, 0},
		{"one over reservation", 201, 0},
		{"lost vector", 200, 1},
		{"lost reduction", 201, 1},
		{"lost disabled weight", 201, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := newInventoryGateway(t)
			publish := func(version uint64, scheduler string, first, second uint32, enabled bool) {
				t.Helper()
				body := fmt.Appendf(nil, `version: %d
parents: [{name: parent, policy_ref: {source: test, key: allow}}]
services: []
binding_order: {test: [A1]}
modules: {test: {metadata: shared}}
virtual_services:
  A1:
    parent: parent
    vip: 192.0.2.20
    protocol: tcp
    port: 801
    scheduler: %s
    source_base_ipv4: 10.0.0.1
    initial_session_slots: 64
    max_session_slots: 1024
    reals:
      - {address: 192.0.2.2, weight: %d, enabled: true, quorum_weight: 2}
      - {address: 192.0.2.1, weight: %d, enabled: %t, quorum_weight: 1}
`, version, scheduler, first, second, enabled)
				path := fixture.config.Services
				require.NoError(t, os.WriteFile(path+".source", body, 0600))
				require.NoError(t, op.PublishServicesSnapshot(path, path+".source", version-1, version, sha256.Sum256(body)))
			}
			pass := func(client pb.L3BServiceClient) error {
				fixture.config.Owner++
				return runInventoryFixture(fixture.ctx, fixture.config, client)
			}
			publish(1, "wlc", 199, 7, false)
			require.NoError(t, pass(fixture.client))
			initial := fixture.read("A1")
			service, _, states, err := pb.DecodeVirtualServiceExport(initial.Chunk)
			require.NoError(t, err)
			require.Len(t, states, 2)
			require.Len(t, service.Reals.GetMembers(), 2)
			require.Equal(t, []byte{192, 0, 2, 2}, service.Reals.GetMembers()[0].Key.DestinationAddress)
			var refs [2]*pb.RealRef
			for idx, member := range service.Reals.GetMembers() {
				for _, state := range states {
					if proto.Equal(member.Key, state.Real.Key) {
						refs[idx] = state.Real
					}
				}
				require.NotNil(t, refs[idx])
			}
			// The retained weight differs from the descriptor's initial weight.
			setFirst := func(token []byte, weight uint32) (*pb.UpdateRealServerWeightResponse, error) {
				return fixture.client.UpdateRealServerWeight(fixture.ctx, &pb.UpdateRealServerWeightRequest{
					Name: "A1", ExpectedToken: token, Targets: []*pb.SetWeight{{Real: refs[0], Weight: &weight}},
				})
			}
			seeded, err := setFirst(initial.Accepted.Token, tc.retained)
			require.NoError(t, err)
			version := seeded.Accepted
			type step struct {
				operation string
				scheduler pb.Scheduler
				weights   [2]uint32
				enabled   bool
			}
			const wlc, wrr = pb.Scheduler_SCHEDULER_WLC, pb.Scheduler_SCHEDULER_WRR
			check := func(want step) {
				t.Helper()
				page := fixture.read("A1")
				require.True(t, proto.Equal(version, page.Accepted))
				require.Equal(t, initial.Accepted.Incarnation, version.Incarnation)
				descriptor, slots, actual, err := pb.DecodeVirtualServiceExport(page.Chunk)
				require.NoError(t, err)
				require.EqualValues(t, 64, slots)
				require.Equal(t, want.scheduler, descriptor.GetScheduler())
				require.Len(t, actual, 2)
				for idx, ref := range refs {
					found := false
					for _, state := range actual {
						if proto.Equal(ref, state.Real) {
							require.Equal(t, want.weights[idx], state.ConfiguredWeight)
							require.Equal(t, new(idx == 0 || want.enabled), state.AdminEnabled)
							found = true
						}
					}
					require.True(t, found, "missing survivor %v", ref)
				}
			}
			check(step{"seed", wlc, [2]uint32{tc.retained, 7}, false})
			steps := []step{
				{"replace", wrr, [2]uint32{200, 7}, false},
				{"weight", wrr, [2]uint32{169, 31}, false},
				{"enable", wrr, [2]uint32{169, 31}, true},
			}
			if tc.retained > 200 {
				steps[0].weights[0] = 169
				steps = append([]step{{"weight", wlc, [2]uint32{169, 7}, false}}, steps...)
			}
			publish(2, "wrr", 169, 31, true)
			client := &wrrTransition{L3BServiceClient: fixture.client, lose: tc.lose}
			completed := 0
			awaitingFailure := tc.lose != 0
			client.before = func(operation string, token []byte) {
				t.Helper()
				require.False(t, awaitingFailure && client.lose == 0, "write after lost reply: %s", operation)
				require.Less(t, completed, len(steps), "unexpected %s", operation)
				require.Equal(t, steps[completed].operation, operation)
				require.True(t, proto.Equal(version, client.read), "missing readback before %s", operation)
				require.Equal(t, version.Token, token)
				client.read = nil
			}
			client.after = func(accepted *pb.AcceptedVersion) {
				t.Helper()
				require.NotEqual(t, version.Token, accepted.Token)
				version = accepted
				check(steps[completed])
				completed++
			}
			if tc.lose != 0 {
				require.Equal(t, codes.Unavailable, status.Code(pass(client)))
				require.Zero(t, client.lose)
				awaitingFailure = false
				check(steps[completed-1])
				client.read = nil
			}
			require.NoError(t, pass(client))
			require.Equal(t, len(steps), completed)
			final := fixture.read("A1")
			_, err = setFirst(version.Token, 170)
			require.Equal(t, codes.InvalidArgument, status.Code(err))
			require.NoError(t, pass(client))
			require.True(t, proto.Equal(final, fixture.read("A1")))
		})
	}
}
