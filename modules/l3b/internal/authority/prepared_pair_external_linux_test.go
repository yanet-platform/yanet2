package authority_test

import (
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// Test_PrepareCreate_AcceptedModuleConfig verifies that duplicate preparation
// issues no permit and preserves accepted state through another attachment.
func Test_PrepareCreate_AcceptedModuleConfig(t *testing.T) {
	authority.WithAcceptedHealthForTest(t, func(file *os.File, blocks []uint64, _ uint64, _ *pb.OpenHealthStreamRequest, _ authority.ProbeTarget) {
		profile, err := authority.NewInstanceProfile(19, 2, 4, 14, blocks)
		require.NoError(t, err)
		participant, err := authority.AttachParticipant(file, profile)
		require.NoError(t, err)
		defer func() { require.NoError(t, participant.Close()) }()
		info, err := file.Stat()
		require.NoError(t, err)
		before := make([]byte, info.Size())
		_, err = file.ReadAt(before, 0)
		require.NoError(t, err)
		for _, tc := range []struct {
			name   string
			target string
			code   codes.Code
		}{
			{"accepted config", "cfg", codes.AlreadyExists},
			{"different config", "other", codes.Unavailable},
			{"accepted config retry", "cfg", codes.AlreadyExists},
		} {
			t.Run(tc.name, func(t *testing.T) {
				response, err := participant.PrepareCreate(1, 2, &pb.PrepareCreateRequest{
					Kind: pb.Kind_KIND_MODULE_CONFIG.Enum(), Name: tc.target,
				})
				require.Nil(t, response)
				require.Equal(t, tc.code, status.Code(err))
				after := make([]byte, len(before))
				_, err = file.ReadAt(after, 0)
				require.NoError(t, err)
				require.Equal(t, before, after)
			})
		}
	})
}
