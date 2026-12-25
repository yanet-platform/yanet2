package l3boperator

import (
	"bytes"
	"context"
	"errors"
	"maps"
	"slices"
	"time"

	"go.uber.org/zap"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/proto"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// The inventory writer persists one planned identity before sending a create.
type PendingCreation struct {
	Kind        pb.Kind
	Name        string
	Incarnation []byte
}

func (m *PendingCreation) Managed(config *Config) bool {
	return config.ManageParents && (m.Kind == pb.Kind_KIND_SERVICE || config.ManageInventory)
}

func (m *PendingCreation) Request() *pb.PrepareCreateRequest {
	return &pb.PrepareCreateRequest{Kind: m.Kind.Enum(), Name: m.Name, ResolveIncarnation: bytes.Clone(m.Incarnation)}
}

func (m *process) StageCreation(pending *PendingCreation) error {
	m.checkpoint <- struct{}{}
	defer func() { <-m.checkpoint }()
	if m.state.CreatePending != nil || m.state.DeletePending != nil || !pending.Managed(m.config) {
		return errIncomplete
	}
	m.state.CreatePending = pending
	if err := m.SaveCheckpoint(); err != nil {
		m.state.CreatePending = nil
		return err
	}
	return nil
}

func (m *process) permit(ctx context.Context, kind pb.Kind, name string, current func() bool) ([]byte, error) {
	grant, err := m.client.PrepareCreate(ctx, &pb.PrepareCreateRequest{Kind: kind.Enum(), Name: name})
	if err != nil {
		return nil, err
	}
	if len(grant.GetPermit()) == 0 || len(grant.Permit) > 256 || len(grant.PlannedIncarnation) != 32 ||
		grant.ValidForMs == 0 || grant.ResolvedIncarnation != nil || grant.CurrentIncarnation != nil || !current() {
		return nil, errIncomplete
	}
	pending := &PendingCreation{Kind: kind, Name: name, Incarnation: bytes.Clone(grant.PlannedIncarnation)}
	if err := m.StageCreation(pending); err != nil {
		return nil, err
	}
	if !current() {
		return nil, errIncomplete
	}
	return grant.Permit, nil
}

// Resolve even a removed name. A read alone cannot rule out a late create.
func (m *process) resolveCreation(ctx context.Context, current func() bool) error {
	pending := m.state.CreatePending
	if pending == nil {
		return nil
	}
	if !current() {
		return errIncomplete
	}
	result, err := m.client.PrepareCreate(ctx, pending.Request())
	if err != nil {
		return err
	}
	if !bytes.Equal(result.GetResolvedIncarnation(), pending.Incarnation) || result.Permit != nil ||
		result.ValidForMs != 0 || result.PlannedIncarnation != nil ||
		result.CurrentIncarnation != nil && len(result.CurrentIncarnation) != 32 || !current() {
		return errIncomplete
	}
	var owned []byte
	if bytes.Equal(result.CurrentIncarnation, pending.Incarnation) {
		owned = pending.Incarnation
	}
	return m.remember(pending.Kind, pending.Name, owned)
}

// Only the creator can add an incarnation to the local ownership set.
func (m *process) remember(kind pb.Kind, name string, incarnation []byte) error {
	m.checkpoint <- struct{}{}
	defer func() { <-m.checkpoint }()
	index := &m.state.Parents
	switch kind {
	case pb.Kind_KIND_VIRTUAL_SERVICE:
		index = &m.state.Virtual
	case pb.Kind_KIND_MODULE_CONFIG:
		index = &m.state.Modules
	case pb.Kind_KIND_SERVICE:
	default:
		return errIncomplete
	}
	previous := *index
	previousTCP := m.state.ExplicitTCP
	pending := m.state.DeletePending
	creation := m.state.CreatePending
	if creation != nil {
		if pending != nil || creation.Kind != kind || creation.Name != name ||
			incarnation != nil && !bytes.Equal(creation.Incarnation, incarnation) {
			return errIncomplete
		}
		m.state.CreatePending = nil
	} else if incarnation != nil {
		return errIncomplete
	}
	if pending != nil && pending.Kind == kind && pending.Name == name {
		if incarnation != nil || !bytes.Equal(previous[name], pending.Incarnation) {
			return errIncomplete
		}
		m.state.DeletePending = nil
	}
	*index = maps.Clone(previous)
	if kind == pb.Kind_KIND_VIRTUAL_SERVICE {
		m.state.ExplicitTCP = maps.Clone(previousTCP)
		delete(m.state.ExplicitTCP, name)
	}
	if incarnation == nil {
		delete(*index, name)
	} else {
		(*index)[name] = bytes.Clone(incarnation)
	}
	if err := m.SaveCheckpoint(); err != nil {
		*index = previous
		m.state.ExplicitTCP = previousTCP
		m.state.DeletePending = pending
		m.state.CreatePending = creation
		return err
	}
	return nil
}

func (m *process) parent(ctx context.Context, name string, owned []byte, ref *pb.PolicyRef, stamp intent, current func() bool) error {
	desired := ref != nil
	state, version, err := ReadParent(ctx, m.client, name)
	if status.Code(err) == codes.NotFound {
		if !current() {
			return errIncomplete
		}
		if !desired {
			return m.remember(pb.Kind_KIND_SERVICE, name, nil)
		}
		permit, err := m.permit(ctx, pb.Kind_KIND_SERVICE, name, current)
		if err != nil {
			return err
		}
		result, err := m.client.CreateService(ctx, &pb.CreateServiceRequest{Name: name, Permit: permit, PolicyRef: ref})
		if err != nil {
			return err
		}
		accepted := result.GetAccepted()
		if accepted == nil || accepted.Validate() != nil {
			return errIncomplete
		}
		return m.remember(pb.Kind_KIND_SERVICE, name, accepted.Incarnation)
	}
	if err != nil {
		return err
	}
	// An existing external parent satisfies presence but never grants deletion rights.
	if desired && owned == nil {
		if !proto.Equal(state.PolicyRef, ref) {
			return errIncomplete
		}
		return nil
	}
	if !bytes.Equal(owned, version.Incarnation) {
		return errIncomplete
	}
	if desired {
		if proto.Equal(state.PolicyRef, ref) {
			return nil
		}
		if !current() {
			return errIncomplete
		}
		_, err = m.client.UpdateService(ctx, &pb.UpdateServiceRequest{Name: name, ExpectedToken: version.Token, PolicyRef: ref})
		return err
	}
	decision := ServiceRemoval{Name: name, Owner: m.config.Owner, Version: stamp.Version(), Digest: stamp.Digest(), Owned: version}
	if err := checkEmptyOwnedService(ctx, m.client, decision, func(ServiceRemoval) bool { return current() }); err != nil {
		return err
	}
	return m.DeleteOwned(ctx, pb.Kind_KIND_SERVICE, name, version, current)
}

// A missing parent inventory never authorizes removal, even if the VIP list is empty.
func (m *process) ReconcileOnce(parent context.Context) error {
	ctx, cancel := m.readContext(parent, m.config.Timeout)
	defer cancel()
	lock, err := LockIntent(m.config.Services)
	if err != nil {
		return err
	}
	defer lock.Close()
	snapshot, stamp, err := m.config.Snapshot()
	if err != nil || snapshot.Parents == nil {
		return err
	}
	if err := m.Accept(stamp); err != nil {
		return err
	}
	if m.progress.Stamp != stamp {
		m.progress = inventoryProgress{Stamp: stamp}
	}
	defer func() {
		if ctx.Err() == nil {
			m.progress = inventoryProgress{}
		}
	}()
	current := func() bool {
		_, latest, err := m.config.Snapshot()
		return ctx.Err() == nil && err == nil && latest == stamp && sameFile(lock) && m.Accept(stamp) == nil
	}
	if err := m.resolveCreation(ctx, current); err != nil {
		return err
	}
	if err := m.resolveDeletion(ctx, snapshot, current); err != nil {
		if err == errDeleteInFlight && snapshot.HasInventory() {
			return errors.Join(err, m.reconcileUnaffected(ctx, snapshot, current))
		}
		return err
	}
	m.progress.Unaffected = 0
	m.checkpoint <- struct{}{}
	owned := maps.Clone(m.state.Parents)
	<-m.checkpoint
	var failures error
	for idx, name := range slices.Sorted(maps.Keys(snapshot.Parents)) {
		id := owned[name]
		delete(owned, name)
		if idx < m.progress.Parent {
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		failures = errors.Join(failures, m.parent(ctx, name, id, snapshot.Policies[name], stamp, current))
		if failures == nil {
			m.progress.Parent++
		}
		if m.state.CreatePending != nil {
			return failures
		}
	}
	if failures != nil {
		return failures
	}
	if snapshot.HasInventory() {
		if err := m.removeObsolete(ctx, snapshot, current); err != nil {
			return err
		}
		if err := m.inventoryOnce(ctx, snapshot, current); err != nil {
			return err
		}
	}
	for _, name := range slices.Sorted(maps.Keys(owned)) {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		failures = errors.Join(failures, m.parent(ctx, name, owned[name], nil, stamp, current))
		if m.state.DeletePending != nil {
			return failures
		}
	}
	return failures
}

func (m *process) reconcileParents(ctx context.Context) error {
	for ctx.Err() == nil {
		if err := m.ReconcileOnce(ctx); err != nil {
			m.log.Warn("service reconciliation failed", zap.Error(err))
		}
		select {
		case <-ctx.Done():
			return nil
		case <-time.After(m.config.Interval):
		}
	}
	return nil
}
