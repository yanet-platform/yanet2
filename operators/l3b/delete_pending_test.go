//go:build linux && (amd64 || arm64)

package l3boperator_test

import (
	"context"
	"os"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

type interruptedDeletion struct {
	pb.L3BServiceClient
	scenario       string
	path           string
	reads, deletes int
	removed        []string
}

func (m *interruptedDeletion) GetModuleConfigStatus(ctx context.Context, request *pb.GetModuleConfigStatusRequest, options ...grpc.CallOption) (*pb.GetModuleConfigStatusResponse, error) {
	result, err := m.L3BServiceClient.GetModuleConfigStatus(ctx, request, options...)
	if err != nil {
		return nil, err
	}
	m.reads++
	switch m.scenario {
	case "publication changes":
		if m.reads > 1 {
			result.Page.TargetPublication = []byte("changed")
		}
	case "path returns":
		if m.reads > 1 {
			result.Page.Adoption = pb.Adoption_ADOPTION_PENDING
		}
	case "checkpoint fails":
		if m.reads == 1 {
			if err := os.Rename(m.path, m.path+".old"); err != nil {
				return nil, err
			}
			if err := os.Mkdir(m.path, 0700); err != nil {
				return nil, err
			}
		}
	}
	return result, nil
}

func (m *interruptedDeletion) DeleteModuleConfig(ctx context.Context, request *pb.DeleteModuleConfigRequest, options ...grpc.CallOption) (*pb.DeleteModuleConfigResponse, error) {
	m.deletes++
	result, err := m.L3BServiceClient.DeleteModuleConfig(ctx, request, options...)
	if err == nil && m.scenario != "lost VS" {
		return nil, status.Error(codes.Unavailable, "lost module reply")
	}
	return result, err
}

func (m *interruptedDeletion) DeleteVirtualService(ctx context.Context, request *pb.DeleteVirtualServiceRequest, options ...grpc.CallOption) (*pb.DeleteVirtualServiceResponse, error) {
	result, err := m.L3BServiceClient.DeleteVirtualService(ctx, request, options...)
	if err == nil {
		m.removed = append(m.removed, request.Name)
		return nil, status.Error(codes.Unavailable, "lost VS reply")
	}
	return result, err
}

// Test_Gateway_L3BDeletePending restores intent before any empty-inventory retry.
func Test_Gateway_L3BDeletePending(t *testing.T) {
	for _, scenario := range []string{"lost module", "lost VS", "foreign module", "unexpected absence", "checkpoint fails", "publication changes", "path returns"} {
		t.Run(scenario, func(t *testing.T) {
			fixture := newInventoryGateway(t)
			client := &interruptedDeletion{L3BServiceClient: fixture.client, scenario: scenario, path: fixture.config.Services + ".state"}
			pass := func() error {
				fixture.config.Owner++
				return runInventoryFixture(fixture.ctx, fixture.config, client)
			}
			fixture.publish("A1", "B1")
			require.NoError(t, pass())
			initial := fixture.check()
			original := map[string][]byte{"A1": fixture.read("A1").Accepted.Incarnation, "B1": fixture.read("B1").Accepted.Incarnation}
			if scenario == "unexpected absence" {
				_, err := fixture.client.DeleteModuleConfig(fixture.ctx, &pb.DeleteModuleConfigRequest{Name: "test", ExpectedToken: initial.Token})
				require.NoError(t, err)
				require.Error(t, pass())
				_, err = fixture.client.GetModuleConfig(fixture.ctx, &pb.GetModuleConfigRequest{Name: "test"})
				require.Equal(t, codes.NotFound, status.Code(err))
				return
			}
			fixture.publish()
			err := pass()
			if scenario == "checkpoint fails" || scenario == "publication changes" || scenario == "path returns" {
				require.Error(t, err)
				require.Zero(t, client.deletes)
				require.Equal(t, initial.Incarnation, fixture.check().Incarnation)
				return
			}
			require.Equal(t, codes.Unavailable, status.Code(err))
			require.Equal(t, 1, client.deletes)
			fixture.publish("A1", "B1")
			if scenario == "foreign module" {
				grant, err := fixture.client.PrepareCreate(fixture.ctx, &pb.PrepareCreateRequest{Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: "test"})
				require.NoError(t, err)
				created, err := fixture.client.CreateModuleConfig(fixture.ctx, &pb.CreateModuleConfigRequest{Config: &pb.ModuleConfig{Name: "test", Metadata: new("shared"), Services: pb.NewServiceList(nil)}, Permit: grant.Permit})
				require.NoError(t, err)
				require.Error(t, pass())
				fixture.publish()
				require.Error(t, pass())
				require.Equal(t, created.Accepted.Token, fixture.check().Token)
			} else {
				if scenario == "lost VS" {
					require.Equal(t, []string{"A1"}, client.removed)
				} else {
					require.Empty(t, client.removed)
				}
				for _, name := range []string{"A1", "B1"} {
					if slices.Contains(client.removed, name) {
						continue
					}
					before := fixture.read(name)
					require.Equal(t, original[name], before.Accepted.Incarnation)
					vs, _, _, err := pb.DecodeVirtualServiceExport(before.Chunk)
					require.NoError(t, err)
					require.True(t, vs.Retiring)
					count := len(client.removed)
					require.Equal(t, codes.Unavailable, status.Code(pass()))
					require.Len(t, client.removed, count+1)
					require.Equal(t, name, client.removed[count])
				}
				require.NoError(t, pass())
				reborn := fixture.check()
				require.NotEqual(t, initial.Incarnation, reborn.Incarnation)
				require.NoError(t, pass())
				require.Equal(t, reborn.Token, fixture.check().Token)
				require.Equal(t, []string{"A1", "B1"}, client.removed)
				for name, prior := range original {
					require.Equal(t, !slices.Contains(client.removed, name), string(prior) == string(fixture.read(name).Accepted.Incarnation))
				}
			}
			require.Equal(t, 1, client.deletes)
		})
	}
}
