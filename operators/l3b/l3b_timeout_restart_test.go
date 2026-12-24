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

	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type timeoutReplies struct {
	pb.L3BServiceClient
	lose   bool
	lost   *pb.AcceptedVersion
	writes []*pb.UpdateVirtualServiceRequest
}

func (m *timeoutReplies) UpdateVirtualService(ctx context.Context, request *pb.UpdateVirtualServiceRequest, options ...grpc.CallOption) (*pb.UpdateVirtualServiceResponse, error) {
	m.writes = append(m.writes, proto.CloneOf(request))
	result, err := m.L3BServiceClient.UpdateVirtualService(ctx, request, options...)
	if err == nil && m.lose {
		m.lose = false
		m.lost = proto.CloneOf(result.Accepted)
		return nil, status.Error(codes.Unavailable, "lost accepted timeout change")
	}
	return result, err
}

// Test_Gateway_L3BTimeoutRestart verifies that a superseded override cannot
// survive restart after a lost reply. Equal effective values do not republish.
func Test_Gateway_L3BTimeoutRestart(t *testing.T) {
	for _, tc := range []struct {
		name, field string
		value       uint32
		equal       bool
	}{
		{"lost SYN override", "tcp_syn", 0, false},
		{"lost TCP override", "tcp", 457, false},
		{"explicit SYN equals policy", "tcp_syn", 11000, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := inventoryWithPolicy(t, false, &l3b.TCPTimeoutConfig{
				Syn: new(uint32(11000)), TCP: new(uint32(22000)), TimeWait: new(uint32(33000)),
			})
			client := &timeoutReplies{L3BServiceClient: fixture.client}
			pass := func() error {
				fixture.config.Owner++
				return runInventoryFixture(fixture.ctx, fixture.config, client)
			}
			var version uint64
			publish := func(explicit bool) {
				t.Helper()
				version++
				settings := ""
				if explicit {
					settings = fmt.Sprintf("    session_timeouts: {%s: %d}\n", tc.field, tc.value)
				}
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
    scheduler: hash
    source_base_ipv4: 10.0.0.1
    initial_session_slots: 64
    max_session_slots: 1024
%s    reals:
      - {address: 192.0.2.2, weight: 7, enabled: true, quorum_weight: 2}
`, version, settings)
				path := fixture.config.Services
				require.NoError(t, os.WriteFile(path+".source", body, 0600))
				require.NoError(t, op.PublishServicesSnapshot(path, path+".source", version-1, version, sha256.Sum256(body)))
			}
			publication := func() []byte {
				t.Helper()
				result, err := fixture.client.GetModuleConfigStatus(fixture.ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
				require.NoError(t, err)
				require.NotEmpty(t, result.Page.TargetPublication)
				return result.Page.TargetPublication
			}
			publish(tc.equal)
			require.NoError(t, pass())
			original := fixture.read("A1")
			initial, _, _, err := pb.DecodeVirtualServiceExport(original.Chunk)
			require.NoError(t, err)
			require.Equal(t, new(uint32(11000)), initial.SessionTimeouts.TcpSyn)
			require.Equal(t, new(uint32(22000)), initial.SessionTimeouts.TcpEstablished)
			require.Equal(t, new(uint32(33000)), initial.SessionTimeouts.TcpTimeWait)
			previous := publication()
			actual := original
			if !tc.equal {
				publish(true)
				client.lose = true
				require.Equal(t, codes.Unavailable, status.Code(pass()))
				actual = fixture.read("A1")
				require.True(t, proto.Equal(client.lost, actual.Accepted))
				require.NotEqual(t, original.Accepted.Token, actual.Accepted.Token)
				require.NotEqual(t, original.Chunk, actual.Chunk)
				require.NotEqual(t, previous, publication())
				previous = publication()
			}
			// Supersede the unacknowledged desired value before any retry.
			publish(false)
			client.writes = nil
			require.NoError(t, pass())
			restored := fixture.read("A1")
			require.Equal(t, original.Chunk, restored.Chunk)
			require.Equal(t, original.Accepted.Incarnation, restored.Accepted.Incarnation)
			current := publication()
			if tc.equal {
				require.True(t, proto.Equal(original.Accepted, restored.Accepted))
				require.Equal(t, previous, current)
			} else {
				require.Len(t, client.writes, 1)
				require.Equal(t, actual.Accepted.Token, client.writes[0].ExpectedToken)
				require.NotEqual(t, actual.Accepted.Token, restored.Accepted.Token)
				require.NotEqual(t, original.Accepted.Token, restored.Accepted.Token)
				require.NotEqual(t, previous, current)
			}
			client.writes = nil
			require.NoError(t, pass())
			require.Empty(t, client.writes)
			require.True(t, proto.Equal(restored, fixture.read("A1")))
			require.Equal(t, current, publication())
		})
	}
}
