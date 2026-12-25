package lab_test

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/gopacket/gopacket/pcapgo"
	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/lab"
)

// ethHeaderLen is the length of the Ethernet header of every lab frame.
const ethHeaderLen = 14

// icmpEchoRequest and icmpEchoReply are the ICMP types of the scene frames.
const (
	icmpEchoRequest = 8
	icmpEchoReply   = 0
)

// Test_L3bOptions_ExpectedEgressIsTheReplyAndHop verifies that the expected
// egress of every admitted vector is the L3B Echo Reply of its input with the
// following route hop applied: the reply swaps the IPv4 addresses, sets
// TTL 65, turns the type into an Echo Reply and reseals both checksums; the
// hop swaps the Ethernet addresses, decrements the TTL and reseals the IPv4
// header checksum.
func Test_L3bOptions_ExpectedEgressIsTheReplyAndHop(t *testing.T) {
	manifest, err := lab.LoadManifest(filepath.Join("scenarios", "l3b-options", "manifest.yaml"))
	require.NoError(t, err)
	for _, probe := range manifest.Probes {
		if probe.Expect.PCAP == "" {
			continue
		}
		t.Run(probe.Name, func(t *testing.T) {
			input := readLabFrame(t, filepath.Join("scenarios", "l3b-options", probe.Send.PCAP))
			expected := readLabFrame(t, filepath.Join("scenarios", "l3b-options", probe.Expect.PCAP))
			require.Equal(t, hopFrame(t, echoReplyFrame(t, input)), expected, "the expected egress is not the reply and hop of the input")
		})
	}
}

// Test_L3bOptions_FixturesCarryValidChecksums verifies that every fixture of
// the scene is a valid IPv4/ICMP frame whose IPv4 header checksum and ICMP
// message checksum are valid. The admission path reads both, so a fixture
// that loses its checksum is denied at the ICMP checksum check that follows
// the option scan and stops exercising the vector it names.
func Test_L3bOptions_FixturesCarryValidChecksums(t *testing.T) {
	fixtures, err := filepath.Glob(filepath.Join("scenarios", "l3b-options", "*.pcap"))
	require.NoError(t, err)
	for _, fixture := range fixtures {
		t.Run(filepath.Base(fixture), func(t *testing.T) {
			frame := readLabFrame(t, fixture)
			headerLength := ipv4HeaderLength(t, frame)
			totalLength := ipv4TotalLength(t, frame)
			require.GreaterOrEqual(t, totalLength, headerLength, "the IPv4 total length is shorter than its header")
			require.LessOrEqual(t, ethHeaderLen+headerLength, len(frame), "the IPv4 header does not fit the frame")
			require.Equal(t, ethHeaderLen+totalLength, len(frame), "the IPv4 packet does not fill the frame")
			// The shape guards sit behind the length checks above, which
			// guarantee the frame carries a full IPv4 header.
			require.Equal(t, []byte{0x08, 0x00}, frame[12:14], "the frame is not IPv4 on the wire")
			require.Equal(t, byte(4), frame[ethHeaderLen]>>4, "the frame is not an IPv4 packet")
			require.Equal(t, byte(1), frame[ethHeaderLen+9], "the IPv4 protocol is not ICMP")
			// The admission path reads the ICMP message of even length
			// only: an odd length would need the checksum of a padded
			// message, which this helper does not compute.
			require.Equal(t, 0, (totalLength-headerLength)%2, "the ICMP message has an odd length")
			require.Greater(t, totalLength, headerLength, "the IPv4 packet carries no ICMP message")
			wantType := byte(icmpEchoRequest)
			if strings.HasPrefix(filepath.Base(fixture), "expected-") {
				wantType = icmpEchoReply
			}
			require.Equal(t, wantType, frame[ethHeaderLen+headerLength], "the ICMP type does not match the fixture role")
			require.Equal(t, 0xffff, onesSum(frame[ethHeaderLen:ethHeaderLen+headerLength]), "the IPv4 header checksum is stale")
			require.Equal(t, 0xffff, onesSum(frame[ethHeaderLen+headerLength:ethHeaderLen+totalLength]), "the ICMP message checksum is stale")
		})
	}
}

// readLabFrame reads the frames of a pcap file and returns the first one.
// The lab sends the first packet of a fixture and nothing else, so a fixture
// that carries more than one packet is a mistake.
func readLabFrame(t *testing.T, path string) []byte {
	t.Helper()
	file, err := os.Open(path)
	require.NoError(t, err)
	defer file.Close()
	reader, err := pcapgo.NewReader(file)
	require.NoError(t, err)
	var frames [][]byte
	for {
		data, _, err := reader.ReadPacketData()
		if errors.Is(err, io.EOF) {
			break
		}
		require.NoError(t, err)
		frames = append(frames, data)
	}
	require.Len(t, frames, 1, "the fixture carries %d packets, the lab sends the first one", len(frames))
	return frames[0]
}

