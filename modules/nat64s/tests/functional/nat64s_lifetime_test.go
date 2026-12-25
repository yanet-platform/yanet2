package nat64s_test

import (
	"net/netip"
	"testing"
	"time"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/modules/nat64s/controlplane/nat64shm"
)

const (
	protocolUDP = uint16(layers.IPProtocolUDP)
	protocolTCP = uint16(layers.IPProtocolTCP)
)

// lifetimeConfig returns the session configuration with the least lifetimes
// the build accepts, bar a five-second ICMP one.
//
// A scenario so reaches a deadline on a clock of its own.
func lifetimeConfig() nat64shm.Config {
	config := sessionConfig()
	config.Timeouts = nat64shm.Timeouts{
		UDP:            nat64shm.MinUDPTimeout,
		ICMP:           5,
		TCPTransitory:  nat64shm.MinTCPTransitoryTimeout,
		TCPEstablished: nat64shm.MinTCPEstablishedTimeout,
	}
	return config
}

// openTCPSession opens the scenarios' TCP session and has the remote
// answer it, leaving the session established at the start time.
func (m *fixture) openTCPSession(t testing.TB) {
	t.Helper()
	oneOutput(t, m.lanRound(t, clientSegment(t, tcpFlags{syn: true})))
	oneOutput(t, m.wanRound(t, remoteSegment(t, tcpFlags{syn: true, ack: true})))
}

// clientSegment returns the client's segment to the remote under the NAT64
// prefix.
func clientSegment(t testing.TB, flags tcpFlags) []byte {
	t.Helper()
	return tcpFrame(t, netip.MustParseAddr(clientAddress), synthesized(nat64Prefix, remoteAddress), clientPort, remotePort, flags)
}

// remoteSegment returns the remote's segment to the client's external port,
// the one the default window leaves it.
func remoteSegment(t testing.TB, flags tcpFlags) []byte {
	t.Helper()
	return tcpFrame(t, netip.MustParseAddr(remoteAddress), netip.MustParseAddr(poolAddress), remotePort, clientPort, flags)
}

// remoteDatagram returns the remote's datagram to the client's external
// port.
func remoteDatagram(t testing.TB) []byte {
	t.Helper()
	return udpFrame(t, netip.MustParseAddr(remoteAddress), netip.MustParseAddr(poolAddress), remotePort, clientPort, nil)
}

// requireReached requires that the remote's frame reached the client on its
// own port.
func (m *fixture) requireReached(t testing.TB, frame []byte) {
	t.Helper()
	packet := oneOutput(t, m.wanRound(t, frame))
	_, destination := addressesOf(t, packet)
	require.Equal(t, netip.MustParseAddr(clientAddress), destination)
	switch transport := packet.TransportLayer().(type) {
	case *layers.UDP:
		require.Equal(t, clientPort, uint16(transport.DstPort))
	case *layers.TCP:
		require.Equal(t, clientPort, uint16(transport.DstPort))
	}
}

// requireMissed requires that the remote's frame found no session and was
// counted as a miss.
func (m *fixture) requireMissed(t testing.TB, frame []byte) {
	t.Helper()
	misses := m.moduleCounter(t, "nat64s_wan_state_miss")
	allDropped(t, m.wanRound(t, frame), 1)
	require.Equal(t, misses+1, m.moduleCounter(t, "nat64s_wan_state_miss"))
}

// requireWentOut requires that the client's frame was translated out to
// the remote.
func (m *fixture) requireWentOut(t testing.TB, frame []byte) {
	t.Helper()
	packet := oneOutput(t, m.lanRound(t, frame))
	_, destination := addressesOf(t, packet)
	require.Equal(t, netip.MustParseAddr(remoteAddress), destination)
}

// lanDeadline returns the instant the client's flow expires at.
func (m *fixture) lanDeadline(t testing.TB, protocol uint16) time.Time {
	t.Helper()
	entry := m.clientSession(t, protocol, remotePort)
	require.NotNil(t, entry, "the client's flow has a session")
	return entry.deadline()
}

