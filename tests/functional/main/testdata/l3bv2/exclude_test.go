package guest_test

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

func waitModuleAdoption(t *testing.T, ctx context.Context, client pb.L3BServiceClient, name string, version *pb.AcceptedVersion) (map[string]bool, []byte) {
	t.Helper()
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for ctx.Err() == nil {
		workers := make(map[string]bool)
		var cursor, publication, cohort []byte
		for pages := range 128 {
			resp, err := client.GetModuleConfigStatus(ctx, &pb.GetModuleConfigStatusRequest{Name: name, Limit: 1, Cursor: cursor})
			if status.Code(err) == codes.Aborted {
				break
			}
			require.NoError(t, err)
			p := resp.GetPage()
			require.Equal(t, name, p.GetObject().GetName())
			require.Equal(t, version.Incarnation, p.Object.Incarnation)
			require.Equal(t, version.Token, p.AcceptedToken)
			if p.Adoption != pb.Adoption_ADOPTION_ADOPTED {
				break
			}
			if pages == 0 {
				publication, cohort = p.TargetPublication, p.Cohort
				require.NotEmpty(t, publication)
				require.NotEmpty(t, cohort)
			} else if !bytes.Equal(publication, p.TargetPublication) || !bytes.Equal(cohort, p.Cohort) {
				break
			}
			for _, w := range p.Workers {
				id := string(w.GetWorkerId())
				require.NotEmpty(t, id)
				require.False(t, workers[id])
				require.Equal(t, pb.Adoption_ADOPTION_ADOPTED, w.Adoption)
				require.Equal(t, publication, w.Publication)
				workers[id] = true
			}
			require.NotNil(t, p.End)
			if p.End.Complete {
				require.Empty(t, p.End.NextCursor)
				require.NotEmpty(t, workers)
				return workers, cohort
			}
			require.NotEmpty(t, p.End.NextCursor)
			require.NotEqual(t, cursor, p.End.NextCursor)
			cursor = p.End.NextCursor
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatal("module adoption did not converge")
	return nil, nil
}
