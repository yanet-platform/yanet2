package functional

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/common/go/testutils/tlscert"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
	"gopkg.in/yaml.v3"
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
	l3bSurvivorIP  = "192.0.2.3"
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

	const agent = `  l3b:
    instance_id: 0
    memory_requirements: 8MB
    policy:
      create_permit_lifetime_ms: 90000
      list_max_records: 1234
      read_max_response_bytes: 4096
      session_timeouts: {tcp: 321, tcp_syn: 0, tcp_time_wait: 765}
`
	baseline := framework.DefaultControlplaneConfig()
	require.Equal(t, 1, strings.Count(baseline, "\nmodules:\n"), "the baseline template holds one modules section")
	require.NotContains(t, baseline, "  l3b:\n", "the baseline template attaches L3B itself: drop the attachment here")
	return strings.Replace(baseline, "\nmodules:\n", "\nmodules:\n"+agent, 1)
}

// l3bGatewayConfig sets the running guest's clock, installs certificates
// and access rules in its writable config mount, and returns the mTLS config.
func l3bGatewayConfig(t *testing.T, machine *framework.TestFramework) string {
	t.Helper()
	ca := tlscert.NewCA(t)
	server := ca.IssueServer(t, "127.0.0.1")
	client := ca.IssueClient(t, "l3b-operator")
	acl := ca.IssueClient(t, "acl-operator")
	// The snapshot restores the guest wall clock before the fixture CA existed.
	_, err := machine.ExecuteCommand(fmt.Sprintf("date -u -s @%d", time.Now().Unix()))
	require.NoError(t, err)
	for name, path := range map[string]string{"ca.pem": ca.BundleFile(), "server.pem": server.CertFile, "server.key": server.KeyFile, "client.pem": client.CertFile, "client.key": client.KeyFile, "acl.pem": acl.CertFile, "acl.key": acl.KeyFile} {
		data, err := os.ReadFile(path)
		require.NoError(t, err)
		require.NoError(t, machine.CreateConfigFile(name, string(data)))
	}
	require.NoError(t, machine.CreateConfigFile("identities.yaml", "identities:\n  - username: l3b-operator\n    groups: [observers]\n  - username: acl-operator\n    groups: [observers]\n"))
	require.NoError(t, machine.CreateConfigFile("permissions.yaml", `permissions:
  groups:
    - name: observers
      permissions:
        - "/controlplane.ynfb.v1.Gateway/ListServices"
        - "/modules.blackhole.controlplane.blackholefb.v1.BlackholeService/*"
        - "/modules.unrdup.controlplane.unrdupfb.v1.UnrdupService/*"
        - "/controlplane.ynfb.v1.CountersService/ByTags"
  users:
    - username: acl-operator
      permissions:
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetServiceStatus"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ApplyServicePolicy"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListServices"
    - username: l3b-operator
      permissions:
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/PrepareCreate"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/CreateVirtualService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/UpdateVirtualService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/RetireVirtualService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/DeleteVirtualService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListVirtualServices"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/CreateModuleConfig"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/UpdateModuleConfig"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListModuleConfigs"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/UpdateRealServerState"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/BatchUpdateRealServerState"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetVirtualService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListSessions"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetModuleConfig"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ResizeVirtualServiceSessions"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/DeleteModuleConfig"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetVirtualServiceStatus"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetModuleConfigStatus"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/CreateService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/UpdateService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/DeleteService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListServices"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetService"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/GetServiceStatus"
        - "/modules.l3b.controlplane.l3bfb.v2.L3bService/ListRealServerStates"
    - username: anonymous
      permissions:
        - "/controlplane.ynfb.v1.ReadinessService/*"
        - "/controlplane.ynfb.v1.Gateway/ListServices"
        - "/controlplane.ynfb.v1.CountersService/*"
        - "/controlplane.ynfb.v1.FunctionService/*"
        - "/controlplane.ynfb.v1.PipelineService/*"
        - "/modules.acl.controlplane.aclfb.v1.ACLService/UpdateConfig"
        - "/modules.route.controlplane.routefb.v1.RouteService/*"
        - "/modules.forward.controlplane.forwardfb.v1.ForwardService/*"
        - "/devices.plain.controlplane.plainfb.v1.DevicePlainService/*"
`))
	return strings.Replace(l3bControlplaneConfig(t), `    endpoint: "0.0.0.0:8080"
  auth:
    mode: disabled`, `    grpc:
      endpoint: "0.0.0.0:8080"
      tls:
        endpoint: "127.0.0.1:8443"
        key_pairs:
          - type: file
            config:
              cert_file: /mnt/config/server.pem
              key_file: /mnt/config/server.key
  auth:
    mode: enabled
    identity_providers:
      - type: file
        path: /mnt/config/identities.yaml
    permissions_path: /mnt/config/permissions.yaml
    authenticators:
      - type: x509
        config:
          ca_sources: [/mnt/config/ca.pem]`, 1)
}

