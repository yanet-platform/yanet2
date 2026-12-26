package l3b

import (
	"bytes"
	"context"
	"crypto/sha256"
	"strings"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
	"github.com/yanet-platform/yanet2/modules/l3b/internal/identity"
	objectshm "github.com/yanet-platform/yanet2/objects/l3b/controlplane/l3bshm"
)

func policyRoot(g *zone.Generation, key string) *layout.L3bVirtualServiceObject {
	return (*layout.L3bVirtualServiceObject)(unsafe.Pointer(g.LookupObject(acceptedType, strings.Replace(key, "group-", "root-", 1))))
}

func (m *ModulePublisher) buildPolicy(record *layout.L3bVirtualServiceObject, key string, p *pb.PolicyBinding) error {
	if p == nil || p.GetDenyAll() {
		return nil
	}
	rules, err := acl.ConvertRules(p.Rules)
	if err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	if err := objectshm.BuildPolicy(m.owner, record, key, rules); err != nil {
		return publicationError(err)
	}
	return nil
}

func (m *ModulePublisher) UpdateService(ctx context.Context, r *pb.UpdateServiceRequest) (*pb.UpdateServiceResponse, error) {
	if err := m.validateRequest(r); err != nil {
		return nil, err
	}
	g, err := m.beginWrite(ctx)
	if err != nil {
		return nil, err
	}
	defer m.release()
	defer m.finishWrite(ctx, g)
	page, current, err := m.acceptedService(g, r.Name)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(page.Accepted.Token, r.ExpectedToken) {
		return nil, status.Error(codes.Aborted, "stale Service token")
	}
	if proto.Equal(current.PolicyRef, r.PolicyRef) {
		return &pb.UpdateServiceResponse{Accepted: page.Accepted}, nil
	}
	body, err := pb.EncodeServiceExport(&pb.ServiceState{Name: r.Name, PolicyRef: r.PolicyRef})
	if err != nil {
		return nil, publicationError(err)
	}
	accepted, err := m.publishService(ctx, g, r.Name, page.Accepted.Incarnation, body, nil)
	if err != nil {
		return nil, err
	}
	return &pb.UpdateServiceResponse{Accepted: accepted}, nil
}

func (m *ModulePublisher) ApplyServicePolicy(ctx context.Context, r *pb.ApplyServicePolicyRequest) (*pb.ApplyServicePolicyResponse, error) {
	if err := m.validateRequest(r); err != nil {
		return nil, err
	}
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	defer m.release()
	pin := m.pin
	if r.Policy.Protective() {
		// Workers still on the previous generation use the same atomic policy root.
		pin = m.pinPublished
	}
	g, err := pin(ctx, true)
	if err != nil {
		return nil, err
	}
	defer m.finishWrite(ctx, g)
	name := r.Service.Name
	page, s, err := m.acceptedService(g, name)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(page.Accepted.Incarnation, r.Service.Incarnation) || !bytes.Equal(page.Accepted.Token, r.ExpectedToken) || !bytes.Equal(s.PolicyToken, r.ExpectedPolicyToken) || !proto.Equal(s.PolicyRef, r.Policy.PolicyRef) {
		return nil, status.Error(codes.Aborted, "stale policy target")
	}
	policy := proto.CloneOf(r.Policy)
	policy.Normalize()
	if proto.Equal(s.Policy, policy) {
		return &pb.ApplyServicePolicyResponse{PolicyToken: s.PolicyToken}, nil
	}
	s.Policy = policy
	s.PolicyToken = identity.NewToken()
	body, err := pb.EncodeServiceExport(s)
	if err != nil {
		return nil, publicationError(err)
	}
	if _, err = m.publishService(ctx, g, name, page.Accepted.Incarnation, body, nil); err != nil {
		return nil, err
	}
	return &pb.ApplyServicePolicyResponse{PolicyToken: s.PolicyToken}, nil
}

type policyRevision struct {
	Key      [32]byte
	Digest   [32]byte
	Ref      *pb.PolicyRef
	Revision string
	Kind     pb.PolicyKind
}

func (m *ModulePublisher) checkRevision(ctx context.Context, p *pb.PolicyBinding) (policyRevision, error) {
	var revision policyRevision
	encode := proto.MarshalOptions{Deterministic: true}
	key, err := encode.Marshal(&pb.PolicyBinding{PolicyRef: p.PolicyRef, Revision: p.Revision})
	if err != nil {
		return revision, publicationError(err)
	}
	digest, err := p.Digest()
	if err != nil {
		return revision, publicationError(err)
	}
	revision = policyRevision{Key: sha256.Sum256(key), Digest: digest, Revision: p.Revision, Kind: pb.PolicyKind_POLICY_KIND_RULES}
	if p.Protective() {
		revision.Kind = pb.PolicyKind_POLICY_KIND_PROTECTIVE
	} else if p.GetDenyAll() {
		revision.Kind = pb.PolicyKind_POLICY_KIND_DENY_ALL
	}
	for _, retained := range m.policies {
		if err := ctx.Err(); err != nil {
			return revision, status.FromContextError(err).Err()
		}
		if retained.Key == revision.Key && retained.Digest != revision.Digest {
			return revision, status.Error(codes.InvalidArgument, "immutable policy revision conflict")
		}
	}
	return revision, nil
}