// Test_NAT64s_Lifetime_UDP_ExpiresAtItsTimeout verifies that a UDP session
// ages out at the UDP lifetime after its last packet.
//
// Every packet of the session moves that deadline.
func Test_NAT64s_Lifetime_UDP_ExpiresAtItsTimeout(t *testing.T) {
	nat64s := setupNAT64s(t, lifetimeConfig())
	oneOutput(t, nat64s.lanRound(t, udpFrame(t, netip.MustParseAddr(clientAddress), synthesized(nat64Prefix, remoteAddress), clientPort, remotePort, nil)))
	require.Equal(t, startTime.Add(2*time.Minute), nat64s.lanDeadline(t, protocolUDP))

	// A second before the timeout the answer passes and moves the deadline.
	nat64s.advanceTo(t, startTime.Add(119*time.Second))
	nat64s.requireReached(t, remoteDatagram(t))
	require.Equal(t, startTime.Add(239*time.Second), nat64s.lanDeadline(t, protocolUDP))

	// A second before the moved deadline it passes once more; at the
	// deadline the session is gone.
	nat64s.advanceTo(t, startTime.Add(238*time.Second))
	nat64s.requireReached(t, remoteDatagram(t))
	nat64s.advanceTo(t, startTime.Add(358*time.Second))
	nat64s.requireMissed(t, remoteDatagram(t))
}

// Test_NAT64s_Lifetime_ICMP_ExpiresAtItsTimeout verifies that an ICMP query
// session ages out at the ICMP lifetime after its last packet.
func Test_NAT64s_Lifetime_ICMP_ExpiresAtItsTimeout(t *testing.T) {
	nat64s := setupNAT64s(t, lifetimeConfig())
	pool := netip.MustParseAddr(poolAddress)
	remote := netip.MustParseAddr(remoteAddress)

	oneOutput(t, nat64s.lanRound(t, echoFrame(t, netip.MustParseAddr(clientAddress), synthesized(nat64Prefix, remoteAddress), echoID, false)))

	nat64s.advanceTo(t, startTime.Add(4*time.Second))
	nat64s.requireReached(t, echoFrame(t, remote, pool, echoID, true))
	nat64s.advanceTo(t, startTime.Add(9*time.Second))
	nat64s.requireMissed(t, echoFrame(t, remote, pool, echoID, true))
}

// Test_NAT64s_Lifetime_TCP_UnansweredAgesAsTransitory verifies that a session
// the remote has not answered ages out at the transitory lifetime.
//
// None of its other packets extends that lifetime, and the tuple then takes a
// SYN again.
func Test_NAT64s_Lifetime_TCP_UnansweredAgesAsTransitory(t *testing.T) {
	nat64s := setupNAT64s(t, lifetimeConfig())
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{syn: true})))
	require.Equal(t, startTime.Add(4*time.Minute), nat64s.lanDeadline(t, protocolTCP))

	// The remote's plain acknowledgement is no answer: it passes and
	// resets no timer.
	nat64s.advanceTo(t, startTime.Add(239*time.Second))
	nat64s.requireReached(t, remoteSegment(t, tcpFlags{ack: true}))
	require.Equal(t, startTime.Add(4*time.Minute), nat64s.lanDeadline(t, protocolTCP))

	nat64s.advanceTo(t, startTime.Add(4*time.Minute))
	nat64s.requireMissed(t, remoteSegment(t, tcpFlags{ack: true}))

	// A segment of the client without a SYN opens nothing; its SYN opens
	// the session again.
	allDropped(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{ack: true})), 1)
	require.Equal(t, uint64(1), nat64s.moduleCounter(t, "nat64s_not_syn"))
	nat64s.advanceTo(t, startTime.Add(4*time.Minute+time.Second))
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{syn: true})))
}

