package cnat64s

/*
#cgo CFLAGS: -I../../../../../

#include "api/agent.h"
#include "lib/fwstate/nat64state.h"
#include "modules/nat64s/api/controlplane.h"

// The lifetime of a session's last refresh, in nanoseconds. The field is
// a bit-field, which cgo cannot name.
static inline uint64_t
cnat64s_session_last_ttl(const struct nat64state_value *value) {
	return value->last_ttl;
}
*/
import "C"

import (
	"errors"
	"fmt"
	"runtime"
	"syscall"
	"unsafe"

	"github.com/yanet-platform/yanet2/bindings/go/cerrors"
	"github.com/yanet-platform/yanet2/controlplane/ffi"
)

// PrefixLen is the length in bytes of a NAT64 prefix (/96).
const PrefixLen = 12

// ModuleConfig is an opaque handle to a nat64s module configuration in
// shared memory.
type ModuleConfig struct {
	ptr ffi.ModuleConfig
}

// ModuleUpdate is the whole replaceable state of one nat64s module
// config, mapping 1:1 to struct nat64s_module_update.
type ModuleUpdate struct {
	// Prefixes are the 12-byte NAT64 prefixes for v4->v6 destinations;
	// nil leaves the config with none.
	Prefixes [][]byte
	// Pool is the public IPv4 pool in network byte order.
	Pool []uint32
	// Timeout carries the four session timeouts; zero knobs select
	// their defaults.
	Timeout SessionTimeout
	MTUv4   uint16
	MTUv6   uint16
	// PortLo and PortHi bound the translated source-port window
	// [PortLo, PortHi); the upper bound reaches 65536, so that the
	// window may end with port 65535. Both zero select the default.
	PortLo uint32
	PortHi uint32
	// MapName names the session map the config links, an object the fwstate
	// map service created; empty links none.
	MapName string
}

// SessionTimeout carries the four session timeouts in seconds, one per
// lifetime RFC 6146 gives a session: a UDP session's, an ICMP query
// session's, and a TCP session's — the transitory one until the remote
// answers it and again once both ends have closed it or a reset has
// parked it, and the established one once the remote has answered.
type SessionTimeout struct {
	UDP            uint16
	ICMP           uint16
	TCPTransitory  uint16
	TCPEstablished uint16
}

// TimeoutMax is the largest session timeout in seconds the session state
// holds, the bound of its 16-bit knobs.
const TimeoutMax = C.NAT64STATE_TIMEOUT_MAX

// The smallest timeout in seconds three knobs hold, the minimum RFC 6146
// states for their lifetimes. The request boundary enforces the same
// numbers.
const (
	UDPTimeoutMin            = C.NAT64STATE_UDP_MIN
	TCPTransitoryTimeoutMin  = C.NAT64STATE_TCP_TRANSITORY_MIN
	TCPEstablishedTimeoutMin = C.NAT64STATE_TCP_ESTABLISHED_MIN
)

// PortHiMax is the largest exclusive upper bound of the translated port
// window, one past the last port a 16-bit field carries.
const PortHiMax = C.NAT64S_PORT_HI_MAX

// MTUv6Max is the largest IPv6 MTU limit the translation carries.
const MTUv6Max = C.NAT64S_MTU_IPV6_MAX

// NewModuleConfig allocates a new, empty nat64s module configuration.
//
// The caller owns it and releases it with Free while its agent is alive:
// the config lives in shared memory, which nothing releases on the
// owner's behalf once the handle is dropped.
func NewModuleConfig(agent *ffi.Agent, name string) (*ModuleConfig, error) {
	if agent == nil {
		return nil, fmt.Errorf("agent cannot be nil")
	}

	cName := C.CString(name)
	defer C.free(unsafe.Pointer(cName))

	var cErr *C.yanet_error
	ptr := C.nat64s_module_config_create(
		(*C.struct_agent)(agent.AsRawPtr()), cName, &cErr,
	)
	if ptr == nil {
		return nil, fmt.Errorf(
			"failed to initialize module config: %w",
			cerrors.FromC(unsafe.Pointer(cErr)),
		)
	}

	config := &ModuleConfig{ptr: ffi.NewModuleConfig(unsafe.Pointer(ptr))}
	return config, nil
}

func (m *ModuleConfig) asRawPtr() *C.struct_cp_module {
	return (*C.struct_cp_module)(m.ptr.AsRawPtr())
}

