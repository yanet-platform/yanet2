//go:build linux && (amd64 || arm64)

// Package nat64shm builds nat64s module configurations in shared memory
// without cgo.
//
// A configuration holds the module header, the NAT64 prefixes, the public
// IPv4 pool kept sorted, the translated source-port window, the session
// lifetimes, the MTU limits, the ids of its counters and its link to the
// session map, which it names and never owns.
package nat64shm

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"slices"
	"unsafe"

	"github.com/yanet-platform/yanet2/controlplane/native/agent"
	"github.com/yanet-platform/yanet2/controlplane/native/cpconfig"
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
	"github.com/yanet-platform/yanet2/controlplane/native/shmalloc"
	"github.com/yanet-platform/yanet2/objects/fwstate/controlplane/fwstatemapshm"
)

const (
	moduleType = "nat64s"
	configSize = unsafe.Sizeof(layout.Nat64sModuleConfig{})
	// prefixLength is the length of the network of a /96 prefix.
	prefixLength = len(layout.Nat64stateValue{}.Prefix)

	// MaxPrefixes is the largest number of NAT64 prefixes one config holds.
	//
	// Every packet scans them for its source and again for its destination, so
	// their count bounds what a packet costs.
	MaxPrefixes = 16

	// MinUDPTimeout, MinTCPTransitoryTimeout and MinTCPEstablishedTimeout are
	// the least lifetimes in seconds the build accepts.
	//
	// They are the smallest ones RFC 6146 section 4 states for the UDP, the
	// transitory TCP and the established TCP lifetime. The ICMP query
	// lifetime has no least one.
	MinUDPTimeout            = 120
	MinTCPTransitoryTimeout  = 240
	MinTCPEstablishedTimeout = 7440

	// PortWindowHiMax is the largest exclusive upper bound of the port window.
	//
	// It lies one past the last port a 16-bit field carries.
	PortWindowHiMax = 65536

	// The defaults of the port window, the ports 1024 to 65535.
	defaultPortLo = 1024
	defaultPortHi = PortWindowHiMax

	// The smallest MTU limits the translator works with, in bytes.
	//
	// Every IPv4 link must take a 68-byte datagram (RFC 791) and every IPv6
	// link a 1280-byte packet (RFC 8200).
	MinIPv4MTU = 68
	MinIPv6MTU = 1280

	// The MTU limits a zero selects: unset, they would leave the translation
	// without its MTU handling.
	defaultIPv4MTU = 1450
	defaultIPv6MTU = 1280
)

// ErrInvalidConfig marks a configuration the build cannot take.
var ErrInvalidConfig = errors.New("invalid nat64s configuration")

// counterNames are the counters a configuration registers, in the order
// of the module's counter slots.
var counterNames = []string{
	"nat64s_translated_v6_to_v4",
	"nat64s_translated_v4_to_v6",
	"nat64s_wan_state_miss",
	"nat64s_no_state_link",
	"nat64s_pool_empty",
	"nat64s_no_prefix",
	"nat64s_hairpin_loop",
	"nat64s_not_syn",
	"nat64s_insert_failed",
	"nat64s_fragmented",
	"nat64s_malformed",
	"nat64s_icmp_unsupported",
	"nat64s_non_global",
	"nat64s_session_gone",
	"nat64s_hairpinned",
	"nat64s_hairpin_missed",
}

// Timeouts are the session lifetimes of a configuration, in seconds; zero
// selects the default of each.
type Timeouts struct {
	UDP            uint16
	ICMP           uint16
	TCPTransitory  uint16
	TCPEstablished uint16
}

// Config is what a nat64s configuration translates by.
type Config struct {
	// Prefixes are the 12-byte networks of the NAT64 prefixes.
	Prefixes [][]byte
	// Pool is the public IPv4 pool.
	Pool []netip.Addr
	// PortLo and PortHi bound the translated source-port window.
	//
	// The lower bound is included and the upper excluded; both zero select the
	// default window.
	PortLo   uint32
	PortHi   uint32
	Timeouts Timeouts
	// IPv4MTU and IPv6MTU are the MTU limits in bytes; zero selects the
	// default of each.
	IPv4MTU uint16
	IPv6MTU uint16
	// Map names the session map the configuration links; required.
	Map string
}

