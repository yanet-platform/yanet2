package l3boperator_test

import (
	"context"
	"crypto/sha256"
	"encoding/json"
	"net"
	"os"
	"path/filepath"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"

	op "github.com/yanet-platform/yanet2/operators/l3b"
)

type expiryClient struct {
	*blockedClient
	grow             bool
	stallAfterGrowth bool
	stall            atomic.Bool
	expired          chan error
	freshFor         time.Duration
}

func (m *expiryClient) GetModuleConfig(ctx context.Context, request *pb.GetModuleConfigRequest, options ...grpc.CallOption) (*pb.GetModuleConfigResponse, error) {
	if m.stall.Load() {
		<-ctx.Done()
		m.expired <- ctx.Err()
		return nil, ctx.Err()
	}
	return m.blockedClient.GetModuleConfig(ctx, request, options...)
}

func (m *expiryClient) GetVirtualServiceStatus(ctx context.Context, request *pb.GetVirtualServiceStatusRequest, options ...grpc.CallOption) (*pb.GetVirtualServiceStatusResponse, error) {
	response, err := m.blockedClient.GetVirtualServiceStatus(ctx, request, options...)
	if err == nil && m.grow {
		state := response.Page.VsState
		state.FrontSlots, state.FrontOccupiedSlots = 64, new(uint32(64))
		state.Cleanup = &pb.CleanupStatus{Availability: pb.Availability_AVAILABILITY_NOT_APPLICABLE}
	}
	if err == nil && response.Page.Reals[0].DeadlineMs != nil {
		now, err := op.BootTime()
		if err != nil {
			return nil, err
		}
		response.Page.Reals[0].DeadlineMs = new(uint64((now + m.freshFor) / time.Millisecond))
	}
	return response, err
}

func (m *expiryClient) ResizeVirtualServiceSessions(_ context.Context, request *pb.ResizeVirtualServiceSessionsRequest, _ ...grpc.CallOption) (*pb.ResizeVirtualServiceSessionsResponse, error) {
	service := &m.target.Services[0]
	require.True(m.t, m.grow)
	require.Equal(m.t, service.Token, request.ExpectedToken)
	m.grow = false
	m.stall.Store(m.stallAfterGrowth)
	service.Token = append([]byte("grown-"), service.Token...)
	m.target.Publication = []byte("resized")
	return &pb.ResizeVirtualServiceSessionsResponse{
		Accepted: &pb.AcceptedVersion{Incarnation: service.Ref.Incarnation, Token: service.Token},
	}, nil
}

