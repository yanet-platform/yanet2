//go:build linux && (amd64 || arm64)

package forwardshm

import (
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shm"
)

// RuleCounterNames returns the names the rules of a configuration count
// under, each once, in the order the rules first name them.
//
// The module's generic counters and the names it only carries over from
// the configuration it replaced are left out.
func RuleCounterNames(module *layout.CpModule) []string {
	config := configOf(module)
	names := []string{}
	seen := map[uint64]struct{}{}
	for _, target := range unsafe.Slice(config.Targets.Get(), config.TargetCount) {
		if _, ok := seen[target.CounterId]; ok {
			continue
		}
		seen[target.CounterId] = struct{}{}
		names = append(names, shm.String(module.CounterRegistry.Counter(target.CounterId).Name[:]))
	}
	return names
}
