//go:build linux && (amd64 || arm64)

package l3b_test

import (
	"testing"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

func Test_ModulePublisher_DeleteRetention(t *testing.T) {
	ctx := t.Context()
	instance, _, delivery, publisher := moduleStorageFixture(t)
	read := &pb.GetModuleConfigRequest{Name: storageTarget}
	before, err := publisher.GetModuleConfig(ctx, read)
	require.NoError(t, err)
	neighbor, err := publisher.GetModuleConfig(ctx, &pb.GetModuleConfigRequest{Name: storageNeighbor})
	require.NoError(t, err)
	token := before.Page.Accepted.Token
	remove := func(expected []byte) error {
		_, err := publisher.DeleteModuleConfig(ctx, &pb.DeleteModuleConfigRequest{Name: storageTarget, ExpectedToken: expected})
		return err
	}
	require.Equal(t, codes.FailedPrecondition, status.Code(remove(token)))
	after, err := publisher.GetModuleConfig(ctx, read)
	require.NoError(t, err)
	require.True(t, proto.Equal(before.Page.Accepted, after.Page.Accepted))

	chain := cpconfig.ChainConfig{
		Name:    "left",
		Modules: []cpconfig.ChainModuleConfig{{Type: "l3b", Name: storageNeighbor}},
	}
	require.NoError(t, cpconfig.UpdateFunctions(instance, []cpconfig.FunctionConfig{{
		Name:   "both",
		Chains: []cpconfig.FunctionChainConfig{{Chain: chain, Weight: 1}},
	}}, delivery))
	err = remove(neighbor.Page.Accepted.Token)
	require.Equal(t, codes.Aborted, status.Code(err))
	require.Equal(t, "stale deletion token", status.Convert(err).Message())
	require.NoError(t, remove(token))
	_, err = publisher.GetModuleConfig(ctx, read)
	require.Equal(t, codes.NotFound, status.Code(err))
}