// NewConfig builds a nat64s configuration in the agent's memory.
//
// It takes the counters, then the link to the session map, then the prefixes
// and the sorted pool in their arrays; a zero left unset selects the default
// of the port window, a lifetime or an MTU limit. The map name resolves when
// the configuration is published. An invalid name or configuration is refused
// before anything is allocated, a later failure frees what the build took,
// and an exhausted agent fails with the allocator's out-of-memory error.
func NewConfig(owner *agent.Agent, name string, config Config) (_ *layout.CpModule, err error) {
	if err := checkConfig(name, &config); err != nil {
		return nil, err
	}

	agentContext := &owner.Agent.MemoryContext
	module := (*layout.Nat64sModuleConfig)(shmalloc.ContextAlloc(agentContext, configSize))
	if module == nil {
		return nil, fmt.Errorf("allocate nat64s module %q: %w", name, shmalloc.ErrNoMemory)
	}
	*module = layout.Nat64sModuleConfig{}
	if err := cpconfig.InitModule(&module.CpModule, owner, moduleType, name); err != nil {
		shmalloc.ContextFree(agentContext, unsafe.Pointer(module), configSize)
		return nil, err
	}
	// No registry or generation has seen the module, so a failure destroys it at
	// once.
	//
	// Every free of the walk is safe on a part left zeroed.
	defer func() {
		if err != nil {
			destroy(module)
		}
	}()

	for slot, counter := range counterNames {
		id, err := cpconfig.RegisterCounter(&module.CpModule.CounterRegistry, counter, 1)
		if err != nil {
			return nil, fmt.Errorf("nat64s module %q: register counter %q: %w", name, counter, err)
		}
		module.CounterIds[slot] = id
	}

	link, err := cpconfig.LinkObject(&module.CpModule, fwstatemapshm.KindNAT64.ObjectType(), config.Map)
	if err != nil {
		return nil, fmt.Errorf("nat64s module %q: link map %q: %w", name, config.Map, err)
	}
	module.MapObjectLinkIdx = link

	if len(config.Prefixes) > 0 {
		prefixes, ok := shmalloc.AllocArray[byte](&module.CpModule.Entity.MemoryContext, uint64(len(config.Prefixes))*uint64(prefixLength))
		if !ok {
			return nil, fmt.Errorf("nat64s module %q: allocate %d prefixes: %w", name, len(config.Prefixes), shmalloc.ErrNoMemory)
		}
		for idx, prefix := range config.Prefixes {
			copy(prefixes[idx*prefixLength:], prefix)
		}
		module.Prefixes.List.Set(&prefixes[0])
		module.Prefixes.Count = uint64(len(config.Prefixes))
	}

	if len(config.Pool) > 0 {
		pool := poolWords(config.Pool)
		addresses, ok := shmalloc.AllocArray[uint32](&module.CpModule.Entity.MemoryContext, uint64(len(pool)))
		if !ok {
			return nil, fmt.Errorf("nat64s module %q: allocate %d pool addresses: %w", name, len(pool), shmalloc.ErrNoMemory)
		}
		copy(addresses, pool)
		module.Pool.Pool.Set(&addresses[0])
		module.Pool.Count = uint64(len(pool))
	}

	portLo, portHi := config.PortLo, config.PortHi
	if portLo == 0 && portHi == 0 {
		portLo, portHi = defaultPortLo, defaultPortHi
	}
	module.PortLo = portLo
	module.PortHi = portHi
	module.Timeouts = layout.Nat64stateTimeouts{
		UdpTimeout:     config.Timeouts.UDP,
		IcmpTimeout:    config.Timeouts.ICMP,
		TcpTransitory:  config.Timeouts.TCPTransitory,
		TcpEstablished: config.Timeouts.TCPEstablished,
	}
	module.Mtu.Ipv4 = config.IPv4MTU
	module.Mtu.Ipv6 = config.IPv6MTU
	if module.Mtu.Ipv4 == 0 {
		module.Mtu.Ipv4 = defaultIPv4MTU
	}
	if module.Mtu.Ipv6 == 0 {
		module.Mtu.Ipv6 = defaultIPv6MTU
	}
	return &module.CpModule, nil
}