// Test_NAT64s_Lifetime_TCP_EstablishedOutlivesTheTransitory verifies that an
// answered session ages on the established lifetime.
//
// It outlives the transitory lifetime, whichever end keeps it talking, and
// ages out at its own end.
func Test_NAT64s_Lifetime_TCP_EstablishedOutlivesTheTransitory(t *testing.T) {
	nat64s := setupNAT64s(t, lifetimeConfig())
	nat64s.openTCPSession(t)
	require.Equal(t, startTime.Add(7440*time.Second), nat64s.lanDeadline(t, protocolTCP))

	// A thousand seconds in, far past the transitory lifetime, a segment
	// of either end still passes, on the established lifetime from then.
	nat64s.advanceTo(t, startTime.Add(1000*time.Second))
	nat64s.requireWentOut(t, clientSegment(t, tcpFlags{ack: true}))
	require.Equal(t, startTime.Add(8440*time.Second), nat64s.lanDeadline(t, protocolTCP))

	nat64s.advanceTo(t, startTime.Add(8439*time.Second))
	nat64s.requireReached(t, remoteSegment(t, tcpFlags{ack: true}))
	nat64s.advanceTo(t, startTime.Add(15879*time.Second))
	nat64s.requireMissed(t, remoteSegment(t, tcpFlags{ack: true}))
}

// Test_NAT64s_Lifetime_TCP_FirstFinChangesNoTimeout verifies that a first FIN
// closes its half and moves no deadline of an answered session.
//
// The open half may still carry data.
func Test_NAT64s_Lifetime_TCP_FirstFinChangesNoTimeout(t *testing.T) {
	nat64s := setupNAT64s(t, lifetimeConfig())
	nat64s.openTCPSession(t)

	nat64s.advanceTo(t, startTime.Add(100*time.Second))
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{fin: true, ack: true})))

	entry := nat64s.clientSession(t, protocolTCP, remotePort)
	require.True(t, entry.lanClosed)
	require.False(t, entry.wanClosed)
	require.Equal(t, startTime.Add(7440*time.Second), entry.deadline(), "a first FIN moves no deadline")

	nat64s.advanceTo(t, startTime.Add(7439*time.Second))
	nat64s.requireReached(t, remoteSegment(t, tcpFlags{ack: true}))
}

// Test_NAT64s_Lifetime_TCP_SecondFinReturnsToTheTransitory verifies that the
// second FIN returns the session to the transitory lifetime.
//
// The packets of the closed session after it extend nothing.
func Test_NAT64s_Lifetime_TCP_SecondFinReturnsToTheTransitory(t *testing.T) {
	nat64s := setupNAT64s(t, lifetimeConfig())
	nat64s.openTCPSession(t)

	nat64s.advanceTo(t, startTime.Add(100*time.Second))
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{fin: true, ack: true})))
	shutAt := startTime.Add(200 * time.Second)
	nat64s.advanceTo(t, shutAt)
	oneOutput(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{fin: true, ack: true})))

	entry := nat64s.clientSession(t, protocolTCP, remotePort)
	require.True(t, entry.lanClosed && entry.wanClosed)
	require.Equal(t, shutAt.Add(4*time.Minute), entry.deadline(), "the second FIN returns the session to the transitory lifetime")

	// A packet of the closed session passes and moves no deadline.
	nat64s.advanceTo(t, shutAt.Add(100*time.Second))
	nat64s.requireReached(t, remoteSegment(t, tcpFlags{ack: true}))
	require.Equal(t, shutAt.Add(4*time.Minute), nat64s.lanDeadline(t, protocolTCP))

	nat64s.advanceTo(t, shutAt.Add(4*time.Minute))
	nat64s.requireMissed(t, remoteSegment(t, tcpFlags{ack: true}))
}

