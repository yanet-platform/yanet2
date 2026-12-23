package nat64s_test

import (
	"net/netip"
	"testing"
	"time"

	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
)

const protocolICMP = uint16(layers.IPProtocolICMPv4)

// The bits of a TCP flag byte as they ride the wire.
const (
	flagFIN uint8 = 0x01
	flagSYN uint8 = 0x02
	flagRST uint8 = 0x04
	flagPSH uint8 = 0x08
	flagACK uint8 = 0x10
)

// marks are what an entry of a TCP session carries beside its identity and
// its time: the latches of its connection and the flags each end sent.
type marks struct {
	reopening, foundOver, firstFin           bool
	established, lanClosed, wanClosed, reset bool
	lanFlags, wanFlags                       uint8
}

// marksOf returns the marks an entry carries, alone of its identity and time.
func marksOf(entry *session) marks {
	return marks{
		reopening:   entry.reopening,
		foundOver:   entry.foundOver,
		firstFin:    entry.firstFin,
		established: entry.established,
		lanClosed:   entry.lanClosed,
		wanClosed:   entry.wanClosed,
		reset:       entry.reset,
		lanFlags:    entry.lanFlags,
		wanFlags:    entry.wanFlags,
	}
}

// requireSpareZero requires that the bytes and bits no field holds are zero
// in the entry.
func requireSpareZero(t testing.TB, entry *session) {
	t.Helper()
	require.Zero(t, entry.pad1, "the bytes after the flags")
	require.Zero(t, entry.spare, "the bits above the latches")
}

// requireBothEntries requires that both entries of the scenarios' TCP flow
// exist and carry the marks.
func (m *fixture) requireBothEntries(t testing.TB, want marks) {
	t.Helper()
	lan := m.clientSession(t, protocolTCP, remotePort)
	require.NotNil(t, lan, "the lan entry")
	require.Equal(t, want, marksOf(lan), "the lan entry")
	requireSpareZero(t, lan)
	wan := m.remoteSession(t, clientPort, protocolTCP, remotePort)
	require.NotNil(t, wan, "the wan entry")
	require.Equal(t, want, marksOf(wan), "the wan entry")
	requireSpareZero(t, wan)
}

// requireNewPair requires that both entries of the client's UDP flow carry
// their own side alone.
//
// The lan entry holds the allocation and the wan entry the client's address.
// Both were created when the flow opened, last written by a packet at the
// later instant, and expire five minutes after it.
func requireNewPair(t testing.TB, nat64s *fixture, openedAt, lastPacketAt time.Time) (lan, wan *session) {
	t.Helper()
	client := netip.MustParseAddr(clientAddress)
	pool := netip.MustParseAddr(poolAddress)
	prefix := netip.MustParsePrefix(nat64Prefix)

	lan = nat64s.clientSession(t, protocolUDP, remotePort)
	require.NotNil(t, lan, "the lan entry")
	require.Equal(t, pool, lan.ip4)
	require.Equal(t, clientPort, lan.port)
	require.Equal(t, clientPort, lan.cliPort)
	require.True(t, lan.src6.IsUnspecified(), "the lan entry carries no client address")
	require.Equal(t, prefix, lan.prefix)
	require.Equal(t, openedAt, lan.createdAt)
	require.Equal(t, lastPacketAt, lan.updatedAt)
	require.Equal(t, lastPacketAt.Add(5*time.Minute), lan.deadline())
	require.Equal(t, marks{}, marksOf(lan))
	requireSpareZero(t, lan)

	wan = nat64s.remoteSession(t, clientPort, protocolUDP, remotePort)
	require.NotNil(t, wan, "the wan entry")
	require.True(t, wan.ip4.IsUnspecified(), "the wan entry carries no allocation")
	require.Zero(t, wan.port)
	require.Equal(t, clientPort, wan.cliPort)
	require.Equal(t, client, wan.src6)
	require.Equal(t, prefix, wan.prefix)
	require.Equal(t, openedAt, wan.createdAt)
	require.Equal(t, lastPacketAt, wan.updatedAt)
	require.Equal(t, lastPacketAt.Add(5*time.Minute), wan.deadline())
	require.Equal(t, marks{}, marksOf(wan))
	requireSpareZero(t, wan)
	return lan, wan
}