// echoReplyFrame renders the frame L3B emits for an admitted echo request:
// addresses swapped, TTL 65, Echo Reply type/code, and both checksums
// resealed with the IPv4 options kept unchanged.
func echoReplyFrame(t *testing.T, frame []byte) []byte {
	t.Helper()
	out := append([]byte(nil), frame...)
	headerLength := ipv4HeaderLength(t, out)
	totalLength := ipv4TotalLength(t, out)
	require.LessOrEqual(t, ethHeaderLen+headerLength, len(out), "the IPv4 header does not fit the frame")
	require.LessOrEqual(t, ethHeaderLen+totalLength, len(out), "the IPv4 packet does not fit the frame")
	for idx := range 4 {
		out[ethHeaderLen+12+idx], out[ethHeaderLen+16+idx] = out[ethHeaderLen+16+idx], out[ethHeaderLen+12+idx]
	}
	out[22] = 65
	// L3B clears the reserved IPv4 flag bit while it rewrites the header.
	out[ethHeaderLen+6] &= 0x7f
	icmpOffset := ethHeaderLen + headerLength
	messageLength := totalLength - headerLength
	require.Greater(t, messageLength, 0, "the IPv4 packet carries no ICMP message")
	out[icmpOffset] = icmpEchoReply
	out[icmpOffset+1] = 0
	out[icmpOffset+2], out[icmpOffset+3] = 0, 0
	checksum := ^uint16(onesSum(out[icmpOffset : icmpOffset+messageLength]))
	out[icmpOffset+2] = byte(checksum >> 8)
	out[icmpOffset+3] = byte(checksum)
	out[ethHeaderLen+10], out[ethHeaderLen+11] = 0, 0
	checksum = ^uint16(onesSum(out[ethHeaderLen : ethHeaderLen+headerLength]))
	out[ethHeaderLen+10] = byte(checksum >> 8)
	out[ethHeaderLen+11] = byte(checksum)
	return out
}

// hopFrame renders the frame a one-hop forward route emits.
func hopFrame(t *testing.T, frame []byte) []byte {
	t.Helper()
	out := append([]byte(nil), frame...)
	headerLength := ipv4HeaderLength(t, out)
	require.LessOrEqual(t, ethHeaderLen+headerLength, len(out), "the IPv4 header does not fit the frame")
	totalLength := ipv4TotalLength(t, out)
	require.LessOrEqual(t, ethHeaderLen+totalLength, len(out), "the IPv4 packet does not fit the frame")
	// The route module drops a frame whose TTL is one, so a frame with such
	// a TTL never reaches the egress.
	require.Greater(t, int(out[22]), 1, "the route module drops this frame")
	out[0], out[6] = out[6], out[0]
	for idx := 1; idx < 6; idx++ {
		out[idx], out[6+idx] = out[6+idx], out[idx]
	}
	out[22]--
	out[ethHeaderLen+10], out[ethHeaderLen+11] = 0, 0
	checksum := ^uint16(onesSum(out[ethHeaderLen : ethHeaderLen+headerLength]))
	out[ethHeaderLen+10] = byte(checksum >> 8)
	out[ethHeaderLen+11] = byte(checksum)
	return out
}

// ipv4HeaderLength returns the length of the IPv4 header of a frame.
func ipv4HeaderLength(t *testing.T, frame []byte) int {
	t.Helper()
	require.GreaterOrEqual(t, len(frame), ethHeaderLen+20, "the frame is too short")
	length := int(frame[ethHeaderLen]&0x0f) * 4
	require.GreaterOrEqual(t, length, 20, "the IPv4 header is too short")
	return length
}

// ipv4TotalLength returns the length of the IPv4 packet of a frame.
func ipv4TotalLength(t *testing.T, frame []byte) int {
	t.Helper()
	require.GreaterOrEqual(t, len(frame), ethHeaderLen+20, "the frame is too short")
	return int(frame[ethHeaderLen+2])<<8 | int(frame[ethHeaderLen+3])
}

// onesSum returns the ones-complement sum of the sixteen-bit words of a
// message. A message with a valid checksum sums to 0xffff.
func onesSum(message []byte) int {
	sum := 0
	for idx := 0; idx < len(message); idx += 2 {
		word := int(message[idx]) << 8
		if idx+1 < len(message) {
			word |= int(message[idx+1])
		}
		sum += word
	}
	for sum > 0xffff {
		sum = (sum & 0xffff) + (sum >> 16)
	}
	return sum
}