// l3bTrafficConfig prepares the guest gateway and returns a traffic config
// with unrdup, MSS clamping and health checks bound to the guest's boot and
// time namespace. The guest must expose both identifiers through procfs.
func l3bTrafficConfig(t *testing.T, machine *framework.TestFramework) string {
	t.Helper()
	config := l3bGatewayConfig(t, machine)
	config = strings.Replace(config, "      create_permit_lifetime_ms:", "      admission_wait_ms: 1000\n      create_permit_lifetime_ms:", 1)
	return strings.Replace(config, "  l3b:\n", `  unrdup:
    instance_id: 0
    memory_requirements: 4MB
  l3b:
    set_mss: [{name: clamp}]
`, 1)
}

// runTrafficStep returns the guest action's output even on failure.
func runTrafficStep(machine *framework.TestFramework, step string) (string, error) {
	return machine.ExecuteCommandWithTimeout("L3B_TRAFFIC="+step+" /run/traffic -test.run '^Test_L3B_Traffic$' -test.v", time.Minute)
}

// trafficStep requires an explicit pass to catch an empty guest test run.
func trafficStep(t *testing.T, machine *framework.TestFramework, step string) {
	t.Helper()
	output, err := runTrafficStep(machine, step)
	require.NoError(t, err, output)
	require.Contains(t, output, "--- PASS: Test_L3B_Traffic")
	t.Log(output)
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
	name, err := testFramework.ExecuteCommand("od -An -v -tx1 /run/l3b-real-id | tr -d '[:space:]'")
	require.NoError(t, err)
	name = strings.TrimSpace(name)
	require.Regexp(t, "^[a-f0-9]{64}$", name)
	values := selectedCounterValues(
		t, testFramework, "--kind object",
		func(tags map[string]string) bool {
			return tags["object_type"] == "l3b_virtual_service" &&
				tags["object_name"] == fmt.Sprintf("vs-%x", sha256.Sum256([]byte(l3bServiceName)))
		},
		"incoming", "filter_rejected", "real/"+name, "real_disabled", "ring_empty",
	)
	values["forwarded"] = values["real/"+name]
	return values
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
// counted once. The ACL rejects the outsider before L3B sees the frame.
func Test_L3B_UDPSessionToRealServer(t *testing.T) {
	t.Parallel()
	withBootedVM(t, testL3B)
}

// l3bTrafficDataplane gives each TCP flow its own worker without relying on RSS.
func l3bTrafficDataplane() string {
	return fmt.Sprintf(`
dataplane:
  storage: /dev/hugepages/yanet
  dpdk_memory: 128
  loglevel: trace
  packet_recirc_limit: %d
  instances:
    - dp_memory: 96 MiB
      cp_memory: 256 MiB
      numa_id: 0
  devices:
    - port_name: 01:00.0
      mac_addr: 52:54:00:6b:ff:a5
      mtu: 7000
      max_lro_packet_size: 7200
      rss_hash: 0
      queues: [{rx_queue_len: 1024, tx_queue_len: 1024, num_mbufs: 2048}]
    - port_name: 02:00.0
      mac_addr: 52:54:00:11:00:03
      mtu: 7000
      max_lro_packet_size: 7200
      rss_hash: 0
      queues: [{rx_queue_len: 1024, tx_queue_len: 1024, num_mbufs: 2048}]
    - port_name: virtio_user_kni0
      mac_addr: 52:54:00:6b:ff:a5
      mtu: 7000
      max_lro_packet_size: 7200
      rss_hash: 0
      queues: [{rx_queue_len: 1024, tx_queue_len: 1024, num_mbufs: 2048}]
  workers:
    - core_id: 0
      instance_id: 0
      assignments:
        - {device: 01:00.0, queue: 0}
    - core_id: 0
      instance_id: 0
      assignments:
        - {device: 02:00.0, queue: 0}
        - {device: virtio_user_kni0, queue: 0}
  connections:
    - {src_device: 01:00.0, dst_device: virtio_user_kni0}
    - {src_device: virtio_user_kni0, dst_device: 01:00.0}
    - {src_device: 02:00.0, dst_device: 01:00.0}
`, testPacketRecircLimit)
}

// checkShortIPv4 verifies that each worker disposes of a malformed frame
// before any module can count it. Unequal counts identify the ingress port.
func checkShortIPv4(t *testing.T, machine *framework.TestFramework, request []byte) {
	t.Helper()
	acl := func() map[string][]uint64 {
		return selectedCounterValues(t, machine, "--kind module --module-type acl --module-name acl0", nil, "rx", "tx", "drop")
	}
	beforeACL, beforeModule := acl(), l3bModuleCounters(t, machine)
	before := workerCounters(t, machine)
	require.Len(t, before, 2)
	short := bytes.Clone(request)
	short[16], short[17] = 0, 19 // Total length below the minimum IPv4 header size.
	for idx := range before {
		if idx == 1 {
			copy(short, framework.MustParseMAC("52:54:00:11:00:03"))
		}
		for range idx + 1 {
			frames, err := machine.SendPacketAndCaptureAllUnfiltered(idx, 0, short, 300*time.Millisecond)
			require.NoError(t, err)
			for _, frame := range frames {
				require.NotContains(t, string(frame), "before-health")
			}
		}
	}
	after := workerCounters(t, machine)
	require.Len(t, after, len(before))
	for idx, worker := range after {
		require.EqualValues(t, idx, before[idx].WorkerIdx)
		require.EqualValues(t, idx, worker.WorkerIdx)
		require.EqualValues(t, idx+1, worker.RxPackets-before[idx].RxPackets)
		require.EqualValues(t, idx+1, worker.Disposed-before[idx].Disposed)
		require.Equal(t, before[idx].Chained, worker.Chained)
	}
	require.Equal(t, beforeACL, acl())
	require.Equal(t, beforeModule, l3bModuleCounters(t, machine))
	t.Log("both workers disposed of short IPv4 frames before ACL and L3B")
}

// testL3B restarts the VM's YANET with L3B attached, then sends an admitted
// and a refused datagram through it.
func testL3B(testFramework *framework.TestFramework) {
	testFramework.Run("Attach_L3B", func(testFramework *framework.TestFramework, t *testing.T) {
		testFramework.AdoptRunningConfig(l3bTrafficDataplane(), l3bTrafficConfig(t, testFramework))
		require.NoError(t, testFramework.RestartYANET())
		require.NoError(t, testFramework.WaitForDatapathReady(15*time.Second))

		// After the heartbeat, keep guest traffic out of the second worker's RX count.
		_, err := testFramework.ExecuteCommand("ip link set dev kni0 down")
		require.NoError(t, err)
	})

	testFramework.Run("Configure_L3B", func(testFramework *framework.TestFramework, t *testing.T) {
		require.NoError(t, testFramework.CreateConfigFile("l3b-acl.yaml", `rules:
  - kind: RULE_KIND_L4
    actions: [{kind: ACTION_KIND_PASS}]
    sources6: ["2001:db8::1/128"]
    destinations6: ["2001:db8:1::10/128"]
    transports: [{tcp: {}}]
    src_port_ranges: [{from: 0, to: 65535}]
    dst_port_ranges: [{from: 443, to: 443}]
  - kind: RULE_KIND_L4
    actions: [{kind: ACTION_KIND_PASS}]
    sources4: ["10.0.0.0/24"]
    destinations4: ["198.51.100.10/32"]
    transports: [{udp: {}}]
    src_port_ranges: [{from: 0, to: 65535}]
    dst_port_ranges: [{from: 53, to: 53}]
  - kind: RULE_KIND_L4
    actions: [{kind: ACTION_KIND_PASS}]
    sources4: ["10.0.0.0/24"]
    destinations4: ["198.51.100.10/32"]
    transports: [{icmp: {types: {values: [8]}}}]
  - kind: RULE_KIND_L4
    actions: [{kind: ACTION_KIND_PASS}]
    sources4: ["10.0.0.0/24"]
    destinations4: ["198.51.100.10/32"]
    transports: [{icmp: {types: {values: [3]}}}]
  - kind: RULE_KIND_L3
    actions: [{kind: ACTION_KIND_PASS}]
    sources4: ["192.0.2.2/32"]
    destinations4: ["10.0.0.100/32"]
    proto_ranges: [{from: 4, to: 4}]
  - kind: RULE_KIND_L3
    actions: [{kind: ACTION_KIND_DENY}]
    sources4: ["0.0.0.0/0"]
    destinations4: ["0.0.0.0/0"]
    proto_ranges: [{from: 0, to: 255}]
`))
		_, err := testFramework.ExecuteCommand("install -m 700 /mnt/build/tests/functional/l3b-functional-guest /run/traffic")
		require.NoError(t, err)
		{
			trafficStep(t, testFramework, "create")
			paths := testFramework.Paths
			outputs, err := testFramework.ExecuteCommands(
				paths.CLI("yanet-cli-acl")+" update --name acl0 /mnt/config/l3b-acl.yaml",
				paths.CLI("yanet-cli-function")+" update --name=test --chains chain0:1=forward:forward0,acl:acl0,set_mss:clamp,unrdup:reverse,l3b:"+
					l3bModuleName+",route:route0",
				paths.CLI("yanet-cli-pipeline")+" update --name=test --functions test",
				paths.CLI("yanet-cli-device-plain")+" update --name=02:00.0 --input test:1 --output dummy:1",
			)
			require.NoError(t, err, "guest command outputs: %q", outputs)
		}
		trafficStep(t, testFramework, "cold-reset")
		checkDeniedUDP(t, testFramework, "before-health")
		request := createNAT64Packet(net.ParseIP(l3bClientIP), net.ParseIP(l3bVirtualIP),
			&layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 1), Id: 41, Seq: 9}, []byte("before-health"),
		)
		checkShortIPv4(t, testFramework, request)
		frame, err := testFramework.SendPacketAndCapture(0, 0, request, 2*time.Second)
		require.NoError(t, err)
		decoded := gopacket.NewPacket(frame, layers.LayerTypeEthernet, gopacket.Default)
		response, ok := decoded.Layer(layers.LayerTypeICMPv4).(*layers.ICMPv4)
		require.True(t, ok, decoded.Dump())
		require.Equal(t, layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoReply, 0), response.TypeCode)
		require.EqualValues(t, 41, response.Id)
		require.EqualValues(t, 9, response.Seq)
		require.Equal(t, "before-health", string(response.Payload))
		network := decoded.Layer(layers.LayerTypeIPv4).(*layers.IPv4)
		require.Equal(t, l3bClientIP, network.DstIP.String())
		require.Equal(t, l3bVirtualIP, network.SrcIP.String())
		require.EqualValues(t, 64, network.TTL)
		// Keep the ICMP type and outer header intact for the upstream ACL.
		request[14+20+2] ^= 1
		before := l3bModuleCounters(t, testFramework)
		reverse := func() map[string][]uint64 {
			return selectedCounterValues(t, testFramework, "--kind module --module-type unrdup --module-name reverse", nil, "rx", "tx", "drop")
		}
		beforeReverse := reverse()
		frames, err := testFramework.SendPacketAndCaptureAllUnfiltered(0, 0, request, 300*time.Millisecond)
		require.NoError(t, err)
		for _, captured := range frames {
			require.NotContains(t, string(captured), "before-health")
		}
		requirePacketDelta(t, beforeReverse, reverse(), map[string]uint64{"rx": 1, "tx": 0, "drop": 1})
		requirePacketDelta(t, before, l3bModuleCounters(t, testFramework), map[string]uint64{"rx": 0, "tx": 0, "drop": 0})
		trafficStep(t, testFramework, "echo")
		trafficStep(t, testFramework, "empty")
		trafficStep(t, testFramework, "enable")
	})

	stream := func(t *testing.T, machine *framework.TestFramework, step string, build func(uint32) []byte, receive func([]byte)) uint32 {
		t.Helper()
		var inputs [2]*framework.SocketClient
		for idx := range inputs {
			client, err := machine.GetSocketClient(idx)
			require.NoError(t, err)
			require.NoError(t, client.Connect())
			inputs[idx] = client
		}
		secondMAC := framework.MustParseMAC("52:54:00:11:00:03")
		send := func(sequence uint32) error {
			request := build(sequence)
			if sequence%2 == 1 {
				copy(request, secondMAC)
			}
			return inputs[sequence%2].SendPacket(request, "")
		}
		var sent uint32
		for sent < 16 {
			require.NoError(t, send(sent))
			sent++
		}
		var output string
		var stepErr, sendErr error
		done := make(chan struct{})
		go func() {
			defer close(done)
			output, stepErr = runTrafficStep(machine, step)
		}()
		// Pace both inputs independently of replies during publication.
		stopped := make(chan struct{})
		go func() {
			defer close(stopped)
			ticker := time.NewTicker(time.Millisecond)
			defer ticker.Stop()
			for {
				select {
				case <-done:
					return
				case <-ticker.C:
					for range inputs {
						if sendErr = send(sent); sendErr != nil {
							return
						}
						sent++
					}
				}
			}
		}()
		defer func() {
			<-done
			<-stopped
		}()
	capture:
		for {
			frame, err := inputs[0].ReceivePacket(2*time.Second, "")
			if errors.Is(err, framework.ErrCaptureTimeout) {
				select {
				case <-stopped:
					break capture
				default:
					if step != "grow-tcp6" {
						continue
					}
					t.Fatal("no GRE output during TCP6 growth")
				}
			}
			require.NoError(t, err)
			receive(frame)
		}
		<-done
		require.NoError(t, sendErr)
		require.NoError(t, stepErr, output)
		require.Contains(t, output, "--- PASS: Test_L3B_Traffic")
		require.Greater(t, sent, uint32(16))
		t.Log(output)
		return sent
	}
	testFramework.Run("Clamp_IPv6_SYN_before_encapsulation", func(machine *framework.TestFramework, t *testing.T) {
		trafficStep(t, machine, "tcp6")
		clamp := func() map[string][]uint64 {
			return selectedCounterValues(t, machine, "--kind module --module-type set_mss --module-name clamp", nil, "malformed_mss", "drop", "tx")
		}
		before, moduleBefore := clamp(), l3bModuleCounters(t, machine)
		bad := createNAT64Packet(net.ParseIP("2001:db8::1"), net.ParseIP("2001:db8:1::10"), &layers.TCP{
			SrcPort: 10003, DstPort: 443, SYN: true, Window: 1024,
			Options: []layers.TCPOption{
				{OptionType: layers.TCPOptionKindMSS, OptionData: []byte{5, 180}},
				{OptionType: layers.TCPOptionKindMSS, OptionData: []byte{1}},
			},
		}, []byte("l3b-bad-mss"))
		frames, err := machine.SendPacketAndCaptureAllUnfiltered(0, 0, bad, 300*time.Millisecond)
		require.NoError(t, err)
		for _, frame := range frames {
			require.False(t, bytes.Contains(frame, []byte("l3b-bad-mss")))
		}
		after := clamp()
		requirePacketDelta(t, before, after, map[string]uint64{"malformed_mss": 1, "drop": 1, "tx": 0})
		require.EqualValues(t, len(bad), after["malformed_mss"][1]-before["malformed_mss"][1])
		requirePacketDelta(t, moduleBefore, l3bModuleCounters(t, machine), map[string]uint64{"rx": 0, "tx": 0, "drop": 0})
		trafficStep(t, machine, "empty-tcp6")
		syn := func(sequence uint32, mss uint16) []byte {
			transport := &layers.TCP{
				SrcPort: 10001 + layers.TCPPort(sequence%2), DstPort: 443, Seq: sequence, SYN: true, Window: 1024,
			}
			// Sequence zero has no MSS; NOP puts the other values at an odd offset.
			if sequence != 0 {
				transport.Options = []layers.TCPOption{
					{OptionType: layers.TCPOptionKindNop},
					{OptionType: layers.TCPOptionKindMSS, OptionData: []byte{byte(mss >> 8), byte(mss)}},
				}
			}
			return createNAT64Packet(net.ParseIP("2001:db8::1"), net.ParseIP("2001:db8:1::10"), transport, []byte("l3b-tcp6"))
		}
		seen := map[uint32]bool{}
		sent := stream(t, machine, "grow-tcp6", func(sequence uint32) []byte { return syn(sequence, 1460) }, func(frame []byte) {
			packet := gopacket.NewPacket(frame, layers.LayerTypeEthernet, gopacket.Default)
			outer, ok := packet.NetworkLayer().(*layers.IPv4)
			require.True(t, ok)
			require.Equal(t, l3bRealIP, outer.DstIP.String())
			require.Equal(t, "10.0.0.101", outer.SrcIP.String())
			require.Equal(t, layers.IPProtocolGRE, outer.Protocol)
			transport, ok := packet.Layer(layers.LayerTypeTCP).(*layers.TCP)
			require.True(t, ok)
			sequence := transport.Seq
			require.False(t, seen[sequence], "duplicate packet %d", sequence)
			seen[sequence] = true
			require.Equal(t, append([]byte{0, 0, 0x86, 0xdd}, syn(sequence, 1220)[14:]...), outer.Payload)
		})
		for sequence := range sent {
			require.True(t, seen[sequence], "missing packet %d; received %d of %d", sequence, len(seen), sent)
		}
		require.Len(t, seen, int(sent))
		t.Logf("%d numbered GRE packets verified across TCP6 growth", sent)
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
			"incoming": 1, "forwarded": 1,
			"filter_rejected": 0, "real_disabled": 0, "ring_empty": 0,
		})
		requirePacketDelta(t, moduleBefore, l3bModuleCounters(t, testFramework), map[string]uint64{
			"rx": 1, "tx": 1, "drop": 0,
		})

		trafficStep(t, testFramework, "pin")
	})

	testFramework.Run("Datagram_Outside_Source_Filter_Is_Dropped", func(testFramework *framework.TestFramework, t *testing.T) {
		serviceBefore := l3bServiceCounters(t, testFramework)
		moduleBefore := l3bModuleCounters(t, testFramework)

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
			"incoming": 0, "filter_rejected": 0,
			"forwarded": 0, "real_disabled": 0, "ring_empty": 0,
		})
		requirePacketDelta(t, moduleBefore, l3bModuleCounters(t, testFramework), map[string]uint64{
			"rx": 0, "tx": 0, "drop": 0,
		})
		trafficStep(t, testFramework, "unchanged")
	})
	testFramework.Run("Reverse_ICMP_delivery_and_fanout", func(machine *framework.TestFramework, t *testing.T) {
		for _, owned := range []bool{true, false} {
			port := l3bClientPort
			destination := l3bRealIP
			if !owned {
				port++
				destination = "192.0.2.2"
			}
			quoted := createNAT64Packet(net.ParseIP(l3bVirtualIP), net.ParseIP(l3bClientIP), &layers.UDP{SrcPort: l3bVirtualPort, DstPort: port}, []byte("reverse-udp"))
			message := createNAT64Packet(net.ParseIP("10.0.0.9"), net.ParseIP(l3bVirtualIP), &layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeDestinationUnreachable, 3)}, quoted[14:])
			frame, err := machine.SendPacketAndCapture(0, 0, message, 2*time.Second)
			require.NoError(t, err)
			require.Len(t, frame, len(message)+20)
			require.Equal(t, ipv4Bytes(destination), frame[30:34])
			require.Equal(t, message[14:], frame[34:])
			buffer := gopacket.NewSerializeBuffer()
			require.NoError(t, gopacket.SerializeLayers(buffer, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true}, &layers.IPv4{Version: 4, IHL: 5, Id: 1, TTL: 64, Protocol: layers.IPProtocolIPv4, SrcIP: net.ParseIP("192.0.2.2"), DstIP: net.ParseIP("10.0.0.100")}, gopacket.Payload(message[14:])))
			clone := append(bytes.Clone(message[:14]), buffer.Bytes()...)
			if owned {
				frame, err = machine.SendPacketAndCapture(0, 0, clone, 2*time.Second)
				require.NoError(t, err)
				require.Len(t, frame, len(message)+20)
				require.Equal(t, ipv4Bytes(l3bRealIP), frame[30:34])
				require.Equal(t, message[14:], frame[34:])
				// Owned delivery refreshes the deadline; fanout and a clone miss must not.
				trafficStep(t, machine, "pin")
			} else {
				trafficStep(t, machine, "unchanged")
				client := machine.Paths.CLI("yanet-cli-unrdup") +
					" --endpoint grpcs://127.0.0.1:8443 --ca /mnt/config/ca.pem --client-cert /mnt/config/client.pem --client-key /mnt/config/client.key"
				show := client + " show --name reverse"
				output, err := machine.ExecuteCommand(show + " --format json")
				require.NoError(t, err, output)
				var view struct {
					Name     string
					Config   json.RawMessage
					Revision string
					Observed struct {
						Adopted bool
						Budgets []struct {
							CreditMilli uint64 `json:"credit_milli"`
							FanoutReady bool   `json:"fanout_ready"`
						}
					}
				}
				require.NoError(t, json.Unmarshal([]byte(output), &view))
				require.Equal(t, "reverse", view.Name)
				require.Regexp(t, "^[0-9a-f]{64}$", view.Revision)
				require.True(t, view.Observed.Adopted)
				require.Len(t, view.Observed.Budgets, 1)
				require.True(t, view.Observed.Budgets[0].FanoutReady)
				require.EqualValues(t, 1000, view.Observed.Budgets[0].CreditMilli)
				t.Log("unrdup CLI: one token left after fanout, before clone miss")
				frames, err := machine.SendPacketAndCaptureAllUnfiltered(0, 0, clone, 300*time.Millisecond)
				require.NoError(t, err)
				for _, frame := range frames {
					require.NotContains(t, string(frame), "reverse-udp")
				}
				trafficStep(t, machine, "fanout")
				output, err = machine.ExecuteCommand(show + " --config-only > /run/reverse.yaml && " +
					client + " update --name reverse --expected-revision " + view.Revision + " /run/reverse.yaml")
				require.NoError(t, err, output)
				var updated struct{ Revision string }
				require.NoError(t, yaml.Unmarshal([]byte(output), &updated))
				require.Regexp(t, "^[0-9a-f]{64}$", updated.Revision)
				require.NotEqual(t, view.Revision, updated.Revision)
				output, err = machine.ExecuteCommand(show + " --format json")
				require.NoError(t, err, output)
				var published struct{ Revision string }
				require.NoError(t, json.Unmarshal([]byte(output), &published))
				require.Equal(t, updated.Revision, published.Revision)
				output, err = machine.ExecuteCommand(show + " --config-only --format json")
				require.NoError(t, err, output)
				require.JSONEq(t, string(view.Config), output)
			}
		}
		trafficStep(t, machine, "unchanged")
	})
	testFramework.Run("Grow_with_live_pin", func(machine *framework.TestFramework, t *testing.T) {
		trafficStep(t, machine, "wlc")
		trafficStep(t, machine, "resize")
		frame, err := machine.SendPacketAndCapture(0, 0, l3bDatagram(l3bClientIP, "after-growth"), 2*time.Second)
		require.NoError(t, err)
		requireTunnelledToReal(t, frame, "after-growth")
		trafficStep(t, machine, "repin")
	})
	testFramework.Run("Failed_checker_blocks_existing_pin", func(machine *framework.TestFramework, t *testing.T) {
		trafficStep(t, machine, "disable")
		checkDeniedUDP(t, machine, "after-health")
		trafficStep(t, machine, "both-unchanged")
		trafficStep(t, machine, "enable")
		trafficStep(t, machine, "tcp6-refresh")
		trafficStep(t, machine, "exclude")
		trafficStep(t, machine, "reverse-before")
		acl := func() map[string][]uint64 {
			return selectedCounterValues(t, machine, "--kind module --module-type acl --module-name acl0", nil, "rx", "tx", "drop")
		}
		silent := func(packet []byte, marker string) {
			t.Helper()
			before := acl()
			frames, err := machine.SendPacketAndCaptureAllUnfiltered(0, 0, packet, 300*time.Millisecond)
			require.NoError(t, err)
			for _, frame := range frames {
				require.False(t, bytes.Contains(frame, []byte(marker)))
			}
			requirePacketDelta(t, before, acl(), map[string]uint64{"rx": 1, "tx": 1, "drop": 0})
		}
		for _, port := range []layers.UDPPort{l3bClientPort, l3bClientPort + 1} {
			quoted := createNAT64Packet(net.ParseIP(l3bVirtualIP), net.ParseIP(l3bClientIP),
				&layers.UDP{SrcPort: l3bVirtualPort, DstPort: port}, []byte("excluded-quote"))
			msg := createNAT64Packet(net.ParseIP("10.0.0.9"), net.ParseIP(l3bVirtualIP),
				&layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeDestinationUnreachable, 3)}, quoted[14:])
			silent(msg, "excluded-quote")
			buf := gopacket.NewSerializeBuffer()
			require.NoError(t, gopacket.SerializeLayers(buf, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
				&layers.IPv4{Version: 4, IHL: 5, Id: 1, TTL: 64, Protocol: layers.IPProtocolIPv4,
					SrcIP: net.ParseIP("192.0.2.2"), DstIP: net.ParseIP("10.0.0.100")}, gopacket.Payload(msg[14:])))
			silent(append(bytes.Clone(msg[:14]), buf.Bytes()...), "excluded-quote")
		}
		before := l3bModuleCounters(t, machine)
		silent(createNAT64Packet(net.ParseIP(l3bClientIP), net.ParseIP(l3bVirtualIP),
			&layers.ICMPv4{TypeCode: layers.CreateICMPv4TypeCode(layers.ICMPv4TypeEchoRequest, 0), Id: 41, Seq: 10},
			[]byte("excluded-echo")), "excluded-echo")
		requirePacketDelta(t, before, l3bModuleCounters(t, machine), map[string]uint64{"rx": 1, "tx": 0, "drop": 1})
		checkDeniedUDP(t, machine, "after-exclusion")
		trafficStep(t, machine, "reverse-after")
		trafficStep(t, machine, "both-unchanged")

		syn := createNAT64Packet(net.ParseIP("2001:db8::1"), net.ParseIP("2001:db8:1::10"),
			&layers.TCP{SrcPort: 10003, DstPort: 443, SYN: true, Window: 1024}, []byte("surviving-vip"))
		frame, err := machine.SendPacketAndCapture(0, 0, syn, 2*time.Second)
		require.NoError(t, err)
		outer, ok := gopacket.NewPacket(frame, layers.LayerTypeEthernet, gopacket.Default).NetworkLayer().(*layers.IPv4)
		require.True(t, ok)
		require.Equal(t, l3bRealIP, outer.DstIP.String())
		require.Equal(t, layers.IPProtocolGRE, outer.Protocol)
		require.Equal(t, append([]byte{0, 0, 0x86, 0xdd}, syn[14:]...), outer.Payload)
		t.Log("excluded IPv4 VIP: UDP, Echo, ICMP and peer paths blocked; adjacent IPv6 VIP forwarded TCP :443 over GRE")
	})
	testFramework.Run("Remove_active_real_under_UDP_traffic", func(machine *framework.TestFramework, t *testing.T) {
		trafficStep(t, machine, "rebind-udp")
		trafficStep(t, machine, "enable")
		read := func() [2]map[string][]uint64 {
			t.Helper()
			output, err := machine.ExecuteCommand(machine.Paths.CLI("yanet-cli-counters") +
				" --format json --kind module --module-type l3b --module-name " + l3bModuleName +
				" rx tx drop session_read session_refresh ring_empty")
			require.NoError(t, err, output)
			var response struct {
				Groups []struct {
					Counters []struct {
						Name      string
						Instances []struct{ Values []uint64 }
					}
				}
			}
			require.NoError(t, json.Unmarshal([]byte(output), &response))
			workers := [2]map[string][]uint64{{}, {}}
			for _, group := range response.Groups {
				for _, counter := range group.Counters {
					require.Len(t, counter.Instances, len(workers))
					for worker, instance := range counter.Instances {
						require.Len(t, instance.Values, 2, counter.Name)
						values := workers[worker][counter.Name]
						if values == nil {
							values = make([]uint64, 2)
							workers[worker][counter.Name] = values
						}
						values[0] += instance.Values[0]
						values[1] += instance.Values[1]
					}
				}
			}
			return workers
		}
		build := func(sequence uint32) []byte {
			return createNAT64Packet(net.ParseIP(l3bClientIP), net.ParseIP(l3bVirtualIP),
				&layers.UDP{SrcPort: l3bClientPort + layers.UDPPort(sequence%2), DstPort: l3bVirtualPort},
				binary.BigEndian.AppendUint32([]byte("l3b-remove-real"), sequence))
		}
		// Pin both flows to the original real before adding the survivor.
		second := build(1)
		copy(second, framework.MustParseMAC("52:54:00:11:00:03"))
		frame, err := machine.SendPacketAndCapture(1, 0, second, 2*time.Second)
		require.NoError(t, err)
		require.Equal(t, ipv4Bytes(l3bRealIP), frame[30:34])
		require.Equal(t, second[14:], frame[34:])
		trafficStep(t, machine, "add-real")
		for _, tc := range []struct{ health, step, original, survivor string }{
			{"enable-pair", "remove-pinned", l3bRealIP, l3bSurvivorIP},
			{"enable", "remove-real", l3bSurvivorIP, ""},
		} {
			checkUDPDelivery(t, machine, "before-"+tc.health, tc.original)
			trafficStep(t, machine, tc.health)
			before := read()
			var sequences [2][]uint32
			var original [2]uint32
			sent := stream(t, machine, tc.step, build, func(frame []byte) {
				packet := gopacket.NewPacket(frame, layers.LayerTypeEthernet, gopacket.Default)
				outer, ok := packet.NetworkLayer().(*layers.IPv4)
				require.True(t, ok)
				require.Equal(t, layers.IPProtocolIPv4, outer.Protocol)
				datagram, ok := packet.Layer(layers.LayerTypeUDP).(*layers.UDP)
				require.True(t, ok)
				require.Len(t, datagram.Payload, len("l3b-remove-real")+4)
				sequence := binary.BigEndian.Uint32(datagram.Payload[len("l3b-remove-real"):])
				worker := sequence % 2
				destination := outer.DstIP.String()
				if destination == tc.original {
					require.EqualValues(t, len(sequences[worker]), original[worker], "worker %d returned to removed real at %d", worker, sequence)
					original[worker]++
				} else {
					require.Equal(t, tc.survivor, destination, "worker %d sequence %d", worker, sequence)
				}
				require.Equal(t, build(sequence)[14:], outer.Payload)
				sequences[worker] = append(sequences[worker], sequence)
			})
			// Drain both flows before distinguishing reordering from a lost packet.
			after := read()
			require.Zero(t, sent%2)
			for worker, flow := range sequences {
				for idx, sequence := range flow {
					expected := uint32(2*idx + worker)
					if sequence != expected {
						t.Fatalf("worker %d index %d: expected %d, received %d, expected packet found at index %d", worker, idx, expected, sequence, slices.Index(flow, expected))
					}
				}
				count := uint32(len(flow))
				require.Positive(t, original[worker])
				if tc.survivor != "" {
					require.Less(t, original[worker], count)
					require.Equal(t, sent/2, count)
				} else {
					require.Less(t, count, sent/2)
				}
				dropped := sent/2 - count
				requirePacketDelta(t, before[worker], after[worker], map[string]uint64{
					"rx": uint64(sent / 2), "tx": uint64(count), "drop": uint64(dropped),
					"session_read": 0, "session_refresh": 0, "ring_empty": uint64(dropped),
				})
				t.Logf("%s worker %d: sent=%d original=%d survivor=%d dropped=%d", tc.step, worker, sent/2, original[worker], count-original[worker], dropped)
			}
			checkUDPDelivery(t, machine, "after-"+tc.step, tc.survivor)
		}
		trafficStep(t, machine, "readd-real")
		checkDeniedUDP(t, machine, "before-reenable")
		trafficStep(t, machine, "enable")
		require.NoError(t, machine.StopGuestService("yanet-controlplane"))
		frame, err = machine.SendPacketAndCapture(0, 0, l3bDatagram(l3bClientIP, "copy-without-control"), 2*time.Second)
		require.NoError(t, err)
		requireTunnelledToReal(t, frame, "copy-without-control")
	})
}