// Test_NAT64s_Record_EachEntryCarriesItsOwnSide verifies that the lan entry
// holds the allocation alone and the wan entry the client's address alone.
//
// Both are dated from the packet that opened the session.
func Test_NAT64s_Record_EachEntryCarriesItsOwnSide(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	oneOutput(t, nat64s.lanRound(t, udpFrame(t, netip.MustParseAddr(clientAddress), synthesized(nat64Prefix, remoteAddress), clientPort, remotePort, nil)))

	requireNewPair(t, nat64s, startTime, startTime)
}

// Test_NAT64s_Record_ReturnTrafficMovesTheTimeAlone verifies that return
// traffic moves the time of both entries and adds no identity to either.
//
// The lan entry stays without the client's address and the wan entry without
// the allocation, and no later packet moves the creation time.
func Test_NAT64s_Record_ReturnTrafficMovesTheTimeAlone(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	oneOutput(t, nat64s.lanRound(t, clientDatagram(t)))

	answeredAt := startTime.Add(time.Second)
	nat64s.advanceTo(t, answeredAt)
	oneOutput(t, nat64s.wanRound(t, remoteDatagram(t)))
	requireNewPair(t, nat64s, startTime, answeredAt)

	repeatedAt := startTime.Add(2 * time.Second)
	nat64s.advanceTo(t, repeatedAt)
	oneOutput(t, nat64s.lanRound(t, clientDatagram(t)))
	requireNewPair(t, nat64s, startTime, repeatedAt)
}

// Test_NAT64s_Record_AllocatedPortLeavesTheClientPort verifies that an
// allocated external port leaves the client's own port in the entries.
//
// The lan entry holds the allocated port beside the client's own, which the
// wan entry keeps, and the next datagram of the flow leaves under that same
// port.
func Test_NAT64s_Record_AllocatedPortLeavesTheClientPort(t *testing.T) {
	config := sessionConfig()
	config.PortLo, config.PortHi = 1024, 1040
	nat64s := setupNAT64s(t, config)

	out := oneOutput(t, nat64s.lanRound(t, clientDatagram(t)))
	_, _, allocated, _ := endpoints(t, out)
	require.NotEqual(t, clientPort, allocated)

	lan := nat64s.clientSession(t, protocolUDP, remotePort)
	require.NotNil(t, lan, "the lan entry")
	require.Equal(t, allocated, lan.port)
	require.Equal(t, clientPort, lan.cliPort)
	wan := nat64s.remoteSession(t, allocated, protocolUDP, remotePort)
	require.NotNil(t, wan, "the wan entry")
	require.Equal(t, clientPort, wan.cliPort)
	require.Zero(t, wan.port, "the wan entry carries no allocation")

	again := oneOutput(t, nat64s.lanRound(t, clientDatagram(t)))
	_, _, sourcePort, _ := endpoints(t, again)
	require.Equal(t, allocated, sourcePort, "the next datagram keeps the allocated port")
	require.Equal(t, 1, entries(nat64s.sessions.Tables()[1]), "the next datagram writes no second wan entry")
}

