package l3b

import (
	"bytes"
	"context"
	"maps"
	"slices"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	"github.com/yanet-platform/yanet2/controlplane/native/zone"
	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// StageReal keeps the last change per endpoint across CLI invocations.
func (m *ModulePublisher) StageReal(ctx context.Context, request *pb.StageRealRequest) (*pb.StageRealResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	defer m.mu.Release(1)
	generation, err := m.pinPublished(false)
	if err != nil {
		return nil, err
	}
	defer generation.Release()
	name := request.Name
	key := endpoint(request.Target.Real.Key)
	if _, _, err := m.stagedCandidate(generation, name, map[endpointKey]*pb.StageRealRequest{key: request}); err != nil {
		return nil, err
	}
	if m.staged == nil {
		m.staged = make(map[string]map[endpointKey]*pb.StageRealRequest)
	}
	if m.staged[name] == nil {
		if len(m.staged) >= m.policy.MaxBindings {
			return nil, status.Error(codes.ResourceExhausted, "too many staged virtual services")
		}
		m.staged[name] = make(map[endpointKey]*pb.StageRealRequest)
	}
	batch := m.staged[name]
	if batch[key] == nil && len(batch) >= m.policy.MaxBindings {
		return nil, status.Error(codes.ResourceExhausted, "too many staged reals")
	}
	batch[key] = proto.CloneOf(request)
	return &pb.StageRealResponse{}, nil
}

// FlushReals serializes the whole drain with native writes. A successful
// publication advances the generation, so each VS must pin it again.
func (m *ModulePublisher) FlushReals(ctx context.Context, request *pb.FlushRealsRequest) (*pb.FlushRealsResponse, error) {
	if err := m.validateRequest(request); err != nil {
		return nil, err
	}
	if err := m.acquire(ctx); err != nil {
		return nil, err
	}
	defer m.mu.Release(1)
	for _, name := range slices.Sorted(maps.Keys(m.staged)) {
		err := m.flushVirtual(ctx, name)
		if err != nil {
			if status.Code(err) == codes.Aborted || status.Code(err) == codes.NotFound {
				delete(m.staged, name)
			}
			return nil, err
		}
		delete(m.staged, name)
	}
	return &pb.FlushRealsResponse{}, nil
}

func (m *ModulePublisher) flushVirtual(ctx context.Context, name string) error {
	generation, err := m.pin(true)
	if err != nil {
		return err
	}
	defer m.finishWrite(generation)
	incarnation, body, err := m.stagedCandidate(generation, name, m.staged[name])
	if err != nil || body == nil {
		return err
	}
	_, err = m.publishAccepted(ctx, generation, pb.Kind_KIND_VIRTUAL_SERVICE, name, incarnation, body, nil)
	return err
}

func (m *ModulePublisher) stagedCandidate(generation *zone.Generation, name string, batch map[endpointKey]*pb.StageRealRequest) ([]byte, []byte, error) {
	page, err := m.acceptedPage(generation, pb.Kind_KIND_VIRTUAL_SERVICE, name)
	if err != nil {
		return nil, nil, err
	}
	version := page.GetAccepted()
	base := RealUpdateBase{Token: version.Token, Export: page.GetChunk()}
	service, _, _, err := pb.DecodeVirtualServiceExport(base.Export)
	if err != nil {
		return nil, nil, status.Error(codes.Unavailable, "cannot decode virtual service")
	}
	defaults := make(map[endpointKey]uint32, len(batch))
	for _, member := range service.GetReals().GetMembers() {
		key := endpoint(member.GetKey())
		if batch[key] != nil {
			defaults[key] = initialWeight(member)
		}
	}
	states := make([]*pb.SetState, 0, len(batch))
	weights := make([]*pb.SetWeight, 0, len(batch))
	checked := map[string]bool{}
	for key, change := range batch {
		if !bytes.Equal(change.ExpectedToken, base.Token) {
			return nil, nil, status.Error(codes.Aborted, "stale virtual service token")
		}
		if !checked[change.Module] {
			config, _, err := m.moduleSnapshot(generation, change.Module)
			if err != nil {
				return nil, nil, err
			}
			for _, binding := range config.GetBindings().GetMembers() {
				if binding.Name == name && bytes.Equal(binding.Incarnation, version.Incarnation) {
					checked[change.Module] = true
					break
				}
			}
			if !checked[change.Module] {
				return nil, nil, status.Error(codes.Aborted, "module binding changed")
			}
		}
		states = append(states, change.Target)
		// A YANET1 weight override lasts only until the next state command.
		weight := defaults[key]
		if change.Weight != nil {
			weight = *change.Weight
		}
		weights = append(weights, &pb.SetWeight{Real: change.Target.Real, Weight: &weight})
	}
	body, err := base.apply(name, base.Token, states, weights)
	return version.Incarnation, body, err
}