// Test_Process_Expiry verifies that a stalled read cannot extend an announcement
// and that cancellation retries the outstanding withdrawal with the same ID.
func Test_Process_Expiry(t *testing.T) {
	for _, answer := range []string{"confirmed", "foreign", "silent"} {
		t.Run(answer, func(t *testing.T) {
			dir := t.TempDir()
			config := &op.Config{
				Owner: 7, Services: filepath.Join(dir, "services.yaml"), Socket: filepath.Join(dir, "out"),
				Managed:  map[string]string{"192.0.2.7": "module"},
				Bindings: map[string]op.BindingIdentity{"192.0.2.7": {Module: "6d6f64756c65", Services: map[string]string{"vs": "7673"}}},
				Quorum:   op.QuorumPolicy{Weights: map[string]map[string]uint64{"7673": {"61": 1, "62": 1}}},
				Timeout:  time.Second, Interval: 80 * time.Millisecond, Lease: 3 * time.Second, GrowPercent: 100,
			}
			source := filepath.Join(dir, "source")
			config.ManageParents = true
			data := []byte("version: 1\nparents: [{name: service, policy_ref: {source: test, key: allow}}]\nservices: [{vip: 192.0.2.7, module: module, virtual_services: [vs]}]\n")
			require.NoError(t, os.WriteFile(source, data, 0600))
			require.NoError(t, op.PublishServicesSnapshot(config.Services, source, 0, 1, sha256.Sum256(data)))
			listener, err := net.ListenUnix("unix", &net.UnixAddr{Name: config.Socket, Net: "unix"})
			require.NoError(t, err)
			defer listener.Close()
			client := &expiryClient{blockedClient: &blockedClient{installed: true, targetClient: &targetClient{servingClient: &servingClient{t: t, target: servingFixture()}}}, expired: make(chan error, 1), freshFor: 400 * time.Millisecond}
			client.recordPolicy(config)
			operator := op.NewProcess(config, client)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			done := make(chan error, 1)
			go func() { done <- operator.Run(ctx) }()
			id := op.WithdrawalID{"192.0.2.7/32", 7, 1}
			accept := func(action string) (net.Conn, op.RouteCommand) {
				t.Helper()
				require.NoError(t, listener.SetDeadline(time.Now().Add(5*time.Second)))
				connection, err := listener.Accept()
				require.NoError(t, err)
				t.Cleanup(func() { _ = connection.Close() })
				require.NoError(t, connection.SetDeadline(time.Now().Add(3*time.Second)))
				var command op.RouteCommand
				require.NoError(t, json.NewDecoder(connection).Decode(&command))
				require.Equal(t, action, command.Action)
				require.Equal(t, id, command.WithdrawalID)
				return connection, command
			}
			first, _ := accept("withdraw")
			require.NoError(t, json.NewEncoder(first).Encode(id))
			require.NoError(t, first.Close())
			connection, announcement := accept("announce")
			client.stall.Store(true)
			require.NoError(t, connection.Close())
			id.Serial++
			pending, withdrawal := accept("withdraw")
			now, err := op.BootTime()
			require.NoError(t, err)
			require.GreaterOrEqual(t, now, announcement.Until)
			require.Less(t, now-announcement.Until, config.Timeout/2)
			select {
			case err := <-client.expired:
				require.ErrorIs(t, err, context.DeadlineExceeded)
			default:
				t.Fatal("read did not reach its deadline")
			}
			cancel()
			final, retry := accept("withdraw")
			require.Equal(t, withdrawal, retry)
			require.NoError(t, pending.Close())
			if answer != "silent" {
				if answer == "foreign" {
					id.Owner++
				}
				require.NoError(t, json.NewEncoder(final).Encode(id))
				require.NoError(t, final.Close())
			}
			select {
			case err := <-done:
				switch answer {
				case "confirmed":
					require.NoError(t, err)
				case "foreign":
					require.ErrorIs(t, err, op.ErrIncomplete)
				case "silent":
					require.ErrorIs(t, err, context.DeadlineExceeded)
				}
			case <-time.After(3 * time.Second):
				t.Fatal("shutdown did not finish")
			}
			require.NoError(t, listener.SetDeadline(time.Now().Add(25*time.Millisecond)))
			_, err = listener.Accept()
			require.ErrorIs(t, err, os.ErrDeadlineExceeded)
		})
	}
}

func (m *expiryClient) recordPolicy(config *op.Config) {
	m.t.Helper()
	lock, _, results, err := op.PolicyIntent(config.Services)
	require.NoError(m.t, err)
	defer lock.Close()
	results.Services["service"] = op.PolicyResult{Source: "test", Key: "allow", Revision: "v1", Ready: true, Incarnation: []byte("service"), ServiceToken: []byte("st"), PolicyToken: []byte("pt"), Publication: []byte("policy")}
	require.NoError(m.t, results.Save(m.t.Context(), config.Services, false))
}

func (m *expiryClient) GetService(_ context.Context, req *pb.GetServiceRequest, _ ...grpc.CallOption) (*pb.GetServiceResponse, error) {
	ref := &pb.PolicyRef{Source: "test", Key: "allow"}
	revision := "v1"
	if m.fault == "protective" {
		revision = "missing:1"
	}
	body, err := pb.EncodeServiceExport(&pb.ServiceState{Name: "service", PolicyRef: ref, PolicyToken: []byte("pt"), Policy: &pb.PolicyBinding{PolicyRef: ref, Revision: revision, DenyAll: new(true)}})
	require.NoError(m.t, err)
	return &pb.GetServiceResponse{Page: splitModule(body, req.Cursor, []byte("service"), []byte("st"))}, nil
}

func (m *expiryClient) GetServiceStatus(ctx context.Context, req *pb.GetServiceStatusRequest, opts ...grpc.CallOption) (*pb.GetServiceStatusResponse, error) {
	r, err := m.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: "module", Cursor: req.Cursor}, opts...)
	if err != nil {
		return nil, err
	}
	r.Page.Object = m.target.Services[0].Parent
	r.Page.AcceptedToken = []byte("st")
	r.Page.PolicyToken = []byte("pt")
	r.Page.PolicyPublication = []byte("policy")
	if m.fault == "different policy publication" && r.Page.End.Complete {
		r.Page.PolicyPublication = []byte("different")
		m.fault = ""
	}
	if m.fault == "missing policy worker" && r.Page.End.Complete {
		r.Page.Workers = nil
		m.fault = ""
	} else if r.Page.End.Complete {
		r.Page.End = &pb.PageEnd{NextCursor: []byte("counters-only")}
	}
	return &pb.GetServiceStatusResponse{Page: r.Page}, nil
}
