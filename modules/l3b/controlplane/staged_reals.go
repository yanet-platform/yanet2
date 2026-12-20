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
	batch := maps.Clone(m.staged[name])
	if batch == nil {
		batch = map[endpointKey]*pb.StageRealRequest{}
	}
	old := batch[key]
	batch[key] = request
	if _, _, err := m.stagedCandidate(generation, name, batch); err != nil {
		return nil, err
	}
	size := m.stagedBytes + proto.Size(request) - proto.Size(old)
	if size > m.policy.ExportBytes {
		return nil, status.Error(codes.ResourceExhausted, "pending real changes exceed export byte budget")
	}
	if m.staged == nil {
		m.staged = map[string]map[endpointKey]*pb.StageRealRequest{}
	}
	batch[key] = proto.CloneOf(request)
	m.staged[name] = batch
	m.stagedBytes = size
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
	for idx, name := range slices.Sorted(maps.Keys(m.staged)) {
		err := m.flushVirtual(ctx, name)
		code := status.Code(err)
		if err == nil || code == codes.Aborted || code == codes.NotFound {
			for _, change := range m.staged[name] {
				m.stagedBytes -= proto.Size(change)
			}
			delete(m.staged, name)
		}
		if err != nil {
			return nil, status.Errorf(code, "flush stopped at VS %q after %d completed: %s", name, idx, status.Convert(err).Message())
		}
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
	states := make([]*pb.SetState, 0, len(batch))
	weights := make([]*pb.SetWeight, 0, len(batch))
	checked := map[string][]byte{}
	for _, change := range batch {
		if !bytes.Equal(change.ExpectedToken, base.Token) {
			return nil, nil, status.Error(codes.Aborted, "stale virtual service token")
		}
		if checked[change.Module] == nil {
			config, module, err := m.moduleSnapshot(generation, change.Module)
			if err != nil {
				return nil, nil, err
			}
			for _, binding := range config.GetBindings().GetMembers() {
				if binding.Name == name && bytes.Equal(binding.Incarnation, version.Incarnation) {
					checked[change.Module] = module.Incarnation
					break
				}
			}
			if checked[change.Module] == nil {
				return nil, nil, status.Error(codes.Aborted, "module binding changed")
			}
		}
		if !bytes.Equal(checked[change.Module], change.ModuleIncarnation) {
			return nil, nil, status.Error(codes.Aborted, "module incarnation changed")
		}
		states = append(states, change.Target)
		weights = append(weights, &pb.SetWeight{Real: change.Target.Real, Weight: change.Weight})
	}
	body, err := applyRealUpdates(base, name, base.Token, states, weights)
	if len(body) > m.policy.ExportBytes {
		return nil, nil, status.Error(codes.ResourceExhausted, "accepted export budget exceeded")
	}
	return version.Incarnation, body, err
}
