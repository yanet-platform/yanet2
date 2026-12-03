//go:build linux && (amd64 || arm64)

package nat64shm

import (
	"fmt"
	"sync/atomic"

	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/zone"
)

// MalformedPackets returns the count of malformed packets the dataplane
// dropped through the nat64 configuration of the name the instance
// publishes now.
//
// The lookup and the load see one generation, pinned so its configuration
// cannot be freed meanwhile, and take no lock. Every configuration starts
// its count from zero, so a replace resets it. A name the generation
// publishes no nat64 configuration under is not found.
func MalformedPackets(instance *zone.Instance, name string) (uint64, error) {
	generation, err := instance.Pin()
	if err != nil {
		return 0, err
	}
	defer generation.Release()

	module := generation.LookupModule(moduleType, name)
	if module == nil {
		return 0, fmt.Errorf("nat64 module %q: %w", name, cpconfig.ErrNotFound)
	}
	return atomic.LoadUint64(&configOf(module).Stats.MalformedPackets), nil
}
