package functional

import (
	"crypto/sha256"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gopacket/gopacket"
	"github.com/gopacket/gopacket/layers"
	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

// Test_L3B_StagedCLIEncapsulatesTCP verifies that staged CLI publication through
// the real Gateway produces one IPIP packet with an unchanged inner packet.
func Test_L3B_StagedCLIEncapsulatesTCP(t *testing.T) {
	withBootedVM(t, func(testFramework *framework.TestFramework) {
		const connection = " --endpoint grpc://127.0.0.1:8080"
		paths := testFramework.Paths
		require.True(t, paths.LocalMode, "the smoke requires locally staged guest executables")
		logL3BCandidate(t, testFramework)
		servicePath := paths.ConfigDir + "/l3b-smoke-service.yaml"
		modulePath := paths.ConfigDir + "/l3b-smoke-module.yaml"
		forwardPath := paths.ConfigDir + "/l3b-smoke-forward.yaml"
		require.NoError(t, testFramework.WriteGuestFile(servicePath, `
real_servers:
  - destination_address: 172.16.0.10
    source_network: 192.0.2.0/24
source_filter_rules:
  - net4s: [0.0.0.0/0]
    net6s: []
    port_ranges:
      - from: 80
        to: 80
session_index_size: 4096
`))
		require.NoError(t, testFramework.WriteGuestFile(modulePath, `
destination_filter_rules:
  - net4s: [192.168.1.1/32]
    net6s: []
    proto_ranges:
      - proto: tcp
    service: l3b-smoke
`))
		require.NoError(t, testFramework.WriteGuestFile(forwardPath, `
rules:
  - action:
      target: "01:00.0"
      mode: OUT
      counter: l3b_smoke_sink
    devices:
      - name: "01:00.0"
    vlan_ranges:
      - from: 0
        to: 4095
    sources4: [0.0.0.0/0]
    destinations4: [0.0.0.0/0]
`))

		for _, operation := range []struct {
			action string
			file   string
		}{
			{action: "create-service", file: servicePath},
			{action: "update-module-config", file: modulePath},
		} {
			output, err := testFramework.ExecuteCommand(
				paths.CLI("yanet-cli-l3b") + connection + " --format json " +
					operation.action + " --name l3b-smoke --file " + operation.file,
			)
			require.NoError(t, err, "%s: %s", operation.action, output)
			var result struct {
				OK     bool   `json:"ok"`
				Action string `json:"action"`
			}
			require.NoError(t, json.Unmarshal([]byte(output), &result))
			require.True(t, result.OK)
			require.Equal(t, operation.action, result.Action)
		}

		output, err := testFramework.ExecuteCommand(
			paths.CLI("yanet-cli-l3b") + connection +
				" --format json show-service --name l3b-smoke",
		)
		require.NoError(t, err, "%s", output)
		var service struct {
			RealServers []struct {
				DestinationAddress []byte `json:"destination_address"`
				SourceNetwork      string `json:"source_network"`
				Enabled            bool   `json:"enabled"`
				Weight             uint32 `json:"weight"`
			} `json:"real_servers"`
		}
		require.NoError(t, json.Unmarshal([]byte(output), &service))
		require.Len(t, service.RealServers, 1)
		require.Equal(t, []byte{172, 16, 0, 10}, service.RealServers[0].DestinationAddress)
		require.Equal(t, "192.0.2.0/24", service.RealServers[0].SourceNetwork)
		require.True(t, service.RealServers[0].Enabled)
		require.Equal(t, uint32(1), service.RealServers[0].Weight)

		_, err = testFramework.ExecuteCommands(
			paths.CLI("yanet-cli-forward")+connection+" update --name=l3b-smoke "+forwardPath,
			paths.CLI("yanet-cli-function")+connection+
				" update --name=l3b-smoke --chains smoke:1=l3b:l3b-smoke,forward:l3b-smoke",
			paths.CLI("yanet-cli-pipeline")+connection+" update --name=l3b-smoke --functions l3b-smoke",
			paths.CLI("yanet-cli-device-plain")+connection+
				" update --name=01:00.0 --input l3b-smoke:1 --output dummy:1",
		)
		require.NoError(t, err)

		packet := framework.CreateTCPIPv4Packet(
			net.ParseIP("10.0.0.1"), net.ParseIP("192.168.1.1"),
			[]byte("staged L3B CLI to packet smoke"),
			&framework.TCPPacketOpts{DstMAC: framework.SrcMAC},
		)
		packets, err := testFramework.SendPacketAndCaptureAllUnfiltered(
			0, 0, packet, time.Second,
		)
		require.NoError(t, err)
		require.Len(t, packets, 1, "expected exactly one output, including unfiltered traffic")
		decoded := gopacket.NewPacket(packets[0], layers.LayerTypeEthernet, gopacket.Default)
		require.Nil(t, decoded.ErrorLayer())
		outer, ok := decoded.Layer(layers.LayerTypeIPv4).(*layers.IPv4)
		require.True(t, ok, "output must contain an outer IPv4 header")
		require.Equal(t, layers.IPProtocolIPv4, outer.Protocol)
		require.Equal(t, "192.0.2.1", outer.SrcIP.String())
		require.Equal(t, "172.16.0.10", outer.DstIP.String())
		require.Equal(t, packet[14:], outer.Payload, "the complete inner IP packet must be unchanged")
		require.Equal(t, 14+int(outer.Length), len(packets[0]), "unexpected trailing packet bytes")
		expectedOuter := layers.IPv4{
			Version: 4, IHL: 5, Id: 1, TTL: 64,
			Protocol: layers.IPProtocolIPv4,
			SrcIP:    net.ParseIP("192.0.2.1"), DstIP: net.ParseIP("172.16.0.10"),
		}
		expected := gopacket.NewSerializeBuffer()
		require.NoError(t, gopacket.SerializeLayers(
			expected, gopacket.SerializeOptions{FixLengths: true, ComputeChecksums: true},
			&expectedOuter, gopacket.Payload(packet[14:]),
		))
		require.Equal(t, packet[:14], packets[0][:14], "direct forwarding must preserve Ethernet")
		require.Equal(t, expected.Bytes(), packets[0][14:], "outer header, checksum and inner packet must match")
	})
}

// logL3BCandidate records source identity and rejects stale staged executables.
func logL3BCandidate(t *testing.T, testFramework *framework.TestFramework) {
	t.Helper()
	rootOutput, err := exec.Command("git", "rev-parse", "--show-toplevel").Output()
	require.NoError(t, err)
	root := strings.TrimSpace(string(rootOutput))
	for _, arguments := range [][]string{
		{"rev-parse", "HEAD"},
		{"diff", "--binary", "HEAD"},
	} {
		output, err := exec.Command("git", arguments...).Output()
		require.NoError(t, err)
		t.Logf("candidate git %s: %s", strings.Join(arguments, " "), output)
		t.Logf("candidate git %s sha256: %x", strings.Join(arguments, " "), sha256.Sum256(output))
	}
	source, err := os.ReadFile(filepath.Join(root, "tests/functional/main/l3b_test.go"))
	require.NoError(t, err)
	t.Logf("candidate tests/functional/main/l3b_test.go sha256: %x", sha256.Sum256(source))
	artifacts := map[string]string{
		"build/dataplane/yanet-dataplane":       testFramework.Paths.BuildDir + "/dataplane/yanet-dataplane",
		"build/controlplane/yanet-controlplane": testFramework.Paths.BuildDir + "/controlplane/yanet-controlplane",
	}
	for _, name := range framework.CLIBinaryNames {
		artifacts["target/release/"+name] = testFramework.Paths.CLI(name)
	}
	for hostPath, guestPath := range artifacts {
		artifact, err := os.Open(filepath.Join(root, hostPath))
		require.NoError(t, err)
		hash := sha256.New()
		_, err = io.Copy(hash, artifact)
		closeErr := artifact.Close()
		require.NoError(t, err)
		require.NoError(t, closeErr)
		output, err := testFramework.ExecuteCommand("sha256sum " + guestPath)
		require.NoError(t, err)
		fields := strings.Fields(output)
		require.Len(t, fields, 2)
		require.Equal(t, fmt.Sprintf("%x", hash.Sum(nil)), fields[0], "stale staged artifact: %s", guestPath)
		t.Logf("candidate artifact %s staged=%s sha256=%s", hostPath, guestPath, fields[0])
	}
}