// Test_NAT64s_Record_EchoKeysOnItsIdentifier verifies that the lan entry of
// an echo is keyed on the identifier the client chose.
//
// An allocated identifier leaves the client's own beside it, the entries age
// on the ICMP lifetime, and the reply to the allocated one refreshes the
// entry of the client's own.
func Test_NAT64s_Record_EchoKeysOnItsIdentifier(t *testing.T) {
	config := sessionConfig()
	config.PortLo, config.PortHi = 1024, 1040
	nat64s := setupNAT64s(t, config)
	pool := netip.MustParseAddr(poolAddress)
	remote := netip.MustParseAddr(remoteAddress)

	request := oneOutput(t, nat64s.lanRound(t, echoFrame(t, netip.MustParseAddr(clientAddress), synthesized(nat64Prefix, remoteAddress), echoID, false)))
	allocated := request.Layer(layers.LayerTypeICMPv4).(*layers.ICMPv4).Id
	require.NotEqual(t, echoID, allocated)

	lan := nat64s.echoSession(t, false, echoID)
	require.NotNil(t, lan, "the lan entry of the identifier the client chose")
	require.Equal(t, allocated, lan.port)
	require.Equal(t, echoID, lan.cliPort)
	require.Equal(t, startTime.Add(time.Minute), lan.deadline())
	require.Nil(t, nat64s.echoSession(t, false, allocated), "no entry under the allocated identifier")

	wan := nat64s.echoSession(t, true, allocated)
	require.NotNil(t, wan, "the wan entry of the allocated identifier")
	require.Equal(t, echoID, wan.cliPort)
	require.Equal(t, netip.MustParseAddr(clientAddress), wan.src6)

	repliedAt := startTime.Add(time.Second)
	nat64s.advanceTo(t, repliedAt)
	oneOutput(t, nat64s.wanRound(t, echoFrame(t, remote, pool, allocated, true)))

	lan = nat64s.echoSession(t, false, echoID)
	require.Equal(t, repliedAt, lan.updatedAt, "the reply refreshes the entry of the client's identifier")
	require.Equal(t, repliedAt.Add(time.Minute), lan.deadline())
	require.Equal(t, 1, entries(nat64s.sessions.Tables()[0]), "the reply writes no second lan entry")
}

// Test_NAT64s_Record_MarksFollowThePackets verifies that the marks of both
// entries of a TCP session follow its packets.
//
// The cases run in order, each on the session the ones before left. A first
// FIN is marked until the next segment, a FIN sharing a SYN closes nothing,
// and a closed session starts over at the client's SYN. The flags of each
// end accumulate in its own byte, a client SYN adds none, and an ordinary
// segment ends the parking a reset made.
func Test_NAT64s_Record_MarksFollowThePackets(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	answered := marks{established: true, lanFlags: flagSYN | flagACK, wanFlags: flagSYN | flagACK}
	cases := []struct {
		name  string
		lan   bool
		flags tcpFlags
		want  marks
	}{
		{name: "the client's SYN opens the session", lan: true, flags: tcpFlags{syn: true}, want: marks{reopening: true, lanFlags: flagSYN}},
		{name: "the remote's answering SYN establishes it", flags: tcpFlags{syn: true, ack: true}, want: marks{established: true, lanFlags: flagSYN, wanFlags: flagSYN | flagACK}},
		{name: "the client's FIN sharing its SYN closes nothing", lan: true, flags: tcpFlags{syn: true, fin: true}, want: marks{reopening: true, established: true, lanFlags: flagSYN, wanFlags: flagSYN | flagACK}},
		{name: "the client's acknowledgement joins its byte", lan: true, flags: tcpFlags{ack: true}, want: answered},
		{name: "the client's first FIN is marked", lan: true, flags: tcpFlags{fin: true, ack: true}, want: marks{established: true, lanClosed: true, firstFin: true, lanFlags: flagSYN | flagACK | flagFIN, wanFlags: flagSYN | flagACK}},
		{name: "the client's second FIN carries no mark on", lan: true, flags: tcpFlags{fin: true, ack: true}, want: marks{established: true, lanClosed: true, lanFlags: flagSYN | flagACK | flagFIN, wanFlags: flagSYN | flagACK}},
		{name: "the remote's next segment carries no mark on", flags: tcpFlags{ack: true, psh: true}, want: marks{established: true, lanClosed: true, lanFlags: flagSYN | flagACK | flagFIN, wanFlags: flagSYN | flagACK | flagPSH}},
		{name: "the remote's first FIN is marked", flags: tcpFlags{fin: true, ack: true}, want: marks{established: true, lanClosed: true, wanClosed: true, firstFin: true, lanFlags: flagSYN | flagACK | flagFIN, wanFlags: flagSYN | flagACK | flagPSH | flagFIN}},
		{name: "the remote's second FIN carries no mark on", flags: tcpFlags{fin: true, ack: true}, want: marks{established: true, lanClosed: true, wanClosed: true, lanFlags: flagSYN | flagACK | flagFIN, wanFlags: flagSYN | flagACK | flagPSH | flagFIN}},
		{name: "the client's SYN starts the session over", lan: true, flags: tcpFlags{syn: true}, want: marks{reopening: true, foundOver: true, lanFlags: flagSYN}},
		{name: "the remote's answer establishes it again", flags: tcpFlags{syn: true, ack: true}, want: marks{established: true, lanFlags: flagSYN, wanFlags: flagSYN | flagACK}},
		{name: "the remote's reset parks it", flags: tcpFlags{rst: true}, want: marks{established: true, reset: true, lanFlags: flagSYN, wanFlags: flagSYN | flagACK | flagRST}},
		{name: "the remote's next segment ends the parking", flags: tcpFlags{ack: true}, want: marks{established: true, lanFlags: flagSYN, wanFlags: flagSYN | flagACK | flagRST | flagACK}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.lan {
				oneOutput(t, nat64s.lanRound(t, clientSegment(t, tc.flags)))
			} else {
				oneOutput(t, nat64s.wanRound(t, remoteSegment(t, tc.flags)))
			}

			nat64s.requireBothEntries(t, tc.want)
		})
	}
}

