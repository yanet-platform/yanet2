package l3b

import (
	"bytes"
	"context"
	"crypto/sha256"
	"strings"
	"sync/atomic"
	"unsafe"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	acl "github.com/yanet-platform/yanet2/modules/acl/controlplane"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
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
	page, err := m.acceptedPage(g, pb.Kind_KIND_SERVICE, r.Name)
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(page.Accepted.Token, r.ExpectedToken) {
		return nil, status.Error(codes.Aborted, "stale Service token")
	}
	current, err := pb.DecodeServiceState(page.Chunk)
	if err != nil {
		return nil, publicationError(err)
	}
	if proto.Equal(current.PolicyRef, r.PolicyRef) {
		return &pb.UpdateServiceResponse{Accepted: page.Accepted}, nil
	}
	body, err := pb.EncodeServiceExport(&pb.ServiceState{Name: r.Name, PolicyRef: r.PolicyRef})
	if err != nil {
		return nil, publicationError(err)
	}
	accepted, err := m.publishAccepted(ctx, g, pb.Kind_KIND_SERVICE, r.Name, page.Accepted.Incarnation, body, nil)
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
	page, err := m.acceptedPage(g, pb.Kind_KIND_SERVICE, name)
	if err != nil {
		return nil, err
	}
	s, err := pb.DecodeServiceState(page.Chunk)
	if err != nil {
		return nil, publicationError(err)
	}
	if !bytes.Equal(page.Accepted.Incarnation, r.Service.Incarnation) || !bytes.Equal(page.Accepted.Token, r.ExpectedToken) || !bytes.Equal(s.PolicyToken, r.ExpectedPolicyToken) || !proto.Equal(s.PolicyRef, r.Policy.PolicyRef) {
		return nil, status.Error(codes.Aborted, "stale policy target")
	}
	policy := proto.CloneOf(r.Policy)
	policy.Normalize()
	if proto.Equal(s.Policy, policy) {
		return &pb.ApplyServicePolicyResponse{PolicyToken: s.PolicyToken}, nil
	}
	if err := m.checkRevision(ctx, policy); err != nil {
		return nil, err
	}
	s.Policy = policy
	s.PolicyToken = newIdentity()
	body, err := pb.EncodeServiceExport(s)
	if err != nil {
		return nil, publicationError(err)
	}
	if _, err = m.publishAccepted(ctx, g, pb.Kind_KIND_SERVICE, name, page.Accepted.Incarnation, body, nil); err != nil {
		return nil, err
	}
	return &pb.ApplyServicePolicyResponse{PolicyToken: s.PolicyToken}, nil
}

func policyDigests(p *pb.PolicyBinding) ([32]byte, [32]byte, error) {
	var zero [32]byte
	if p == nil {
		return zero, zero, nil
	}
	encode := proto.MarshalOptions{Deterministic: true}
	key, err := encode.Marshal(&pb.PolicyBinding{PolicyRef: p.PolicyRef, Revision: p.Revision})
	if err != nil {
		return zero, zero, err
	}
	body, err := encode.Marshal(p)
	if err != nil {
		return zero, zero, err
	}
	return sha256.Sum256(key), sha256.Sum256(body), nil
}

// The install callback holds AgentLock. Keep links within one arena so sweeping
// a superseded attachment cannot leave links into freed memory.
func linkPolicy(owner *layout.Agent, record *layout.L3bVirtualServiceObject) {
	head := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(owner.PolicyVersions.Get()))
	if head != nil {
		record.NextVersion.Set(head)
		head.PreviousVersion.Set(record)
	}
	owner.PolicyVersions.Set(&record.CpObject)
}

// AgentLock serializes epoch changes. Only switch into an empty counter.
// Two switches drain both cohorts present at retirement; wrap can only
// delay collection. New packets never have to wait for the writer.
func policyDrained(root *layout.L3bVirtualServiceObject, retired uint32) bool {
	const step = 1 << 30
	readers := atomic.LoadUint32(&root.PolicyReaders)
	epoch := readers >> 30
	if (epoch-retired)&3 >= 2 || readers&(step-1) == 0 {
		return true
	}
	inactive := uint32(0x7fff) << (15 * (1 - epoch%2))
	if readers&inactive != 0 {
		return false
	}
	if epoch != retired {
		return true
	}
	atomic.AddUint32(&root.PolicyReaders, step)
	return false
}

func (m *ModulePublisher) unlinkPolicy(ctx context.Context, record *layout.L3bVirtualServiceObject, item retiredObject) bool {
	if atomic.LoadUint64(&record.CpObject.Entity.ConfigItem.Refcnt) != 0 {
		return false
	}
	instance := m.owner.Instance
	if !instance.LockContext(ctx, &instance.Cp.AgentLock.Locked) {
		return false
	}
	defer shm.UnlockSpin(&instance.Cp.AgentLock.Locked)
	// Only older attachments can own an inherited root. Once spliced out
	// they cannot rejoin this chain, and no packet can still hold the root.
	for owner := m.owner.Agent; owner != nil; owner = owner.Prev.Get() {
		if owner == item.RootOwner {
			if !policyDrained(record.PolicyRoot.Get(), item.Epoch) {
				return false
			}
			break
		}
	}
	if record.PolicyToken == [32]byte{} {
		return true
	}
	prev, next := record.PreviousVersion.Get(), record.NextVersion.Get()
	if prev != nil {
		prev.NextVersion.Set(next)
	} else if m.owner.Agent.PolicyVersions.Get() == &record.CpObject {
		var head *layout.CpObject
		if next != nil {
			head = &next.CpObject
		}
		m.owner.Agent.PolicyVersions.Set(head)
	} else {
		// Destruction may have been cancelled after unlinking.
		return true
	}
	if next != nil {
		next.PreviousVersion.Set(prev)
	}
	record.PreviousVersion.Set(nil)
	record.NextVersion.Set(nil)
	return true
}

func (m *ModulePublisher) checkRevision(ctx context.Context, next *pb.PolicyBinding) error {
	key, digest, err := policyDigests(next)
	if err != nil {
		return publicationError(err)
	}
	instance := m.owner.Instance
	if !instance.LockContext(ctx, &instance.Cp.AgentLock.Locked) {
		if ctx.Err() != nil {
			return status.FromContextError(ctx.Err()).Err()
		}
		return status.Error(codes.Unavailable, "cannot inspect retained policies")
	}
	defer shm.UnlockSpin(&instance.Cp.AgentLock.Locked)
	for owner := m.owner.Agent; owner != nil; owner = owner.Prev.Get() {
		head := (*layout.L3bVirtualServiceObject)(unsafe.Pointer(owner.PolicyVersions.Get()))
		for record := head; record != nil; record = record.NextVersion.Get() {
			if err := ctx.Err(); err != nil {
				return status.FromContextError(err).Err()
			}
			if record.RevisionId == key && record.PolicyDigest != digest {
				return status.Error(codes.InvalidArgument, "immutable policy revision conflict")
			}
		}
	}
	return nil
}
