//go:build linux && (amd64 || arm64)

// Package decapshm builds decap module configurations in shared memory
// without cgo: a module header and two prefix trees the dataplane matches
// the outer destination address against.
package decapshm

import (
	"errors"
	"fmt"
	"net/netip"
	"unsafe"

	"github.com/yanet-platform/xnetip"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/lpm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

// moduleType is the dataplane module a decap configuration configures.
const moduleType = "decap"

// configSize is the size of the block a decap configuration takes from
// its agent.
const configSize = unsafe.Sizeof(layout.DecapModuleConfig{})

// ErrInvalidPrefix marks a prefix that names no network.
var ErrInvalidPrefix = errors.New("invalid prefix")

// NewConfig builds a decap configuration in the agent's memory whose
// module decapsulates packets with an outer destination in a prefix.
//
// It maps every prefix in Go memory first and then builds each family's
// prefix tree at its final size. A name its field cannot hold whole and a
// prefix naming no network are refused before allocation. A failure frees
// what the build took and unlinks its memory contexts. An exhausted agent
// fails with the allocator's out-of-memory error.
func NewConfig(owner *agent.Agent, name string, prefixes []netip.Prefix) (*layout.CpModule, error) {
	if err := cpconfig.CheckModuleNames(moduleType, name); err != nil {
		return nil, err
	}
	trees := [2]*lpm.Builder{lpm.NewBuilder(), lpm.NewBuilder()}
	for idx, prefix := range prefixes {
		if !prefix.IsValid() {
			return nil, fmt.Errorf("%w %d of decap module %q: %s", ErrInvalidPrefix, idx, name, prefix)
		}
		if err := addPrefix(trees, prefix); err != nil {
			return nil, fmt.Errorf("add prefix %s to decap module %q: %w", prefix, name, err)
		}
	}

	config, err := newConfig(owner, name)
	if err != nil {
		return nil, err
	}
	if err := buildData(config, trees); err != nil {
		err = fmt.Errorf("build decap module %q: %w", name, err)
		return nil, errors.Join(err, FreeConfig(&config.CpModule))
	}
	return &config.CpModule, nil
}

// FreeConfig frees a decap configuration no generation holds.
//
// One a generation holds is refused as still referenced, and nothing is
// freed. The release of the agent's hold reclaims the agent when a later
// attach superseded it during the free.
func FreeConfig(module *layout.CpModule) error {
	if err := cpconfig.TryDestroyModule(module); err != nil {
		return err
	}
	owner := module.Entity.Agent.Get()
	destroy(configOf(module))
	cpconfig.DestroyReleased(owner)
	return nil
}

// configOf returns the decap configuration a module header opens.
func configOf(module *layout.CpModule) *layout.DecapModuleConfig {
	offset := unsafe.Offsetof(layout.DecapModuleConfig{}.CpModule)
	return (*layout.DecapModuleConfig)(unsafe.Add(unsafe.Pointer(module), -int(offset)))
}

// newConfig allocates a decap configuration with zeroed prefix trees in
// the agent's memory.
//
// A header that cannot be prepared returns the block.
func newConfig(owner *agent.Agent, name string) (*layout.DecapModuleConfig, error) {
	context := &owner.Agent.MemoryContext
	config := (*layout.DecapModuleConfig)(shmalloc.ContextAlloc(context, configSize))
	if config == nil {
		return nil, fmt.Errorf("allocate decap module %q: %w", name, shmalloc.ErrNoMemory)
	}
	*config = layout.DecapModuleConfig{}
	if err := cpconfig.InitModule(&config.CpModule, owner, moduleType, name); err != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(config), configSize)
		return nil, err
	}
	return config, nil
}

// destroy frees a decap configuration's prefix trees, its header and its
// block.
func destroy(config *layout.DecapModuleConfig) {
	entity := &config.CpModule.Entity
	lpm.Free(&config.Prefixes4, entity)
	lpm.Free(&config.Prefixes6, entity)
	owner := entity.Agent.Get()
	cpconfig.FiniModule(&config.CpModule)
	shmalloc.ContextFree(&owner.MemoryContext, unsafe.Pointer(config), configSize)
}

// buildData builds the IPv4 and the IPv6 prefix tree under the module's
// memory context, its pages virtual slices of the module.
//
// A failure leaves the trees to the free.
func buildData(config *layout.DecapModuleConfig, trees [2]*lpm.Builder) error {
	entity := &config.CpModule.Entity
	if err := trees[0].Build(&config.Prefixes4, &entity.MemoryContext, entity, "prefixes4"); err != nil {
		return err
	}
	return trees[1].Build(&config.Prefixes6, &entity.MemoryContext, entity, "prefixes6")
}

// addPrefix maps the addresses of a valid prefix to decapsulation in the
// tree of its family, the IPv4 one first.
//
// The range starts at the prefix's address as written, host bits
// included, and ends at the last address of its network.
func addPrefix(trees [2]*lpm.Builder, prefix netip.Prefix) error {
	network, _ := xnetip.NetworkFromPrefix(prefix)
	from := prefix.Addr().AsSlice()
	to := network.LastAddr().AsSlice()
	if prefix.Addr().Is4() {
		return trees[0].Insert(from, to, 1)
	}
	return trees[1].Insert(from, to, 1)
}