// Test_NAT64s_Lifetime_TCP_StrayClientSegmentMovesNoWanDeadline verifies that
// a stray client segment on a closed session moves no wan deadline.
//
// The segment resets no timer and asks for the time left to the entry's
// deadline: the slot of the wan entry takes that time and no more, so the
// remote is cut off at the deadline the second FIN set although the client
// came a hundred seconds into it.
func Test_NAT64s_Lifetime_TCP_StrayClientSegmentMovesNoWanDeadline(t *testing.T) {
	nat64s := setupNAT64s(t, lifetimeConfig())
	nat64s.openTCPSession(t)

	nat64s.advanceTo(t, startTime.Add(100*time.Second))
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{fin: true, ack: true})))
	shutAt := startTime.Add(200 * time.Second)
	nat64s.advanceTo(t, shutAt)
	oneOutput(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{fin: true, ack: true})))
	expires := shutAt.Add(4 * time.Minute)

	// The client's stray segment on the closed session passes.
	nat64s.advanceTo(t, shutAt.Add(100*time.Second))
	nat64s.requireWentOut(t, clientSegment(t, tcpFlags{ack: true}))

	// The remote's next segment finds the session gone at its deadline: no
	// packet of the remote came since to time the entry anew.
	nat64s.advanceTo(t, expires)
	nat64s.requireMissed(t, remoteSegment(t, tcpFlags{ack: true}))
}

// Test_NAT64s_Lifetime_TCP_SecondFinFromTheClientReturnsToTheTransitory
// verifies that the second FIN does the same from the client.
//
// The second FIN returns the session to the transitory lifetime whichever
// end sends it; here the remote closed its half first.
func Test_NAT64s_Lifetime_TCP_SecondFinFromTheClientReturnsToTheTransitory(t *testing.T) {
	nat64s := setupNAT64s(t, lifetimeConfig())
	nat64s.openTCPSession(t)

	nat64s.advanceTo(t, startTime.Add(100*time.Second))
	oneOutput(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{fin: true, ack: true})))
	shutAt := startTime.Add(200 * time.Second)
	nat64s.advanceTo(t, shutAt)
	nat64s.requireWentOut(t, clientSegment(t, tcpFlags{fin: true, ack: true}))

	entry := nat64s.clientSession(t, protocolTCP, remotePort)
	require.True(t, entry.lanClosed && entry.wanClosed)
	require.Equal(t, shutAt.Add(4*time.Minute), entry.deadline(), "the client's second FIN returns the session to the transitory lifetime")

	nat64s.advanceTo(t, shutAt.Add(4*time.Minute))
	nat64s.requireMissed(t, remoteSegment(t, tcpFlags{ack: true}))
}

// Test_NAT64s_Lifetime_TCP_SynWithFinAfterTheRemoteClosedStartsNothing
// verifies that a SYN carrying a FIN starts nothing on a half-closed session.
//
// It neither closes the client's half nor ends a session the remote
// half-closed: it is taken as one of its packets, and the session ages on as
// established.
func Test_NAT64s_Lifetime_TCP_SynWithFinAfterTheRemoteClosedStartsNothing(t *testing.T) {
	nat64s := setupNAT64s(t, lifetimeConfig())
	nat64s.openTCPSession(t)

	nat64s.advanceTo(t, startTime.Add(100*time.Second))
	oneOutput(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{fin: true, ack: true})))

	sentAt := startTime.Add(200 * time.Second)
	nat64s.advanceTo(t, sentAt)
	nat64s.requireWentOut(t, clientSegment(t, tcpFlags{syn: true, fin: true}))

	entry := nat64s.clientSession(t, protocolTCP, remotePort)
	require.False(t, entry.lanClosed, "a FIN sharing a SYN closes no half")
	require.True(t, entry.wanClosed)
	require.Equal(t, sentAt.Add(7440*time.Second), entry.deadline(), "the session ages on as established")
}