// AsFFIModule returns the underlying common module config handle.
func (m *ModuleConfig) AsFFIModule() ffi.ModuleConfig {
	return m.ptr
}

// Publish publishes the config to the dataplane through the agent.
//
// The publication is refused when another module config would link the
// config's session map in the generation about to be installed, as two
// control planes each claiming the map before either publishes leave it:
// the error then reports a failed precondition and names the holder.
func (m *ModuleConfig) Publish(agent *ffi.Agent) error {
	if agent == nil {
		return fmt.Errorf("agent cannot be nil")
	}
	var cErr *C.yanet_error
	if C.nat64s_publish_module(
		(*C.struct_agent)(agent.AsRawPtr()),
		m.asRawPtr(),
		&cErr,
	) != 0 {
		return fmt.Errorf(
			"failed to publish module config: %w",
			cerrors.FromC(unsafe.Pointer(cErr)),
		)
	}
	return nil
}

// Update applies the whole update to the config.
func (m *ModuleConfig) Update(update ModuleUpdate) error {
	for idx, prefix := range update.Prefixes {
		if len(prefix) != PrefixLen {
			return fmt.Errorf(
				"prefixes[%d] must be %d bytes, got %d",
				idx, PrefixLen, len(prefix),
			)
		}
	}

	// The C side reads the name and the two arrays during its call, so
	// their storage is pinned for exactly that long: the update struct
	// carries Go pointers into C.
	var pinner runtime.Pinner
	defer pinner.Unpin()

	cMapName := C.CString(update.MapName)
	defer C.free(unsafe.Pointer(cMapName))

	cUpdate := C.struct_nat64s_module_update{
		map_name: cMapName,
		timeouts: C.struct_nat64state_timeouts{
			udp_timeout:     C.uint16_t(update.Timeout.UDP),
			icmp_timeout:    C.uint16_t(update.Timeout.ICMP),
			tcp_transitory:  C.uint16_t(update.Timeout.TCPTransitory),
			tcp_established: C.uint16_t(update.Timeout.TCPEstablished),
		},
		mtu_ipv4: C.uint16_t(update.MTUv4),
		mtu_ipv6: C.uint16_t(update.MTUv6),
		port_lo:  C.uint32_t(update.PortLo),
		port_hi:  C.uint32_t(update.PortHi),
	}
	if len(update.Prefixes) != 0 {
		// One packed [N][12] buffer the C side reads as a list.
		packed := make([]byte, 0, len(update.Prefixes)*PrefixLen)
		for _, prefix := range update.Prefixes {
			packed = append(packed, prefix...)
		}
		pinner.Pin(&packed[0])
		cUpdate.prefixes = (*C.uint8_t)(unsafe.Pointer(&packed[0]))
		cUpdate.prefix_count = C.uint64_t(len(update.Prefixes))
	}
	if len(update.Pool) != 0 {
		pinner.Pin(&update.Pool[0])
		cUpdate.pool = (*C.uint32_t)(unsafe.Pointer(&update.Pool[0]))
		cUpdate.pool_count = C.uint64_t(len(update.Pool))
	}

	var cErr *C.yanet_error
	rc := C.nat64s_module_config_update(m.asRawPtr(), &cUpdate, &cErr)
	if rc != 0 {
		return fmt.Errorf(
			"failed to update module config: %w",
			cerrors.FromC(unsafe.Pointer(cErr)),
		)
	}
	return nil
}

// Timeouts returns the session timeouts the config holds, as its last
// update set them.
func (m *ModuleConfig) Timeouts() (SessionTimeout, error) {
	if m.ptr.AsRawPtr() == nil {
		return SessionTimeout{}, fmt.Errorf("module config is free")
	}
	timeouts := C.nat64s_module_config_timeouts(m.asRawPtr())
	return SessionTimeout{
		UDP:            uint16(timeouts.udp_timeout),
		ICMP:           uint16(timeouts.icmp_timeout),
		TCPTransitory:  uint16(timeouts.tcp_transitory),
		TCPEstablished: uint16(timeouts.tcp_established),
	}, nil
}

// Free destroys the module config, or reports ffi.ErrStillReferenced
// while a live generation still holds it. Safe to call multiple times.
func (m *ModuleConfig) Free() error {
	return m.ptr.Free(func(ptr unsafe.Pointer) (int, unsafe.Pointer, error) {
		var cErr *C.yanet_error
		rc, errno := C.nat64s_module_config_free((*C.struct_cp_module)(ptr), &cErr)
		return int(rc), unsafe.Pointer(cErr), errno
	})
}

