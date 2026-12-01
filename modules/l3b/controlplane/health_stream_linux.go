package l3b

import (
	"context"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/authority"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"os"
)

const PublisherHealthRealExtent = authority.HealthRealExtent

// PublisherHealthBackend attaches only on the trusted CP side. Never hand backing to a checker.
type PublisherHealthBackend struct {
	p                          *authority.InstanceParticipant
	epoch, incarnation, config uint64
}

func NewPublisherHealthBackend(backing *os.File, profile PublisherProfile, epoch, incarnation, config uint64) (*PublisherHealthBackend, error) {
	if backing == nil || epoch == 0 || incarnation == 0 || config == 0 || len(profile.BlockBytes) != 14 || profile.BlockBytes[12] != PublisherHealthRealExtent {
		return nil, status.Error(codes.InvalidArgument, "invalid health backing context")
	}
	native, err := profile.Checked()
	if err != nil {
		return nil, err
	}
	p, err := authority.AttachParticipant(backing, native)
	if err != nil {
		return nil, err
	}
	return &PublisherHealthBackend{p, epoch, incarnation, config}, nil
}

func (m *PublisherHealthBackend) Close() error { return m.p.Close() }

// identity must come from the enforcing gateway resolver, never from the request.
func (m *PublisherHealthBackend) OpenHealthStream(ctx context.Context, identity ResolvedIdentity, req *pb.OpenHealthStreamRequest) (*pb.OpenHealthStreamResponse, error) {
	if err := checkStreamCaller(ctx, identity); err != nil {
		return nil, err
	}
	return m.p.OpenHealthStream(m.epoch, m.incarnation, m.config, identity.Username, req)
}

func (m *PublisherHealthBackend) ReadHealthStream(ctx context.Context, identity ResolvedIdentity, req *pb.OpenHealthStreamRequest, streamID []byte) (uint64, error) {
	if err := checkStreamCaller(ctx, identity); err != nil {
		return 0, err
	}
	return m.p.ReadHealthStream(m.epoch, m.incarnation, m.config, identity.Username, req, streamID)
}

func checkStreamCaller(ctx context.Context, id ResolvedIdentity) error {
	if id.Anonymous || id.AuthMethod != AuthMethodX509 || id.Username == "" {
		return status.Error(codes.Unauthenticated, "verified x509 account required")
	}
	return status.FromContextError(ctx.Err()).Err()
}

// Matching the immutable inventory does not authenticate the probe's clock anchor.
func (m *PublisherHealthBackend) SubmitHealthView(ctx context.Context, id ResolvedIdentity, req *pb.SubmitHealthViewRequest) (*pb.SubmitHealthViewResponse, error) {
	if err := checkStreamCaller(ctx, id); err != nil {
		return nil, err
	}
	err := m.p.CheckInitialHealthView(m.epoch, m.incarnation, m.config, id.Username, req)
	if err != nil {
		return nil, err
	}
	// A guarded stream read is not a commit guard. Never advance the sequence here.
	return nil, status.Error(codes.Unavailable, "no trusted attempt anchor bound to submitted probe and sender clock domain")
}