// Test_NAT64s_Record_ClientSynOnALiveSessionAddsNoFlags verifies that a
// client SYN on a session that goes on adds no flag and latches nothing.
//
// It is taken as one of its packets.
func Test_NAT64s_Record_ClientSynOnALiveSessionAddsNoFlags(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	nat64s.openTCPSession(t)
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{ack: true, psh: true})))
	nat64s.requireBothEntries(t, marks{established: true, lanFlags: flagSYN | flagACK | flagPSH, wanFlags: flagSYN | flagACK})

	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{syn: true})))

	// The SYN leaves the entry marked as reopening until another packet.
	nat64s.requireBothEntries(t, marks{reopening: true, established: true, lanFlags: flagSYN | flagACK | flagPSH, wanFlags: flagSYN | flagACK})
}

// Test_NAT64s_Record_SynWithResetStartsTheSessionOver verifies that a SYN
// carrying a reset starts a live session over.
//
// The session is then one the remote has not answered, keeping the SYN's
// flags alone.
func Test_NAT64s_Record_SynWithResetStartsTheSessionOver(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	nat64s.openTCPSession(t)

	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{syn: true, rst: true})))

	nat64s.requireBothEntries(t, marks{reopening: true, foundOver: true, reset: true, lanFlags: flagSYN | flagRST})
}

// Test_NAT64s_Record_ClientResetOnALiveSessionIsNoRestart verifies that a
// client's reset without a SYN starts nothing over.
//
// A reset without a SYN is one of the session's packets: it parks the
// session, sets the reset for its own packet and adds its flag.
func Test_NAT64s_Record_ClientResetOnALiveSessionIsNoRestart(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	nat64s.openTCPSession(t)

	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{rst: true})))

	nat64s.requireBothEntries(t, marks{established: true, reset: true, lanFlags: flagSYN | flagRST, wanFlags: flagSYN | flagACK})
}

// Test_NAT64s_Record_FinOnAnUnansweredSessionIsNotMarked verifies that no
// first FIN is marked on a session the remote has not answered.
//
// A FIN of either end still closes its half there; no established lifetime is
// cut.
func Test_NAT64s_Record_FinOnAnUnansweredSessionIsNotMarked(t *testing.T) {
	nat64s := setupNAT64s(t, sessionConfig())
	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{syn: true})))

	oneOutput(t, nat64s.lanRound(t, clientSegment(t, tcpFlags{fin: true, ack: true})))
	nat64s.requireBothEntries(t, marks{lanClosed: true, lanFlags: flagSYN | flagFIN | flagACK})

	oneOutput(t, nat64s.wanRound(t, remoteSegment(t, tcpFlags{fin: true, ack: true})))
	nat64s.requireBothEntries(t, marks{lanClosed: true, wanClosed: true, lanFlags: flagSYN | flagFIN | flagACK, wanFlags: flagFIN | flagACK})
}
