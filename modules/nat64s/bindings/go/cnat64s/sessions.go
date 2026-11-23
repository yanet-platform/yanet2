package cnat64s

import "errors"

// ErrNoSessionMap reports a config that links no session map.
var ErrNoSessionMap = errors.New("config links no session map")

// maxSessionBatch caps the slots one ReadSessions page collects, whatever
// count the caller asks for.
const maxSessionBatch uint32 = 10000

// SessionCursor is where a dump of a map's sessions stands: the slot its
// next page starts from, and the end it walks up to.
//
// A dump starts from the zero cursor. Its first page takes the end, the
// slot count of the table's active layer at that moment, and every later
// page passes it back: sessions the dataplane creates meanwhile lie
// beyond it. So a dump ends where the table ended at its start, however
// the table grows while it is walked.
type SessionCursor struct {
	Pos   int64
	Limit uint32
}

// Session is one live session of a map object's lan table, as the control
// plane read it: the client's original IPv6 flow and the external identity
// it translates to.
//
// A session is a diagnostic snapshot. The dataplane refreshes sessions as
// packets flow, so the lifetime fields and the latches can be a refresh
// behind the moment of the read, and a session can expire right after it
// was returned.
type Session struct {
	// Proto is the IP protocol number, ICMP for both ICMP families.
	Proto uint16
	// ClientAddr, ClientPort and RemoteAddr, RemotePort are the client's
	// original flow: the remote address is the NAT64 prefix followed by
	// the remote IPv4 address.
	ClientAddr [16]byte
	ClientPort uint16
	RemoteAddr [16]byte
	RemotePort uint16
	// ExternalAddr is the public IPv4 address in network byte order, and
	// ExternalPort the public port, that the flow translates to.
	ExternalAddr [4]byte
	ExternalPort uint16
	// Established is set once the remote has answered the TCP session.
	Established bool
	// ClientClosed and RemoteClosed are set once that end has sent a FIN.
	ClientClosed bool
	RemoteClosed bool
	// Reset is set while a reset parks the session on its transitory
	// lifetime; the next segment that is not a reset clears it.
	Reset bool
	// CreatedAt and UpdatedAt are dataplane timestamps in nanoseconds,
	// ExpiresAt the latter plus the lifetime of the last refresh.
	CreatedAt uint64
	UpdatedAt uint64
	ExpiresAt uint64
	LastTTLNs uint64
}
