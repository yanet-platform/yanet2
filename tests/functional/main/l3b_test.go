package functional

import (
	"bytes"
	"encoding/json"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

// The scenario's addresses: an admitted client, a client outside the source
// filter, the virtual address and the real server the traffic is tunnelled to.
const (
	l3bServiceName = "l3b-svc"
	l3bModuleName  = "l3b_0"
	l3bClientIP    = "10.0.0.1"
	l3bOutsiderIP  = "10.0.1.1"
	l3bVirtualIP   = "198.51.100.10"
	l3bRealIP      = "192.0.2.1"
	l3bClientPort  = layers.UDPPort(12345)
	l3bVirtualPort = layers.UDPPort(53)
)

// l3bControlplaneConfig is the baseline control plane configuration with the
// L3B agent attached.
//
// The shared baseline leaves the agent out to keep its memory budget: with
// the L3B arena beside the default agents, the pool could no longer hold two
// agent sets, which a control-plane restart beside a running dataplane
// needs. The scenario restarts YANET with this configuration instead.
func l3bControlplaneConfig(t *testing.T) string {
	t.Helper()

	const agent = "  l3b:\n    instance_id: 0\n    memory_requirements: 8MB\n"
	baseline := framework.DefaultControlplaneConfig()
	require.Equal(t, 1, strings.Count(baseline, "\nmodules:\n"), "the baseline template holds one modules section")
	require.NotContains(t, baseline, "  l3b:\n", "the baseline template attaches L3B itself: drop the attachment here")
	return strings.Replace(baseline, "\nmodules:\n", "\nmodules:\n"+agent, 1)
}

// l3bServiceDocument is the service of the scenario: one real server behind
// a source filter that admits the tunnel network on every destination port.
//
// The UDP session lives 300 seconds, long enough to outlive the scenario
// under slow emulation. The timeouts are in milliseconds.
func l3bServiceDocument() string {
	return `real_servers:
  - destination_address: "` + l3bRealIP + `"
    source_network: "10.0.0.0/24"
source_filter_rules:
  - net6s: []
    net4s: ["10.0.0.0/24"]
    port_ranges:
      - from: 0
        to: 65535
session_timeouts:
  udp: 300000
`
}

// l3bModuleDocument routes UDP for the virtual address to the service.
func l3bModuleDocument() string {
	return `destination_filter_rules:
  - service: ` + l3bServiceName + `
    net6s: []
    net4s: ["` + l3bVirtualIP + `/32"]
    proto_ranges:
      - proto: udp
`
}

// selectedCounterValues reads the named counters through the given filters
// and sums them over the selected groups and workers; nil selects every group.
func selectedCounterValues(
	t *testing.T,
	testFramework *framework.TestFramework,
	filters string,
	selectGroup func(tags map[string]string) bool,
	names ...string,
) map[string][]uint64 {
	t.Helper()

	var command strings.Builder
	command.WriteString(testFramework.Paths.CLI("yanet-cli-counters"))
	command.WriteString(" --format json " + filters)
	for _, name := range names {
		command.WriteString(" " + name)
	}
	output, err := testFramework.ExecuteCommand(command.String())
	require.NoError(t, err, "counters output: %q", output)

	return counterValues(t, output, selectGroup, names...)
}

// l3bServiceCounters reads how the service admits and forwards packets.
//
// The counters CLI filters objects by kind only, so the service is selected
// by its type and name.
func l3bServiceCounters(t *testing.T, testFramework *framework.TestFramework) map[string][]uint64 {
	t.Helper()

	return selectedCounterValues(
		t, testFramework, "--kind object",
		func(tags map[string]string) bool {
			return tags["object_type"] == "l3b_virtual_service" &&
				tags["object_name"] == l3bServiceName
		},
		"incoming", "filter_rejected", "real/0", "real_disabled", "ring_empty",
	)
}

// l3bModuleCounters reads how many packets the L3B module received, forwarded
// and dropped in its chain.
func l3bModuleCounters(t *testing.T, testFramework *framework.TestFramework) map[string][]uint64 {
	t.Helper()

	return selectedCounterValues(
		t, testFramework,
		"--kind module --module-type l3b --module-name "+l3bModuleName,
		nil, "rx", "tx", "drop",
	)
}

// requirePacketDelta verifies the exact packet delta of each named counter
// between two readings.
func requirePacketDelta(
	t *testing.T,
	before, after map[string][]uint64,
	expected map[string]uint64,
) {
	t.Helper()

	for name, want := range expected {
		require.Len(t, before[name], 2, "%s reads packets and bytes", name)
		require.Len(t, after[name], 2, "%s reads packets and bytes", name)
		require.Equal(t, want, after[name][0]-before[name][0], "%s packet delta", name)
	}
}

// l3bSession is one client flow pinned to a real server, as the CLI lists it.
type l3bSession struct {
	SourceAddress []byte `json:"source_address"`
	SourcePort    uint32 `json:"source_port"`
	RealAddress   []byte `json:"real_address"`
	ExpiresAt     uint64 `json:"expires_at"`
}

// l3bSessions returns the whole session list of the service; the listing
// must fit one page.
func l3bSessions(t *testing.T, testFramework *framework.TestFramework) []l3bSession {
	t.Helper()

	output, err := testFramework.ExecuteCommand(
		testFramework.Paths.CLI("yanet-cli-l3b") +
			" list-sessions --name " + l3bServiceName + " --format json",
	)
	require.NoError(t, err, "list-sessions output: %q", output)

	var page struct {
		Sessions   []l3bSession `json:"sessions"`
		NextCursor uint64       `json:"next_cursor"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &page), "list-sessions output: %q", output)
	require.Zero(t, page.NextCursor, "one page must hold the whole list")
	return page.Sessions
}

// requireRealServerEnabled verifies that the service lists its real server as
// enabled; a created service starts with its real servers disabled.
func requireRealServerEnabled(t *testing.T, testFramework *framework.TestFramework) {
	t.Helper()

	output, err := testFramework.ExecuteCommand(
		testFramework.Paths.CLI("yanet-cli-l3b") +
			" show-service --name " + l3bServiceName + " --format json",
	)
	require.NoError(t, err, "show-service output: %q", output)

	var service struct {
		RealServers []struct {
			DestinationAddress []byte `json:"destination_address"`
			Enabled            bool   `json:"enabled"`
		} `json:"real_servers"`
	}
	require.NoError(t, json.Unmarshal([]byte(output), &service), "show-service output: %q", output)
	require.Len(t, service.RealServers, 1)
	require.Equal(t, ipv4Bytes(l3bRealIP), service.RealServers[0].DestinationAddress)
	require.True(t, service.RealServers[0].Enabled)
}

// ipv4Bytes returns the four bytes of an IPv4 address as the CLI prints them.
func ipv4Bytes(address string) []byte {
	return net.ParseIP(address).To4()
}

// l3bDatagram builds the client's UDP datagram to the virtual address. The
// payload tells the datagram apart from the guest's other traffic.
func l3bDatagram(source string, payload string) []byte {
	return createNAT64Packet(
		net.ParseIP(source),
		net.ParseIP(l3bVirtualIP),
		&layers.UDP{SrcPort: l3bClientPort, DstPort: l3bVirtualPort},
		[]byte(payload),
	)
}

// requireTunnelledToReal verifies that a frame carries payload as the client's
// datagram, unchanged, inside an IPv4 tunnel to the real server.
func requireTunnelledToReal(t *testing.T, frame []byte, payload string) {
	t.Helper()

	packet := gopacket.NewPacket(frame, layers.LayerTypeEthernet, gopacket.Default)
	var headers []*layers.IPv4
	for _, layer := range packet.Layers() {
		if header, ok := layer.(*layers.IPv4); ok {
			headers = append(headers, header)
		}
	}
	require.Len(t, headers, 2, "a tunnel header and the client's header: %s", packet.Dump())
	require.Equal(t, ipv4Bytes(l3bRealIP), ipv4Bytes(headers[0].DstIP.String()), "the tunnel ends at the real server")
	require.Equal(t, layers.IPProtocolIPv4, headers[0].Protocol, "the tunnel carries the client's IPv4 header")
	require.Equal(t, ipv4Bytes(l3bClientIP), ipv4Bytes(headers[1].SrcIP.String()), "the client's header keeps its source")
	require.Equal(t, ipv4Bytes(l3bVirtualIP), ipv4Bytes(headers[1].DstIP.String()), "the client's header keeps the virtual address")

	datagram, ok := packet.Layer(layers.LayerTypeUDP).(*layers.UDP)
	require.True(t, ok, "the client's datagram: %s", packet.Dump())
	require.Equal(t, l3bClientPort, datagram.SrcPort)
	require.Equal(t, l3bVirtualPort, datagram.DstPort)
	require.Equal(t, []byte(payload), datagram.Payload)
}

// Test_L3B_UDPSessionToRealServer verifies that an admitted datagram reaches
// the enabled real server and a datagram outside the source filter is dropped.
//
// The admitted datagram leaves as an IP-in-IP frame to the real server with
// its inner packet preserved, is pinned as the service's only session and is
// counted once. The other is dropped by the module, is counted as rejected
// and leaves the session list as it was.
func Test_L3B_UDPSessionToRealServer(t *testing.T) {
	t.Parallel()
	withBootedVM(t, testL3B)
}

// testL3B restarts the VM's YANET with L3B attached, then sends an admitted
// and a refused datagram through it.
func testL3B(testFramework *framework.TestFramework) {
	testFramework.Run("Attach_L3B", func(testFramework *framework.TestFramework, t *testing.T) {
		testFramework.AdoptRunningConfig(
			framework.DataplaneConfig(framework.DataplaneOptions{
				PacketRecircLimit: testPacketRecircLimit,
			}),
			l3bControlplaneConfig(t),
		)
		require.NoError(t, testFramework.RestartYANET())
		require.NoError(t, testFramework.WaitForDatapathReady(15*time.Second))
	})

	testFramework.Run("Configure_L3B", func(testFramework *framework.TestFramework, t *testing.T) {
		require.NoError(t, testFramework.CreateConfigFile("l3b-service.yaml", l3bServiceDocument()))
		require.NoError(t, testFramework.CreateConfigFile("l3b-module.yaml", l3bModuleDocument()))
		// The documents land in the shared configuration directory; the
		// guest's local copy of the configuration does not hold them.
		const sharedConfigDir = "/mnt/config"
		paths := testFramework.Paths
		outputs, err := testFramework.ExecuteCommands(
			paths.CLI("yanet-cli-l3b")+" create-service --name "+l3bServiceName+
				" --file "+sharedConfigDir+"/l3b-service.yaml",
			paths.CLI("yanet-cli-l3b")+" update-real-server-state --name "+l3bServiceName+
				" --index 0 --enabled",
			paths.CLI("yanet-cli-l3b")+" update-module-config --name "+l3bModuleName+
				" --file "+sharedConfigDir+"/l3b-module.yaml",
			paths.CLI("yanet-cli-function")+" update --name=test --chains chain0:1=forward:forward0,l3b:"+
				l3bModuleName+",route:route0",
			paths.CLI("yanet-cli-pipeline")+" update --name=test --functions test",
		)
		require.NoError(t, err, "guest command outputs: %q", outputs)
		requireRealServerEnabled(t, testFramework)
	})

	testFramework.Run("Admitted_Datagram_Is_Tunnelled_And_Pinned", func(testFramework *framework.TestFramework, t *testing.T) {
		serviceBefore := l3bServiceCounters(t, testFramework)
		moduleBefore := l3bModuleCounters(t, testFramework)

		frame, err := testFramework.SendPacketAndCapture(
			0, 0, l3bDatagram(l3bClientIP, "l3b-admitted"), 2*time.Second,
		)
		require.NoError(t, err, "the admitted datagram must leave towards the real server")
		requireTunnelledToReal(t, frame, "l3b-admitted")

		requirePacketDelta(t, serviceBefore, l3bServiceCounters(t, testFramework), map[string]uint64{
			"incoming": 1, "real/0": 1,
			"filter_rejected": 0, "real_disabled": 0, "ring_empty": 0,
		})
		requirePacketDelta(t, moduleBefore, l3bModuleCounters(t, testFramework), map[string]uint64{
			"rx": 1, "tx": 1, "drop": 0,
		})

		sessions := l3bSessions(t, testFramework)
		require.Len(t, sessions, 1, "the admitted datagram is pinned as the only session")
		require.Equal(t, ipv4Bytes(l3bClientIP), sessions[0].SourceAddress)
		require.Equal(t, uint32(l3bClientPort), sessions[0].SourcePort)
		require.Equal(t, ipv4Bytes(l3bRealIP), sessions[0].RealAddress)
	})

	testFramework.Run("Datagram_Outside_Source_Filter_Is_Dropped", func(testFramework *framework.TestFramework, t *testing.T) {
		serviceBefore := l3bServiceCounters(t, testFramework)
		moduleBefore := l3bModuleCounters(t, testFramework)
		pinned := l3bSessions(t, testFramework)

		frames, err := testFramework.SendPacketAndCaptureAllUnfiltered(
			0, 0, l3bDatagram(l3bOutsiderIP, "l3b-rejected"), 300*time.Millisecond,
		)
		require.NoError(t, err, "the capture window must complete")
		// The guest's own traffic also leaves through this port, so every
		// captured frame is checked for the datagram's marker.
		for _, frame := range frames {
			require.False(
				t, bytes.Contains(frame, []byte("l3b-rejected")),
				"a refused datagram must not leave: %x", frame,
			)
		}

		requirePacketDelta(t, serviceBefore, l3bServiceCounters(t, testFramework), map[string]uint64{
			"incoming": 1, "filter_rejected": 1,
			"real/0": 0, "real_disabled": 0, "ring_empty": 0,
		})
		// The module's own accounting shows it dropped the datagram; the
		// capture above is limited to this port and its window.
		requirePacketDelta(t, moduleBefore, l3bModuleCounters(t, testFramework), map[string]uint64{
			"rx": 1, "tx": 0, "drop": 1,
		})
		require.Equal(
			t, pinned, l3bSessions(t, testFramework),
			"a refused datagram leaves the sessions as they were",
		)
	})
}
