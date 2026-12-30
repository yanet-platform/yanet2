//go:build linux && (amd64 || arm64)

package fwstateshm

import (
	"github.com/yanet-platform/yanet2/controlplane/native/layout"
)

const (
	// TTL48Max is the largest TTL, in nanoseconds, a state stores.
	TTL48Max = layout.FwstateTtl48Max

	// MinSyncMTU is the smallest sync MTU that carries one frame, and
	// DefaultSyncMTU the one a zero MTU selects.
	MinSyncMTU     = uint16(layout.FwstateSyncMinMtu)
	DefaultSyncMTU = uint16(layout.FwstateSyncDefaultMtu)

	// DefaultTCPTimeout is the TTL of a TCP state of every kind a
	// configuration leaves at its default.
	DefaultTCPTimeout = layout.FwStateDefaultTimeout
	// DefaultUDPTimeout is the TTL of a UDP state by default.
	DefaultUDPTimeout uint64 = 30e9
	// DefaultTimeout is the TTL of a state of any other protocol by
	// default.
	DefaultTimeout uint64 = 16e9
)

// SyncMode selects the current chain or a linked device entry.
type SyncMode uint8

const (
	SyncPipeline SyncMode = SyncMode(layout.FwstateSyncPipeline)
	SyncIn       SyncMode = SyncMode(layout.FwstateSyncIn)
	SyncOut      SyncMode = SyncMode(layout.FwstateSyncOut)
)

// SyncEndpoint is one synchronization destination: the source stamped on
// packets emitted toward it, the destination address, and the destination
// port in host byte order and must be nonzero.
type SyncEndpoint struct {
	Device  string
	Mode    SyncMode
	SrcAddr [16]byte
	DstAddr [16]byte
	Port    uint16
}

// SyncListenEndpoint is one receive destination: an incoming packet naming
// it by IPv6 address and UDP port is claimed as external sync. The port is
// host byte order and must be nonzero.
type SyncListenEndpoint struct {
	DstAddr [16]byte
	Port    uint16
}

// SyncConfig carries a shared timeout policy and either local emission
// destinations or external listeners.
type SyncConfig struct {
	Endpoints           []SyncEndpoint
	Listeners           []SyncListenEndpoint
	TcpSynAck           uint64
	TcpSyn              uint64
	TcpFin              uint64
	Tcp                 uint64
	Udp                 uint64
	Default             uint64
	SyncSuppressTimeout uint64
	// SyncMTU bounds the size of one emitted sync packet, IPv6 and UDP
	// headers included; zero selects the default.
	SyncMTU uint16
}

// DefaultSyncConfig returns no endpoints and the production timeouts and
// sync MTU, the settings a configuration starts from.
func DefaultSyncConfig() SyncConfig {
	return SyncConfig{
		TcpSynAck: DefaultTCPTimeout,
		TcpSyn:    DefaultTCPTimeout,
		TcpFin:    DefaultTCPTimeout,
		Tcp:       DefaultTCPTimeout,
		Udp:       DefaultUDPTimeout,
		Default:   DefaultTimeout,
		SyncMTU:   DefaultSyncMTU,
	}
}