// poolWords returns the pool's addresses as the words the shared memory
// holds, each its four bytes in network order, sorted ascending.
func poolWords(pool []netip.Addr) []uint32 {
	words := make([]uint32, len(pool))
	for idx, address := range pool {
		octets := address.As4()
		words[idx] = binary.NativeEndian.Uint32(octets[:])
	}
	slices.Sort(words)
	return words
}

// checkConfig refuses a configuration the build cannot take, before it
// allocates anything.
func checkConfig(name string, config *Config) error {
	if err := cpconfig.CheckModuleNames(moduleType, name); err != nil {
		return err
	}
	if config.Map == "" {
		return fmt.Errorf("%w: nat64s module %q: no session map named", ErrInvalidConfig, name)
	}
	if err := cpconfig.CheckLinkedObjectNames(fwstatemapshm.KindNAT64.ObjectType(), config.Map); err != nil {
		return err
	}
	if len(config.Prefixes) > MaxPrefixes {
		return fmt.Errorf("%w: nat64s module %q: %d prefixes, at most %d", ErrInvalidConfig, name, len(config.Prefixes), MaxPrefixes)
	}
	for idx, prefix := range config.Prefixes {
		if len(prefix) != prefixLength {
			return fmt.Errorf("%w: nat64s module %q: prefix %d is %d bytes, not %d", ErrInvalidConfig, name, idx, len(prefix), prefixLength)
		}
	}
	for idx, address := range config.Pool {
		if !address.Is4() {
			return fmt.Errorf("%w: nat64s module %q: pool address %d is no ipv4 address", ErrInvalidConfig, name, idx)
		}
	}
	if config.PortLo != 0 || config.PortHi != 0 {
		if config.PortLo == 0 || config.PortLo >= config.PortHi || config.PortHi > PortWindowHiMax {
			return fmt.Errorf("%w: nat64s module %q: port window [%d, %d), the lower bound from 1 and the upper at most %d", ErrInvalidConfig, name, config.PortLo, config.PortHi, PortWindowHiMax)
		}
	}
	knobs := []struct {
		Field string
		Value uint16
		Min   uint16
	}{
		{"udp_timeout", config.Timeouts.UDP, MinUDPTimeout},
		{"tcp_transitory_timeout", config.Timeouts.TCPTransitory, MinTCPTransitoryTimeout},
		{"tcp_established_timeout", config.Timeouts.TCPEstablished, MinTCPEstablishedTimeout},
	}
	for _, knob := range knobs {
		if knob.Value != 0 && knob.Value < knob.Min {
			return fmt.Errorf("%w: nat64s module %q: %s %d is below the minimum of %d seconds", ErrInvalidConfig, name, knob.Field, knob.Value, knob.Min)
		}
	}
	if mtu := config.IPv4MTU; mtu != 0 && mtu < MinIPv4MTU {
		return fmt.Errorf("%w: nat64s module %q: ipv4_mtu %d is below the IPv4 minimum of %d", ErrInvalidConfig, name, mtu, MinIPv4MTU)
	}
	if mtu := config.IPv6MTU; mtu != 0 && mtu < MinIPv6MTU {
		return fmt.Errorf("%w: nat64s module %q: ipv6_mtu %d is below the IPv6 minimum of %d", ErrInvalidConfig, name, mtu, MinIPv6MTU)
	}
	return nil
}
