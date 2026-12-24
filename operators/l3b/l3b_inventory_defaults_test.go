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
	"google.golang.org/protobuf/proto"

	l3b "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type inventoryChanges struct {
	pb.L3BServiceClient
	operations []string
	tokens     [][]byte
}

func (m *inventoryChanges) UpdateRealServerWeight(ctx context.Context, request *pb.UpdateRealServerWeightRequest, options ...grpc.CallOption) (*pb.UpdateRealServerWeightResponse, error) {
	m.operations = append(m.operations, "weight")
	result, err := m.L3BServiceClient.UpdateRealServerWeight(ctx, request, options...)
	if err == nil {
		m.tokens = append(m.tokens, result.Accepted.Token)
	}
	return result, err
}

func (m *inventoryChanges) UpdateVirtualService(ctx context.Context, request *pb.UpdateVirtualServiceRequest, options ...grpc.CallOption) (*pb.UpdateVirtualServiceResponse, error) {
	m.operations = append(m.operations, "replace")
	m.tokens = append(m.tokens, request.ExpectedToken)
	return m.L3BServiceClient.UpdateVirtualService(ctx, request, options...)
}

// Test_Gateway_L3BInventoryDefaults verifies that removing TCP overrides
// restores policy values and reducing the selector reservation retains the real.
func Test_Gateway_L3BInventoryDefaults(t *testing.T) {
	for _, tc := range []struct {
		name, overrides string
		initial         [3]uint32
		shrink          bool
	}{
		{"remove explicit SYN timeout", "tcp_syn: 123", [3]uint32{123, 22000, 33000}, false},
		{"remove immediate SYN expiry", "tcp_syn: 0", [3]uint32{0, 22000, 33000}, false},
		{"remove common TCP timeout", "tcp: 457", [3]uint32{457, 457, 457}, false},
		{"reduce WLC to one HASH real", "", [3]uint32{11000, 22000, 33000}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			fixture := inventoryWithPolicy(t, false, &l3b.TCPTimeoutConfig{
				TCP: new(uint32(22000)), Syn: new(uint32(11000)), TimeWait: new(uint32(33000)),
			})
			client := &inventoryChanges{L3BServiceClient: fixture.client}
			pass := func() {
				t.Helper()
				fixture.config.Owner++
				require.NoError(t, runInventoryFixture(fixture.ctx, fixture.config, client))
			}
			publish := func(version uint64) {
				t.Helper()
				scheduler, weight, second, settings := "hash", 100, "", ""
				if version == 1 && tc.shrink {
					scheduler, weight = "wlc", 171
					second = "      - {address: 192.0.2.1, weight: 31, enabled: true, quorum_weight: 1}\n"
				} else if version == 1 {
					settings = "    session_timeouts: {" + tc.overrides + "}\n"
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
    scheduler: %s
    source_base_ipv4: 10.0.0.1
    initial_session_slots: 64
    max_session_slots: 1024
%s    reals:
      - {address: 192.0.2.2, weight: %d, enabled: true, quorum_weight: 2}
%s`, version, scheduler, settings, weight, second)
				path := fixture.config.Services
				require.NoError(t, os.WriteFile(path+".source", body, 0600))
				require.NoError(t, op.PublishServicesSnapshot(path, path+".source", version-1, version, sha256.Sum256(body)))
			}
			read := func(want [3]uint32, scheduler pb.Scheduler, count int, weight uint32) (*pb.SnapshotPage, *pb.RealRef) {
				t.Helper()
				page := fixture.read("A1")
				service, slots, states, err := pb.DecodeVirtualServiceExport(page.Chunk)
				require.NoError(t, err)
				require.EqualValues(t, 64, slots)
				require.Equal(t, scheduler, service.GetScheduler())
				values := service.GetSessionTimeouts()
				require.NotNil(t, values)
				for idx, field := range []*uint32{values.TcpSyn, values.TcpEstablished, values.TcpTimeWait} {
					if field == nil {
						field = values.Tcp
					}
					require.Equal(t, &want[idx], field, "TCP class %d", idx)
				}
				require.Len(t, states, count)
				for _, state := range states {
					require.Equal(t, new(true), state.AdminEnabled)
					if proto.Equal(state.Real.Key, service.Reals.GetMembers()[0].Key) {
						require.Equal(t, weight, state.ConfiguredWeight)
						return page, state.Real
					}
				}
				t.Fatal("surviving real missing")
				return nil, nil
			}
			publication := func() []byte {
				t.Helper()
				result, err := fixture.client.GetModuleConfigStatus(fixture.ctx, &pb.GetModuleConfigStatusRequest{Name: "test"})
				require.NoError(t, err)
				require.NotEmpty(t, result.GetPage().GetTargetPublication())
				return result.Page.TargetPublication
			}
			publish(1)
			pass()
			scheduler, count, weight := pb.Scheduler_SCHEDULER_HASH, 1, uint32(100)
			if tc.shrink {
				scheduler, count, weight = pb.Scheduler_SCHEDULER_WLC, 2, 171
			}
			before, survivor := read(tc.initial, scheduler, count, weight)
			previous := publication()
			client.operations, client.tokens = nil, nil
			publish(2)
			pass()
			after, remaining := read([3]uint32{11000, 22000, 33000}, pb.Scheduler_SCHEDULER_HASH, 1, 100)
			require.True(t, proto.Equal(survivor, remaining))
			require.Equal(t, before.Accepted.Incarnation, after.Accepted.Incarnation)
			require.NotEqual(t, before.Accepted.Token, after.Accepted.Token)
			if tc.shrink {
				require.Equal(t, []string{"weight", "replace"}, client.operations)
				require.Len(t, client.tokens, 2)
				require.NotEqual(t, before.Accepted.Token, client.tokens[0])
				require.Equal(t, client.tokens[0], client.tokens[1])
			} else {
				require.Equal(t, []string{"replace"}, client.operations)
			}
			current := publication()
			require.NotEqual(t, previous, current)
			pass()
			require.True(t, proto.Equal(after, fixture.read("A1")))
			require.Equal(t, current, publication())
		})
	}
}
