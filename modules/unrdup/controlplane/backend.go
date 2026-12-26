package unrdup

import (
	"golang.org/x/sync/semaphore"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

// moduleType identifies the unrdup module to the shared-memory agent.
const moduleType = "unrdup"

// backend publishes revisioned projections in shared memory without cgo.
type backend struct {
	writer  *semaphore.Weighted
	retired []*layout.CpModule
	History map[[32]byte]SavedBalance
	agent   *agent.Agent
	options []cpconfig.UpdateOption
}

// NewBackend creates a backend that operates on real shared memory
// through the agent.
//
// The update options reach every publication and delete; a dataplane
// whose workers take their contexts themselves needs none.
func NewBackend(owner *agent.Agent, options ...cpconfig.UpdateOption) *backend {
	return &backend{
		agent:   owner,
		writer:  semaphore.NewWeighted(1),
		History: map[[32]byte]SavedBalance{},
		options: options,
	}
}