// MapHolder returns the name of a published nat64s config, other than the
// excluded one, that links the named session map, and false when none
// does.
func MapHolder(agent *ffi.Agent, mapName, excludeConfig string) (string, bool, error) {
	if agent == nil {
		return "", false, fmt.Errorf("agent cannot be nil")
	}

	cMapName := C.CString(mapName)
	defer C.free(unsafe.Pointer(cMapName))
	cExclude := C.CString(excludeConfig)
	defer C.free(unsafe.Pointer(cExclude))

	var holder [C.CP_MODULE_NAME_LEN]C.char
	rc, errno := C.nat64s_module_config_map_holder(
		(*C.struct_agent)(agent.AsRawPtr()), cMapName, cExclude, &holder[0],
	)
	switch {
	case rc == 0:
		return C.GoString(&holder[0]), true, nil
	case errors.Is(errno, syscall.ENOENT):
		return "", false, nil
	default:
		return "", false, fmt.Errorf(
			"failed to tell which config links session map %q: %w",
			mapName,
			errno,
		)
	}
}

// ReadSessions returns one page of the sessions the active layer of the
// map the published config links holds, and the cursor to resume from.
//
// The page is read under the configuration lock, which every generation
// barrier takes as well, so no layer of the map can be freed underneath
// the read: the entries are copied out before the lock is released. A
// config that links no map is ErrNoSessionMap and one no longer published
// not found. The cursor means what its type says, and an operator
// attaching a layer to the map between two pages gives it a new active
// layer, so the dump can then repeat or miss sessions.
func ReadSessions(
	agent *ffi.Agent,
	config string,
	cursor SessionCursor,
	now uint64,
	count uint32,
) ([]Session, SessionCursor, error) {
	if agent == nil {
		return nil, cursor, fmt.Errorf("agent cannot be nil")
	}
	if count == 0 {
		return nil, cursor, nil
	}
	if count > maxSessionBatch {
		count = maxSessionBatch
	}

	cConfig := C.CString(config)
	defer C.free(unsafe.Pointer(cConfig))

	pages := make([]C.struct_nat64s_session, count)
	limit := C.uint32_t(cursor.Limit)
	next := C.int64_t(cursor.Pos)
	read, errno := C.nat64s_module_config_sessions(
		(*C.struct_agent)(agent.AsRawPtr()), cConfig,
		C.int64_t(cursor.Pos), &limit, C.uint64_t(now), C.uint32_t(count),
		&pages[0], &next,
	)
	if read < 0 {
		switch {
		case errors.Is(errno, syscall.ENODATA):
			return nil, cursor, ErrNoSessionMap
		case errors.Is(errno, syscall.ENOENT):
			return nil, cursor, fmt.Errorf(
				"config %q is not published: %w", config, ffi.ErrNotFound,
			)
		default:
			return nil, cursor, fmt.Errorf(
				"failed to read the sessions of config %q: %w", config, errno,
			)
		}
	}

	sessions := make([]Session, 0, int(read))
	for idx := range int(read) {
		page := pages[idx]
		key := (*C.struct_nat64state_lan_key)(unsafe.Pointer(&page.key))
		value := (*C.struct_nat64state_value)(unsafe.Pointer(&page.value))

		session := Session{
			Proto:        uint16(key.hdr.proto),
			ClientPort:   uint16(key.hdr.src_port),
			RemotePort:   uint16(key.hdr.dst_port),
			ExternalPort: uint16(value.port),
			Established:  bool(value.tcp_established),
			ClientClosed: bool(value.lan_closed),
			RemoteClosed: bool(value.wan_closed),
			Reset:        bool(value.reset),
			CreatedAt:    uint64(value.created_at),
			UpdatedAt:    uint64(value.updated_at),
			LastTTLNs:    uint64(C.cnat64s_session_last_ttl(value)),
		}
		copy(session.ClientAddr[:], C.GoBytes(unsafe.Pointer(&key.src_addr[0]), 16))
		copy(session.RemoteAddr[:], C.GoBytes(unsafe.Pointer(&key.dst_addr[0]), 16))
		copy(session.ExternalAddr[:], C.GoBytes(unsafe.Pointer(&value.ip4), 4))
		session.ExpiresAt = session.UpdatedAt + session.LastTTLNs
		sessions = append(sessions, session)
	}
	return sessions, SessionCursor{Pos: int64(next), Limit: uint32(limit)}, nil
}
