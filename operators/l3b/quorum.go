package l3boperator

import (
	"context"
	"encoding/hex"
	"maps"
	"math"

	pb "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2"
)

// QuorumPolicy binds each independent weight to its VS and real incarnations.
type QuorumPolicy struct {
	Threshold  uint64                             `yaml:"threshold"`
	Hysteresis uint64                             `yaml:"hysteresis"`
	Weights    map[string]map[string]uint64       `yaml:"weights"`
	Dynamic    map[string]map[string]QuorumSource `yaml:"dynamic"`
}

type QuorumSource struct {
	Assignment string `yaml:"assignment"`
	Revision   string `yaml:"revision"`
	Checker    string `yaml:"checker"`
}

func (m QuorumPolicy) Validate() error {
	threshold := max(m.Threshold, 1)
	if m.Hysteresis > threshold || threshold > math.MaxUint64-m.Hysteresis {
		return errIncomplete
	}
	for service, sources := range m.Dynamic {
		for real, source := range sources {
			if _, static := m.Weights[service][real]; static || source.Assignment == "" || source.Revision == "" || source.Checker == "" {
				return errIncomplete
			}
		}
	}
	return nil
}

// Quorum tracks hysteresis across coherent observations of the same VIP.
type Quorum struct {
	members map[string]string
	up      map[string]bool
}

func (m Quorum) Snapshot() Quorum {
	m.up = maps.Clone(m.up)
	return m
}

func (m *Quorum) Restore(prior Quorum) {
	if maps.Equal(m.members, prior.members) {
		*m = prior
	} else {
		*m = Quorum{}
	}
}

// ObserveMembership invalidates prior evidence even if the next read fails.
func (m *Quorum) ObserveMembership(names []string) {
	if len(names) != len(m.members) {
		*m = Quorum{}
		return
	}
	for _, name := range names {
		if _, ok := m.members[name]; !ok {
			*m = Quorum{}
			return
		}
	}
}

// Check requires both live quorum and a usable selector for each contributor.
func (m *Quorum) Check(ctx context.Context, client pb.L3BServiceClient, target ServingTarget, policy QuorumPolicy, clock func() uint64) (uint64, error) {
	threshold, band := policy.Threshold, policy.Hysteresis
	if threshold == 0 {
		threshold = 1
	}
	if band > threshold || threshold > math.MaxUint64-band || clock == nil {
		return 0, errIncomplete
	}
	members := map[string]string{}
	for _, service := range target.Services {
		members[service.Ref.GetName()] = hex.EncodeToString(service.Ref.GetIncarnation())
	}
	if !maps.Equal(m.members, members) {
		m.members = members
		m.up = map[string]bool{}
	}
	weights := map[string]uint64{}
	deadline := uint64(math.MaxUint64)
	until, err := checkServing(ctx, client, target, clock, func(service ServingVS, real *pb.RealRuntime) error {
		name := service.Ref.Name
		identity := hex.EncodeToString(real.Real.Incarnation)
		weight, static := policy.Weights[members[name]][identity]
		source, dynamic := policy.Dynamic[members[name]][identity]
		if static == dynamic || dynamic != (real.Quorum != nil) || real.Health != pb.Availability_AVAILABILITY_AVAILABLE || real.HealthEligible == nil {
			return errIncomplete
		}
		if dynamic {
			observation := real.Quorum
			if source.Assignment == "" || source.Checker == "" || source.Revision == "" || string(observation.AssignmentId) != source.Assignment || string(observation.ConfigRevision) != source.Revision || string(observation.CheckerId) != source.Checker {
				return errIncomplete
			}
			if real.GetHealthEligible() {
				if observation.Weight == nil || observation.DeadlineMs == nil {
					return errIncomplete
				}
				weight = uint64(observation.GetWeight())
				deadline = min(deadline, observation.GetDeadlineMs())
			}
		}
		if real.GetHealthEligible() {
			if weight > math.MaxUint64-weights[name] || real.GetDeadlineMs() == 0 {
				return errIncomplete
			}
			weights[name] += weight
			deadline = min(deadline, real.GetDeadlineMs())
		}
		return nil
	})
	if err != nil {
		return 0, err
	}
	now := clock()
	if now >= deadline || (until != 0 && now >= until) {
		return 0, errIncomplete
	}
	until = min(until, deadline)
	ready := until != 0
	for name := range members {
		weight := weights[name]
		switch {
		case weight == 0 || weight < threshold-band:
			m.up[name] = false
		case weight >= threshold+band:
			m.up[name] = true
		}
		ready = ready && m.up[name]
	}
	if !ready {
		return 0, errIncomplete
	}
	return until, nil
}