// Test_NAT64s_Lifetime_TCP_ResetParksAnEstablishedSession verifies that a
// reset parks an open session on the transitory lifetime.
//
// Another reset extends it not, and the session's next ordinary segment takes
// it back to the established lifetime.
func Test_NAT64s_Lifetime_TCP_ResetParksAnEstablishedSession(t *testing.T) {
	nat64s := setupNAT64s(t, lifetimeConfig())
	nat64s.openTCPSession(t)

	parkedAt := startTime.Add(100 * time.Second)
	nat64s.advanceTo(t, parkedAt)
	oneOutput(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{rst: true})))
	require.Equal(t, parkedAt.Add(4*time.Minute), nat64s.lanDeadline(t, protocolTCP))
	require.True(t, nat64s.clientSession(t, protocolTCP, remotePort).reset)

	nat64s.advanceTo(t, parkedAt.Add(100*time.Second))
	oneOutput(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{rst: true})))
	require.Equal(t, parkedAt.Add(4*time.Minute), nat64s.lanDeadline(t, protocolTCP), "a second reset moves no deadline")

	resumedAt := parkedAt.Add(200 * time.Second)
	nat64s.advanceTo(t, resumedAt)
	nat64s.requireReached(t, remoteSegment(t, tcpFlags{ack: true}))
	require.Equal(t, resumedAt.Add(7440*time.Second), nat64s.lanDeadline(t, protocolTCP), "an ordinary segment ends the parking")
	require.False(t, nat64s.clientSession(t, protocolTCP, remotePort).reset)
}

// Test_NAT64s_Lifetime_TCP_ClientResetParksAnEstablishedSession verifies
// that a client's reset parks an open session the same way.
//
// The session ages on the transitory timeout from the reset in both tables,
// and the client's next ordinary segment takes it back to the established
// lifetime.
func Test_NAT64s_Lifetime_TCP_ClientResetParksAnEstablishedSession(t *testing.T) {
	nat64s := setupNAT64s(t, lifetimeConfig())
	nat64s.openTCPSession(t)

	parkedAt := startTime.Add(100 * time.Second)
	nat64s.advanceTo(t, parkedAt)
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{rst: true})))
	require.Equal(t, parkedAt.Add(4*time.Minute), nat64s.lanDeadline(t, protocolTCP))
	wan := nat64s.remoteSession(t, clientPort, protocolTCP, remotePort)
	require.NotNil(t, wan, "the wan entry")
	require.Equal(t, parkedAt.Add(4*time.Minute), wan.deadline())

	resumedAt := parkedAt.Add(30 * time.Second)
	nat64s.advanceTo(t, resumedAt)
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{ack: true})))
	require.Equal(t, resumedAt.Add(7440*time.Second), nat64s.lanDeadline(t, protocolTCP), "an ordinary segment ends the parking")
	require.False(t, nat64s.clientSession(t, protocolTCP, remotePort).reset)
}

// Test_NAT64s_Lifetime_TCP_ClientSynRestartsAClosedSession verifies that a
// client SYN starts a session both ends closed over.
//
// The latches go, and the session ages as one the remote has not answered.
func Test_NAT64s_Lifetime_TCP_ClientSynRestartsAClosedSession(t *testing.T) {
	nat64s := setupNAT64s(t, lifetimeConfig())
	nat64s.openTCPSession(t)

	nat64s.advanceTo(t, startTime.Add(100*time.Second))
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{fin: true, ack: true})))
	oneOutput(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{fin: true, ack: true})))

	restartedAt := startTime.Add(200 * time.Second)
	nat64s.advanceTo(t, restartedAt)
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{syn: true})))

	entry := nat64s.clientSession(t, protocolTCP, remotePort)
	require.False(t, entry.established)
	require.False(t, entry.lanClosed)
	require.False(t, entry.wanClosed)
	require.Equal(t, restartedAt, entry.createdAt, "the restart begins a new connection")
	require.Equal(t, restartedAt.Add(4*time.Minute), entry.deadline())

	nat64s.advanceTo(t, restartedAt.Add(239*time.Second))
	nat64s.requireReached(t, remoteSegment(t, tcpFlags{ack: true}))
}

