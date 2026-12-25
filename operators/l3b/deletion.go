package l3boperator

import (
	"bytes"
	"context"
	"fmt"

	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

var errDeleteInFlight = fmt.Errorf("previous deletion may still commit: %w", errIncomplete)

// Only one deletion can be in flight across inventory passes.
type PendingDeletion struct {
	Kind               pb.Kind
	Name               string
	Incarnation, Token []byte
	Version            uint64
	Digest             [32]byte
}

func (m *PendingDeletion) Managed(config *Config) bool {
	return config.ManageParents && (m.Kind == pb.Kind_KIND_SERVICE || config.ManageInventory)
}

func (m *process) StageDeletion(pending *PendingDeletion) error {
	m.checkpoint <- struct{}{}
	defer func() { <-m.checkpoint }()
	previous := m.state.DeletePending
	if pending != nil {
		if previous != nil && (previous.Kind != pending.Kind || previous.Name != pending.Name ||
			!bytes.Equal(previous.Incarnation, pending.Incarnation) || !bytes.Equal(previous.Token, pending.Token)) {
			return errIncomplete
		}
		if pending.Kind == pb.Kind_KIND_MODULE_CONFIG {
			// The VIP loops retain unconfirmed withdrawals independently of this module.
			m.routesMu.Lock()
			for address := range m.advertised {
				if m.config.Managed[address.String()] == pending.Name {
					m.routesMu.Unlock()
					return errIncomplete
				}
			}
			m.routesMu.Unlock()
		}
		pending.Version, pending.Digest = m.state.Version, m.state.Digest
	}
	m.state.DeletePending = pending
	if err := m.SaveCheckpoint(); err != nil {
		m.state.DeletePending = previous
		return err
	}
	return nil
}

func (m *process) DeleteOwned(ctx context.Context, kind pb.Kind, name string, version *pb.AcceptedVersion, current func() bool) error {
	// A rejected retry says nothing about the first request still in transit.
	retry := m.state.DeletePending != nil
	pending := &PendingDeletion{Kind: kind, Name: name, Incarnation: bytes.Clone(version.Incarnation), Token: bytes.Clone(version.Token)}
	if err := m.StageDeletion(pending); err != nil {
		return err
	}
	if !current() || ctx.Err() != nil {
		if !retry {
			if err := m.StageDeletion(nil); err != nil {
				return err
			}
		}
		return errIncomplete
	}
	var err error
	switch kind {
	case pb.Kind_KIND_SERVICE:
		_, err = m.client.DeleteService(ctx, &pb.DeleteServiceRequest{Name: name, ExpectedToken: version.Token})
	case pb.Kind_KIND_MODULE_CONFIG:
		_, err = m.client.DeleteModuleConfig(ctx, &pb.DeleteModuleConfigRequest{Name: name, ExpectedToken: version.Token})
	case pb.Kind_KIND_VIRTUAL_SERVICE:
		_, err = m.client.DeleteVirtualService(ctx, &pb.DeleteVirtualServiceRequest{Name: name, ExpectedToken: version.Token})
	default:
		return errIncomplete
	}
	if err != nil {
		if !retry && status.Code(err) == codes.FailedPrecondition {
			if failure := m.StageDeletion(nil); failure != nil {
				return failure
			}
		}
		return err
	}
	return m.remember(kind, name, nil)
}

func (m *process) resolveDeletion(ctx context.Context, snapshot *ServicesSnapshot, current func() bool) error {
	m.checkpoint <- struct{}{}
	pending := m.state.DeletePending
	version, digest := m.state.Version, m.state.Digest
	<-m.checkpoint
	if pending == nil {
		return nil
	}
	if pending.Kind != pb.Kind_KIND_SERVICE && !snapshot.HasInventory() {
		return errIncomplete
	}
	if pending.Version == 0 || pending.Version > version || pending.Version == version && pending.Digest != digest ||
		len(pending.Incarnation) == 0 || len(pending.Token) == 0 {
		return errIncomplete
	}
	name := pending.Name
	var actual *pb.AcceptedVersion
	var err error
	var keep bool
	switch pending.Kind {
	case pb.Kind_KIND_SERVICE:
		if snapshot.Parents == nil || !bytes.Equal(m.state.Parents[name], pending.Incarnation) {
			return errIncomplete
		}
		_, keep = snapshot.Parents[name]
		_, actual, err = ReadParent(ctx, m.client, name)
	case pb.Kind_KIND_MODULE_CONFIG:
		if !bytes.Equal(m.state.Modules[name], pending.Incarnation) {
			return errIncomplete
		}
		_, keep = snapshot.Modules()[name]
		_, actual, err = acceptedModule(ctx, m.client, name)
	case pb.Kind_KIND_VIRTUAL_SERVICE:
		if !bytes.Equal(m.state.Virtual[name], pending.Incarnation) {
			return errIncomplete
		}
		_, keep = snapshot.VirtualServices()[name]
		var service *acceptedService
		service, err = m.readVirtual(ctx, name)
		if err == nil {
			actual = service.Version
			// A replacement can resume its own irreversible retirement. A
			// different intent still has to resolve the outstanding delete.
			if service.Descriptor.Retiring && pending.Version == version && pending.Digest == digest {
				keep = false
			}
		}
	default:
		return errIncomplete
	}
	if !current() {
		return errIncomplete
	}
	if status.Code(err) == codes.NotFound {
		return m.remember(pending.Kind, name, nil)
	}
	if err != nil {
		return err
	}
	if !bytes.Equal(actual.Incarnation, pending.Incarnation) {
		return errIncomplete
	}
	if !bytes.Equal(actual.Token, pending.Token) {
		return m.StageDeletion(nil)
	}
	// An unchanged token cannot rule out a late commit after a lost response.
	if keep {
		return errDeleteInFlight
	}
	if pending.Kind == pb.Kind_KIND_SERVICE {
		decision := ServiceRemoval{Name: name, Owner: m.config.Owner, Version: version, Digest: digest, Owned: actual}
		if err := checkEmptyOwnedService(ctx, m.client, decision, func(ServiceRemoval) bool { return current() }); err != nil {
			return err
		}
	}
	if pending.Kind == pb.Kind_KIND_MODULE_CONFIG {
		return m.applyModule(ctx, name, snapshot, current)
	}
	return m.DeleteOwned(ctx, pending.Kind, name, actual, current)
}
