//go:build linux && (amd64 || arm64)

// Package dscpshm builds dscp module configurations in shared memory
// without cgo: a module header, a source and a destination prefix tree
// per address family, and the marking the dataplane applies to the
// packets the trees select.
package dscpshm

import (
	"errors"
	"fmt"
	"net/netip"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/lpm"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
)

const (
	moduleType = "dscp"
	configSize = unsafe.Sizeof(layout.DscpModuleConfig{})
)

// The largest marking mode and the largest six-bit mark a configuration
// holds.
const (
	maxFlag = layout.DscpMarkAlways
	maxMark = layout.DscpMarkMask >> layout.DscpMarkShift
)

// ErrInvalidConfig marks a configuration the build cannot take.
var ErrInvalidConfig = errors.New("invalid dscp config")

// Config is what a dscp configuration selects and how it marks.
type Config struct {
	// SourcePrefixes4 and SourcePrefixes6 select packets by source.
	SourcePrefixes4 []netip.Prefix
	SourcePrefixes6 []netip.Prefix
	// DestinationPrefixes4 and DestinationPrefixes6 select packets by
	// destination.
	DestinationPrefixes4 []netip.Prefix
	DestinationPrefixes6 []netip.Prefix
	// Flag is the marking mode: never, only a packet whose DSCP is zero,
	// or always.
	Flag uint8
	// Mark is the six-bit DSCP value a marked packet gets.
	Mark uint8
}

// NewConfig builds a dscp configuration in the agent's memory.
//
// A packet is marked only when the configuration holds a prefix in either
// direction and every direction holding one matches the packet's address
// by a prefix of the packet's family; the other direction then leaves its
// address unrestricted, and a configuration without prefixes marks
// nothing. The module name, every prefix, the mode and the mark are
// checked before anything is allocated: a prefix naming no network or of
// the other family, a mode past always or a mark past six bits is refused
// as an invalid config, and a name its field cannot hold whole as an
// invalid name. A later failure destroys what the build took, the block
// included, and unlinks its memory contexts; an exhausted agent fails
// with the allocator's out-of-memory error.
func NewConfig(owner *agent.Agent, name string, config Config) (_ *layout.CpModule, err error) {
	if err := cpconfig.CheckModuleNames(moduleType, name); err != nil {
		return nil, err
	}
	if err := checkConfig(&config); err != nil {
		return nil, fmt.Errorf("dscp module %q: %w", name, err)
	}
	trees, err := insertPrefixes(&config)
	if err != nil {
		return nil, fmt.Errorf("dscp module %q: %w", name, err)
	}

	context := &owner.Agent.MemoryContext
	built := (*layout.DscpModuleConfig)(shmalloc.ContextAlloc(context, configSize))
	if built == nil {
		return nil, fmt.Errorf("allocate dscp module %q: %w", name, shmalloc.ErrNoMemory)
	}
	*built = layout.DscpModuleConfig{}
	if err := cpconfig.InitModule(&built.CpModule, owner, moduleType, name); err != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(built), configSize)
		return nil, err
	}
	// No registry or generation has seen the module, so a failure
	// destroys it at once.
	//
	// Every tree free is safe on a tree the build left zeroed.
	defer func() {
		if err != nil {
			destroy(built)
		}
	}()

	if err := buildTrees(built, trees); err != nil {
		return nil, fmt.Errorf("dscp module %q: %w", name, err)
	}
	if len(config.SourcePrefixes4) != 0 || len(config.SourcePrefixes6) != 0 {
		built.HasSourcePrefixes = 1
	}
	if len(config.DestinationPrefixes4) != 0 || len(config.DestinationPrefixes6) != 0 {
		built.HasDestinationPrefixes = 1
	}
	built.Dscp = layout.DscpConfig{Flag: config.Flag, Mark: config.Mark}
	return &built.CpModule, nil
}

// checkConfig refuses a configuration the build cannot take, before it
// allocates anything.
func checkConfig(config *Config) error {
	lists := []struct {
		Name     string
		Prefixes []netip.Prefix
		Is4      bool
	}{
		{"source ipv4", config.SourcePrefixes4, true},
		{"source ipv6", config.SourcePrefixes6, false},
		{"destination ipv4", config.DestinationPrefixes4, true},
		{"destination ipv6", config.DestinationPrefixes6, false},
	}
	for _, list := range lists {
		for idx, prefix := range list.Prefixes {
			if !prefix.IsValid() || prefix.Addr().Is4() != list.Is4 {
				return fmt.Errorf("%w: %s prefix %d %s", ErrInvalidConfig, list.Name, idx, prefix)
			}
		}
	}
	if uint64(config.Flag) > maxFlag {
		return fmt.Errorf("%w: flag %d must be in range 0..%d", ErrInvalidConfig, config.Flag, maxFlag)
	}
	if uint64(config.Mark) > maxMark {
		return fmt.Errorf("%w: mark %d must be in range 0..%d", ErrInvalidConfig, config.Mark, maxMark)
	}
	return nil
}

// insertPrefixes maps the addresses of every prefix to a match in Go
// memory, in the tree of its direction and family: source before
// destination and IPv4 before IPv6.
func insertPrefixes(config *Config) ([4]*lpm.Builder, error) {
	lists := [4]struct {
		Name     string
		Prefixes []netip.Prefix
	}{
		{"source", config.SourcePrefixes4},
		{"source", config.SourcePrefixes6},
		{"destination", config.DestinationPrefixes4},
		{"destination", config.DestinationPrefixes6},
	}
	var trees [4]*lpm.Builder
	for idx, list := range lists {
		trees[idx] = lpm.NewBuilder()
		for _, prefix := range list.Prefixes {
			if err := trees[idx].InsertPrefix(prefix, 1); err != nil {
				return trees, fmt.Errorf("add %s prefix %s: %w", list.Name, prefix, err)
			}
		}
	}
	return trees, nil
}

// buildTrees builds the four prefix trees under the module's memory
// context, in the dataplane's order and names, their pages virtual slices
// of the module.
func buildTrees(config *layout.DscpModuleConfig, trees [4]*lpm.Builder) error {
	entity := &config.CpModule.Entity
	built := [4]struct {
		Tree *layout.Lpm
		Name string
	}{
		{&config.SourceLpmV4, "source_lpm_v4"},
		{&config.SourceLpmV6, "source_lpm_v6"},
		{&config.DestinationLpmV4, "destination_lpm_v4"},
		{&config.DestinationLpmV6, "destination_lpm_v6"},
	}
	for idx, tree := range built {
		if err := trees[idx].Build(tree.Tree, &entity.MemoryContext, entity, tree.Name); err != nil {
			return err
		}
	}
	return nil
}