// Test_NAT64s_Lifetime_TCP_ClientSynRestartsAParkedSession verifies that a
// client SYN on a session a reset parked starts a new connection as well.
func Test_NAT64s_Lifetime_TCP_ClientSynRestartsAParkedSession(t *testing.T) {
	nat64s := setupNAT64s(t, lifetimeConfig())
	nat64s.openTCPSession(t)

	nat64s.advanceTo(t, startTime.Add(100*time.Second))
	oneOutput(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{rst: true})))

	restartedAt := startTime.Add(200 * time.Second)
	nat64s.advanceTo(t, restartedAt)
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{syn: true})))

	entry := nat64s.clientSession(t, protocolTCP, remotePort)
	require.False(t, entry.established)
	require.False(t, entry.reset, "the restart ends the parking")
	require.Equal(t, restartedAt, entry.createdAt, "the restart begins a new connection")
	require.Equal(t, restartedAt.Add(4*time.Minute), entry.deadline())
}

// Test_NAT64s_Lifetime_TCP_WanEntryAnsweredAloneAgesAsEstablished verifies
// that the wan entry ages on the lifetime it holds, whatever its packet read.
//
// The remote's answer found no room for the lan entry: the wan entry alone is
// established while the lan entry still says the session unanswered. The
// client's next packet asks for the transitory timeout, and the read-back of
// its wan insert takes the established one from the entry as it stands.
func Test_NAT64s_Lifetime_TCP_WanEntryAnsweredAloneAgesAsEstablished(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{syn: true})))

	lan := nat64s.sessions.Tables()[0]
	layer := takeLanLayerOff(nat64s)
	nat64s.advanceTo(t, startTime.Add(200*time.Millisecond))
	allDropped(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{syn: true, ack: true})), 1)
	lan.Head.Set(layer)

	ackedAt := startTime.Add(100 * time.Second)
	nat64s.advanceTo(t, ackedAt)
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{ack: true})))

	wan := nat64s.remoteSession(t, clientPort, protocolTCP, remotePort)
	require.NotNil(t, wan, "the wan entry")
	require.Equal(t, ackedAt.Add(7440*time.Second), wan.deadline(), "the wan entry ages on the established lifetime it holds")
	require.Equal(t, startTime.Add(240*time.Second), nat64s.lanDeadline(t, protocolTCP), "the unanswered lan entry keeps its deadline")
}

// Test_NAT64s_Lifetime_TCP_WanEntryClosedAloneTakesTheClosedTimeout verifies
// that a session closed in the wan entry alone takes a closed session's timeout.
//
// The remote's FIN found no room for the lan entry, which holds the session
// with both halves open. The client's FIN then closes a session the lan entry
// does not see as closed; the read-back of its wan insert finds both halves
// closed there and takes the closed session's timeout.
func Test_NAT64s_Lifetime_TCP_WanEntryClosedAloneTakesTheClosedTimeout(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{syn: true})))
	answeredAt := startTime.Add(200 * time.Millisecond)
	nat64s.advanceTo(t, answeredAt)
	oneOutput(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{syn: true, ack: true})))

	lan := nat64s.sessions.Tables()[0]
	layer := takeLanLayerOff(nat64s)
	nat64s.advanceTo(t, startTime.Add(400*time.Millisecond))
	allDropped(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{ack: true, fin: true})), 1)
	lan.Head.Set(layer)

	shutAt := startTime.Add(100 * time.Second)
	nat64s.advanceTo(t, shutAt)
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{ack: true, fin: true})))

	wan := nat64s.remoteSession(t, clientPort, protocolTCP, remotePort)
	require.NotNil(t, wan, "the wan entry")
	require.Equal(t, marks{established: true, lanClosed: true, wanClosed: true, firstFin: true, lanFlags: flagSYN | flagACK | flagFIN, wanFlags: flagSYN | flagACK | flagFIN}, marksOf(wan))
	require.Equal(t, shutAt.Add(240*time.Second), wan.deadline(), "the closed session ages on the transitory timeout")
	require.Equal(t, answeredAt.Add(7440*time.Second), nat64s.lanDeadline(t, protocolTCP), "a half the lan entry holds open keeps its deadline")
}
