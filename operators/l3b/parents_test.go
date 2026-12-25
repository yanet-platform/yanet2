package l3boperator_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type parentClient struct {
	*parentRemovalClient
	exists bool
	reads  atomic.Int32
}

func (m *parentClient) GetService(ctx context.Context, request *pb.GetServiceRequest, options ...grpc.CallOption) (*pb.GetServiceResponse, error) {
	m.reads.Add(1)
	if !m.exists {
		return nil, status.Error(codes.NotFound, "missing")
	}
	return m.parentRemovalClient.GetService(ctx, request, options...)
}

func (m *parentClient) PrepareCreate(_ context.Context, request *pb.PrepareCreateRequest, _ ...grpc.CallOption) (*pb.PrepareCreateResponse, error) {
	if request.ResolveIncarnation != nil {
		result := &pb.PrepareCreateResponse{ResolvedIncarnation: request.ResolveIncarnation}
		if m.exists {
			result.CurrentIncarnation = m.version.Incarnation
		}
		return result, nil
	}
	if m.exists || request.GetKind() != pb.Kind_KIND_SERVICE || request.Name != "parent" {
		return nil, op.ErrIncomplete
	}
	return &pb.PrepareCreateResponse{Permit: []byte("permit"), ValidForMs: 300000, PlannedIncarnation: m.version.Incarnation}, nil
}

func (m *parentClient) CreateService(_ context.Context, request *pb.CreateServiceRequest, _ ...grpc.CallOption) (*pb.CreateServiceResponse, error) {
	if m.exists || string(request.Permit) != "permit" || request.Name != "parent" {
		return nil, op.ErrIncomplete
	}
	m.exists = true
	if m.fault == "creation response lost" {
		return nil, status.Error(codes.Unavailable, "outcome unknown")
	}
	return &pb.CreateServiceResponse{Accepted: m.version}, nil
}

func (m *parentClient) DeleteService(ctx context.Context, request *pb.DeleteServiceRequest, options ...grpc.CallOption) (*pb.DeleteServiceResponse, error) {
	result, err := m.parentRemovalClient.DeleteService(ctx, request, options...)
	if err == nil {
		m.exists = false
	}
	return result, err
}

// TestProcessParentInventory verifies that only confirmed creations survive a restart as owned.
func TestProcessParentInventory(t *testing.T) {
	synctest.Test(t, checkParentInventory)
}

// Run the actual reconciliation loop with virtual timers so disk delays cannot skip a cycle.
func checkParentInventory(t *testing.T) {
	path := filepath.Join(t.TempDir(), "services.yaml")
	require.NoError(t, os.WriteFile(path+".lock", nil, 0600))
	original := bytes.Repeat([]byte{1}, 32)
	client := &parentClient{parentRemovalClient: &parentRemovalClient{t: t, version: &pb.AcceptedVersion{Incarnation: original, Token: []byte("owned-token")}}}
	run := func(owner, version int, parents string) error {
		t.Helper()
		body := fmt.Sprintf("version: %d\nservices: []\n%s", version, parents)
		// Inject rollbacks directly to exercise the reader's independent fence.
		require.NoError(t, os.WriteFile(path, fmt.Appendf(nil, "# l3b 0 %d %x\n%s", version, sha256.Sum256([]byte(body)), body), 0600))
		file, err := os.OpenFile(path+".lock", os.O_RDWR, 0600)
		require.NoError(t, err)
		require.NoError(t, op.NewIntent(0, uint64(version), sha256.Sum256([]byte(body))).Confirm(file))
		require.NoError(t, file.Close())
		ctx, cancel := context.WithTimeout(t.Context(), 120*time.Millisecond)
		defer cancel()
		operator := op.NewProcess(&op.Config{Services: path, Owner: uint64(owner), ManageParents: true, Timeout: time.Second, Interval: 10 * time.Millisecond}, client)
		return operator.Run(ctx)
	}
	require.NoError(t, run(1, 8, "parents: [{name: parent, policy_ref: {source: test, key: allow}}]"))
	require.True(t, client.exists)
	require.Error(t, run(1, 9, "parents: []"))
	reads := client.reads.Load()
	require.NoError(t, run(2, 7, "parents: []"))
	require.NoError(t, run(3, 8, "parents: []"))
	require.NoError(t, run(4, 9, ""))
	require.Equal(t, reads, client.reads.Load())
	client.version.Incarnation = []byte("replacement")
	require.NoError(t, run(5, 10, "parents: []"))
	require.Zero(t, client.deletes)
	client.version.Incarnation = original
	require.NoError(t, run(6, 11, "parents: []"))
	require.Equal(t, 1, client.deletes)
	require.False(t, client.exists)
	client.fault = "creation response lost"
	client.version.Incarnation = bytes.Repeat([]byte{2}, 32)
	require.NoError(t, run(7, 12, "parents: [{name: parent, policy_ref: {source: test, key: allow}}]"))
	require.True(t, client.exists)
	client.fault = ""
	require.NoError(t, run(8, 13, "parents: [{name: parent, policy_ref: {source: test, key: allow}}]"))
	require.NoError(t, run(9, 14, "parents: []"))
	require.Equal(t, 2, client.deletes)
	require.False(t, client.exists)
	client.exists = true
	require.NoError(t, os.Remove(path+".state"))
	require.Error(t, run(10, 15, "parents: []"))
	require.True(t, client.exists)
}
