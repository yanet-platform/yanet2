//go:build linux && (amd64 || arm64)

// Package nat64shm builds nat64 module configurations in shared memory
// without cgo, and reads the malformed-packet count the dataplane keeps in
// them.
//
// A configuration holds the module header, the /96 prefixes and the
// address mappings in growable arrays with the prefix trees that find
// them, the MTUs, the drop flags and the count.
package nat64shm

import (
	"encoding/binary"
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
	moduleType = "nat64"
	configSize = unsafe.Sizeof(layout.Nat64ModuleConfig{})
	// prefixSize is the length of the network of a /96 prefix.
	prefixSize = len(layout.Nat64Prefix{}.Prefix)
	// maxMTU is the largest value the MTU fields hold.
	maxMTU = 1<<(8*unsafe.Sizeof(layout.Nat64ModuleConfigMtu{}.Ipv4)) - 1
)

// ErrInvalidConfig marks a configuration the build cannot take.
var ErrInvalidConfig = errors.New("invalid nat64 configuration")

// Config is what a nat64 configuration translates by.
type Config struct {
	// Prefixes are the 12-byte networks of the /96 prefixes, in the order
	// the mappings name them by.
	Prefixes [][]byte
	Mappings []Mapping
	IPv4MTU  uint32
	IPv6MTU  uint32
	// DropUnknownPrefix drops an IPv6 packet whose unmapped source lies
	// in no prefix.
	DropUnknownPrefix bool
	// DropUnknownMapping drops a packet whose address no mapping holds.
	DropUnknownMapping bool
}

// Mapping maps an IPv4 address to an IPv6 one, synthesizing the other
// side's addresses in the prefix of its index.
type Mapping struct {
	IPv4        netip.Addr
	IPv6        netip.Addr
	PrefixIndex uint32
}

// NewConfig builds a nat64 configuration in the agent's memory: the
// prefixes, then the mappings, each grown into its array and mapped in
// Go memory into its trees, then the trees at their final size.
//
// A module name its field cannot hold whole is refused as an invalid name,
// a prefix not of 12 bytes, a mapping of no IPv4 address, of no IPv6 or an
// IPv4-mapped one or naming no prefix, and an MTU its field cannot hold as
// an invalid configuration, all before anything is allocated. An IPv6
// address in two mappings maps back to the later one's IPv4 address. A
// later failure frees what the build took and unlinks its memory contexts;
// an exhausted agent fails with the allocator's out-of-memory error.
func NewConfig(owner *agent.Agent, name string, config Config) (_ *layout.CpModule, err error) {
	if err := cpconfig.CheckModuleNames(moduleType, name); err != nil {
		return nil, err
	}
	if err := checkConfig(&config); err != nil {
		return nil, fmt.Errorf("nat64 module %q: %w", name, err)
	}
	trees, err := insertTrees(&config)
	if err != nil {
		return nil, fmt.Errorf("nat64 module %q: %w", name, err)
	}

	context := &owner.Agent.MemoryContext
	module := (*layout.Nat64ModuleConfig)(shmalloc.ContextAlloc(context, configSize))
	if module == nil {
		return nil, fmt.Errorf("allocate nat64 module %q: %w", name, shmalloc.ErrNoMemory)
	}
	*module = layout.Nat64ModuleConfig{}
	if err := cpconfig.InitModule(&module.CpModule, owner, moduleType, name); err != nil {
		shmalloc.ContextFree(context, unsafe.Pointer(module), configSize)
		return nil, err
	}
	// No registry or generation has seen the module, so a failure destroys
	// it at once.
	//
	// Every free of the walk is safe on a part the build left zeroed.
	defer func() {
		if err != nil {
			destroy(module)
		}
	}()

	for idx, prefix := range config.Prefixes {
		if err := addPrefix(module, prefix); err != nil {
			return nil, fmt.Errorf("nat64 module %q: add prefix %d: %w", name, idx, err)
		}
	}
	for idx := range config.Mappings {
		if err := addMapping(module, &config.Mappings[idx]); err != nil {
			return nil, fmt.Errorf("nat64 module %q: add mapping %d: %w", name, idx, err)
		}
	}
	if err := trees.Build(module); err != nil {
		return nil, fmt.Errorf("nat64 module %q: %w", name, err)
	}
	module.Prefixes.DropUnknownPrefix = config.DropUnknownPrefix
	module.Mappings.DropUnknownMapping = config.DropUnknownMapping
	module.Mtu.Ipv4 = uint16(config.IPv4MTU)
	module.Mtu.Ipv6 = uint16(config.IPv6MTU)
	return &module.CpModule, nil
}