// checkDeniedUDP expects the ACL to pass the datagram and L3B to drop it.
func checkDeniedUDP(t *testing.T, machine *framework.TestFramework, marker string) {
	t.Helper()
	checkUDPDelivery(t, machine, marker, "")
}

// checkUDPDelivery expects an intact tunnel to the selected real or a counted drop if none remains.
func checkUDPDelivery(t *testing.T, machine *framework.TestFramework, marker, destination string) {
	t.Helper()
	acl := func() map[string][]uint64 {
		return selectedCounterValues(t, machine, "--kind module --module-type acl --module-name acl0", nil, "rx", "tx", "drop")
	}
	aclBefore := acl()
	before := l3bModuleCounters(t, machine)
	request := l3bDatagram(l3bClientIP, marker)
	if destination != "" {
		frame, err := machine.SendPacketAndCapture(0, 0, request, 2*time.Second)
		require.NoError(t, err)
		outer, ok := gopacket.NewPacket(frame, layers.LayerTypeEthernet, gopacket.Default).NetworkLayer().(*layers.IPv4)
		require.True(t, ok)
		require.Equal(t, layers.IPProtocolIPv4, outer.Protocol)
		require.Equal(t, destination, outer.DstIP.String())
		length := binary.BigEndian.Uint16(request[16:18])
		require.Equal(t, request[14:14+length], outer.Payload)
		requirePacketDelta(t, aclBefore, acl(), map[string]uint64{"rx": 1, "tx": 1, "drop": 0})
		requirePacketDelta(t, before, l3bModuleCounters(t, machine), map[string]uint64{"rx": 1, "tx": 1, "drop": 0})
		return
	}
	frames, err := machine.SendPacketAndCaptureAllUnfiltered(0, 0, request, 300*time.Millisecond)
	require.NoError(t, err)
	for _, frame := range frames {
		require.False(t, bytes.Contains(frame, []byte(marker)))
	}
	requirePacketDelta(t, aclBefore, acl(), map[string]uint64{"rx": 1, "tx": 1, "drop": 0})
	requirePacketDelta(t, before, l3bModuleCounters(t, machine), map[string]uint64{"rx": 1, "tx": 0, "drop": 1})
}
