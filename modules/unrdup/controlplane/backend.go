package unrdup

import (
	"github.com/yanet-platform/xnetip"
	"golang.org/x/sync/semaphore"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/modules/unrdup/controlplane/unrdupshm"
)

// moduleType identifies the unrdup module to the shared-memory agent.
const moduleType = "unrdup"

// backend publishes revisioned projections in shared memory without cgo.
type backend struct {
	writer    *semaphore.Weighted
	retired   []*layout.CpModule
	withdrawn map[[32]byte]bool
	agent     *agent.Agent
	options   []cpconfig.UpdateOption
}

// NewBackend creates a backend that operates on real shared memory
// through the agent.
//
// The update options reach every publication and delete; a dataplane
// whose workers take their contexts themselves needs none.
func NewBackend(owner *agent.Agent, options ...cpconfig.UpdateOption) *backend {
	return NewBackendWithHistory(owner, nil, options...)
}

// NewBackendWithHistory takes exclusive ownership of the instance's retired IDs.
func NewBackendWithHistory(owner *agent.Agent, history map[[32]byte]bool, options ...cpconfig.UpdateOption) *backend {
	if history == nil {
		history = map[[32]byte]bool{}
	}
	return &backend{
		agent:     owner,
		writer:    semaphore.NewWeighted(1),
		withdrawn: history,
		options:   options,
	}
}

func (m *backend) build(name string, payload *ModuleConfig) (*layout.CpModule, error) {
	var source4 xnetip.Network4
	var source6 xnetip.Network6
	for _, source := range payload.Sources() {
		if network, ok := source.IPv4(); ok {
			source4 = network
		} else if network, ok := source.IPv6(); ok {
			source6 = network
		}
	}

	return unrdupshm.NewConfig(m.agent, name, source4, source6, payload.Services)
}