// checkConfig refuses a configuration the build cannot take, before it
// allocates anything.
func checkConfig(config *Config) error {
	for idx, prefix := range config.Prefixes {
		if len(prefix) != prefixSize {
			return fmt.Errorf("%w: prefix %d is %d bytes, not %d", ErrInvalidConfig, idx, len(prefix), prefixSize)
		}
	}
	for idx, mapping := range config.Mappings {
		if !mapping.IPv4.Is4() {
			return fmt.Errorf("%w: mapping %d: %s is no ipv4 address", ErrInvalidConfig, idx, mapping.IPv4)
		}
		if !mapping.IPv6.Is6() || mapping.IPv6.Is4In6() {
			return fmt.Errorf("%w: mapping %d: %s is no pure ipv6 address", ErrInvalidConfig, idx, mapping.IPv6)
		}
		if uint64(mapping.PrefixIndex) >= uint64(len(config.Prefixes)) {
			return fmt.Errorf(
				"%w: mapping %d: prefix index %d of %d prefixes",
				ErrInvalidConfig, idx, mapping.PrefixIndex, len(config.Prefixes),
			)
		}
	}
	if config.IPv4MTU > maxMTU {
		return fmt.Errorf("%w: ipv4 mtu %d above %d", ErrInvalidConfig, config.IPv4MTU, maxMTU)
	}
	if config.IPv6MTU > maxMTU {
		return fmt.Errorf("%w: ipv6 mtu %d above %d", ErrInvalidConfig, config.IPv6MTU, maxMTU)
	}
	return nil
}

// nat64Trees are the three prefix trees of a nat64 configuration mapped
// in Go memory.
type nat64Trees struct {
	// V4ToV6 maps an IPv4 address to the index of its mapping.
	V4ToV6 *lpm.Builder
	// V6ToV4 maps an IPv6 address to the index of its mapping.
	V6ToV4 *lpm.Builder
	// V6Prefixes maps a 12-byte network to the index of its prefix.
	V6Prefixes *lpm.Builder
}

// insertTrees maps every prefix to its index and every mapping's
// addresses to its index, the IPv6 one first, in Go memory.
func insertTrees(config *Config) (*nat64Trees, error) {
	trees := &nat64Trees{
		V4ToV6:     lpm.NewBuilder(),
		V6ToV4:     lpm.NewBuilder(),
		V6Prefixes: lpm.NewBuilder(),
	}
	for idx, prefix := range config.Prefixes {
		if err := trees.V6Prefixes.Insert(prefix, prefix, uint32(idx)); err != nil {
			return nil, fmt.Errorf("add prefix %d: %w", idx, err)
		}
	}
	for idx := range config.Mappings {
		ip4, ip6 := config.Mappings[idx].IPv4.As4(), config.Mappings[idx].IPv6.As16()
		if err := trees.V6ToV4.Insert(ip6[:], ip6[:], uint32(idx)); err != nil {
			return nil, fmt.Errorf("add mapping %d: %w", idx, err)
		}
		if err := trees.V4ToV6.Insert(ip4[:], ip4[:], uint32(idx)); err != nil {
			return nil, fmt.Errorf("add mapping %d: %w", idx, err)
		}
	}
	return trees, nil
}

// Build builds the three trees under the module's memory context, in the
// dataplane's order and names, their pages virtual slices of the module.
func (m *nat64Trees) Build(config *layout.Nat64ModuleConfig) error {
	entity := &config.CpModule.Entity
	trees := []struct {
		Builder *lpm.Builder
		Tree    *layout.Lpm
		Name    string
	}{
		{m.V4ToV6, &config.Mappings.V4ToV6, "v4_to_v6"},
		{m.V6ToV4, &config.Mappings.V6ToV4, "v6_to_v4"},
		{m.V6Prefixes, &config.Prefixes.V6Prefixes, "v6_prefixes"},
	}
	for _, tree := range trees {
		if err := tree.Builder.Build(tree.Tree, &entity.MemoryContext, entity, tree.Name); err != nil {
			return err
		}
	}
	return nil
}

// addPrefix appends a 12-byte network to the prefixes.
func addPrefix(config *layout.Nat64ModuleConfig, prefix []byte) error {
	prefixes := config.Prefixes.Prefixes.Get()
	if !shmalloc.ExpandArray(&config.CpModule.Entity.MemoryContext, &prefixes, &config.Prefixes.Count) {
		return fmt.Errorf("grow the prefixes: %w", shmalloc.ErrNoMemory)
	}
	config.Prefixes.Prefixes.Set(prefixes)
	index := config.Prefixes.Count - 1
	entry := &unsafe.Slice(prefixes, config.Prefixes.Count)[index]
	*entry = layout.Nat64Prefix{Prefix: [prefixSize]byte(prefix)}
	return nil
}

// addMapping appends a mapping.
func addMapping(config *layout.Nat64ModuleConfig, mapping *Mapping) error {
	list := config.Mappings.List.Get()
	if !shmalloc.ExpandArray(&config.CpModule.Entity.MemoryContext, &list, &config.Mappings.Count) {
		return fmt.Errorf("grow the mappings: %w", shmalloc.ErrNoMemory)
	}
	config.Mappings.List.Set(list)
	index := config.Mappings.Count - 1
	ip4, ip6 := mapping.IPv4.As4(), mapping.IPv6.As16()
	// The dataplane reads the IPv4 address in network byte order.
	unsafe.Slice(list, config.Mappings.Count)[index] = layout.Ip4to6{
		Ip4:         binary.NativeEndian.Uint32(ip4[:]),
		Ip6:         ip6,
		PrefixIndex: uint64(mapping.PrefixIndex),
	}
	return nil
}
