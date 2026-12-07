package functional

import (
	"fmt"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

// Test_L3BLegacy_NoRuntimeForwardsToReal verifies that the production binary
// without a policy runtime sends a matched v1 SYN to its configured real.
func Test_L3BLegacy_NoRuntimeForwardsToReal(t *testing.T) {
	withBootedVM(t, func(guest *framework.TestFramework) {
		// The baseline template leaves the l3b agent out, so the test attaches
		// it the way the D92 scenario does.
		guest.AdoptRunningConfig(
			framework.DataplaneConfig(framework.DataplaneOptions{PacketRecircLimit: testPacketRecircLimit}),
			l3bControlplaneConfig(t),
		)
		require.NoError(t, guest.RestartYANET())
		require.NoError(t, guest.WaitForDatapathReady(15*time.Second))
		const servicePath = "/tmp/l3b-legacy-service.yaml"
		const modulePath = "/tmp/l3b-legacy-module.yaml"
		require.NoError(t, guest.WriteGuestFile(servicePath, `real_servers:
  - destination_address: 203.0.113.20
    source_network: 192.0.2.0/24
source_filter_rules:
  - net4s: [198.51.100.10/32]
    net6s: []
    port_ranges: [{from: 0, to: 65535}]
`))
		require.NoError(t, guest.WriteGuestFile(modulePath, `destination_filter_rules:
  - net4s: [198.51.100.20/32]
    net6s: []
    proto_ranges: [{proto: tcp}]
    service: legacy
`))
		l3b := guest.Paths.CLI("yanet-cli-l3b")
		output, err := guest.ExecuteCommands(
			l3b+" create-service --name=legacy --file="+servicePath,
			l3b+" update-real-server-state --name=legacy --index=0 --enabled",
			l3b+" update-module-config --name=legacy --file="+modulePath,
			guest.Paths.CLI("yanet-cli-function")+" update --name=test --chains chain2:1=l3b:legacy,forward:forward0,route:route0",
		)
		require.NoError(t, err, "%v", output)

		packet := framework.CreateTCPIPv4Packet(
			net.ParseIP("198.51.100.10"), net.ParseIP("198.51.100.20"),
			nil, &framework.TCPPacketOpts{SYN: true, Window: 1024},
		)
		_, forwarded, err := guest.SendPacketAndParse(0, 0, packet, time.Second)
		require.NoError(t, err)
		require.NotNil(t, forwarded)
		require.Equal(t, "203.0.113.20", forwarded.DstIP.String())
		require.Equal(t, "ip4in4", forwarded.TunnelType)
		require.NotNil(t, forwarded.InnerPacket)
		require.Equal(t, "198.51.100.20", forwarded.InnerPacket.DstIP.String())
	})
}

// Test_L3BGuestAuthority_AbsentPolicyContinuesLegacyPath verifies that the
// bootstrap-only authority environment preserves the legacy v1 packet path.
func Test_L3BGuestAuthority_AbsentPolicyContinuesLegacyPath(t *testing.T) {
	base := globalPool.Acquire()
	t.Cleanup(func() { globalPool.Release(base) })
	guest := base.ForTest(t)
	require.NoError(t, guest.RestoreClean("preyanet"))
	const controlplane = `
gateway:
  instance_id: 0
  server:
    endpoint: "0.0.0.0:8080"
  auth:
    mode: disabled
modules:
  l3b:
    instance_id: 0
    memory_requirements: 8MB
  forward:
    instance_id: 0
    memory_requirements: 8MB
  route:
    instance_id: 0
    memory_requirements: 8MB

devices:
  plain:
    instance_id: 0
    memory_requirements: 8MB
`
	require.NoError(t, guest.StartYANETWithL3BGuestAuthority(
		framework.DataplaneConfig(framework.DataplaneOptions{
			PacketRecircLimit: testPacketRecircLimit,
		}),
		controlplane,
	))
	// The raw preyanet snapshot has no data-path wiring: devices, forward0 and
	// the FIB route only exist in the baseline snapshot. Without this the packet
	// enters no pipeline and the capture times out.
	_, err := guest.ExecuteCommands(guest.CommonConfigCommands()...)
	require.NoError(t, err)
	logOutput, err := guest.ExecuteCommand(
		"cat " + guest.Paths.LogDir + "/yanet-controlplane.log",
	)
	require.NoError(t, err, "%s", logOutput)
	require.Contains(t, logOutput, "published empty l3b guest catalogue")
	require.Contains(t, logOutput, "dataplane read empty l3b guest catalogue")
	const servicePath = "/tmp/l3b-runtime-absent-service.yaml"
	const modulePath = "/tmp/l3b-runtime-absent-module.yaml"
	require.NoError(t, guest.WriteGuestFile(servicePath, `real_servers:
  - destination_address: 203.0.113.20
    source_network: 192.0.2.0/24
source_filter_rules:
  - net4s: [198.51.100.10/32]
    net6s: []
    port_ranges: [{from: 0, to: 65535}]
`))
	require.NoError(t, guest.WriteGuestFile(modulePath, `destination_filter_rules:
  - net4s: [198.51.100.20/32]
    net6s: []
    proto_ranges: [{proto: tcp}]
    service: legacy
`))
	l3b := guest.Paths.CLI("yanet-cli-l3b")
	output, err := guest.ExecuteCommands(
		l3b+" create-service --name=legacy --file="+servicePath,
		l3b+" update-real-server-state --name=legacy --index=0 --enabled",
		l3b+" update-module-config --name=legacy --file="+modulePath,
		guest.Paths.CLI("yanet-cli-function")+" update --name=test --chains chain2:1=l3b:legacy,forward:forward0,route:route0",
	)
	require.NoError(t, err, "%v", output)

	packet := framework.CreateTCPIPv4Packet(
		net.ParseIP("198.51.100.10"),
		net.ParseIP("198.51.100.20"),
		nil,
		&framework.TCPPacketOpts{SYN: true, Window: 1024},
	)
	_, forwarded, err := guest.SendPacketAndParse(0, 0, packet, time.Second)
	require.NoError(t, err)
	require.NotNil(t, forwarded)
	require.Equal(t, "203.0.113.20", forwarded.DstIP.String())
	require.Equal(t, "ip4in4", forwarded.TunnelType)
}

// Test_L3BGuestAuthority_StartsLegacyService verifies that the guest-owned
// attachments complete and the director serves the legacy l3b read path.
func Test_L3BGuestAuthority_StartsLegacyService(t *testing.T) {
	base := globalPool.Acquire()
	t.Cleanup(func() { globalPool.Release(base) })
	guest := base.ForTest(t)
	require.NoError(t, guest.RestoreClean("preyanet"))
	const controlplane = `
gateway:
  instance_id: 0
  server:
    endpoint: "0.0.0.0:8080"
  auth:
    mode: disabled
modules:
  l3b:
    instance_id: 0
    memory_requirements: 8MB
`
	require.NoError(t, guest.StartYANETWithL3BGuestAuthority(
		framework.DataplaneConfig(framework.DataplaneOptions{PacketRecircLimit: testPacketRecircLimit}),
		controlplane,
	))
	output, err := guest.ExecuteCommand("cat " + guest.Paths.LogDir + "/yanet-controlplane.log")
	require.NoError(t, err, "%s", output)
	require.Contains(t, output, "published empty l3b guest catalogue")
	require.Contains(t, output, "dataplane read empty l3b guest catalogue")
	output, err = guest.ExecuteCommand("cd " + framework.CLIBasePath + " && ./yanet-cli-l3b list-services")
	require.NoError(t, err, "%s", output)

	t.Run("ShutdownDrainsBeforeStoppingChildren", func(t *testing.T) {
		// The PID selects the signal target in this isolated guest. Only the
		// supervisor's retained launch descriptors can prove child exit.
		output, err := guest.ExecuteCommand(`set -- $(pidof l3b-supervisor); test "$#" -eq 1 && kill -TERM "$1"`)
		require.NoError(t, err, "%s", output)
		require.NoError(t, guest.WaitOutputPresent(
			"cat "+guest.Paths.LogDir+"/yanet-controlplane.log",
			func(output string) bool {
				return strings.Contains(output, "l3b guest admission drained before child shutdown")
			}, 30*time.Second,
		))
		require.NoError(t, guest.WaitOutputPresent(
			"if pidof yanet-dataplane yanet-controlplane >/dev/null; then echo running; else echo stopped; fi",
			func(output string) bool {
				return strings.TrimSpace(output) == "stopped"
			}, 30*time.Second,
		))
	})
	t.Run("InterruptedReaderDiscardsUndrainedInstance", func(t *testing.T) {
		const launcher = `set -eu
scratch=$(mktemp -d)
# Leave the bootstrap root unpublished so the real dataplane waits in HELD.
printf '%s\n' '#!/bin/sh' 'exec sleep 60' > "$scratch/controlplane"
chmod 700 "$scratch/controlplane"
"$1/controlplane/l3b-supervisor" "$1/dataplane/yanet-dataplane" "$2/dataplane.yaml" \
  "$scratch/controlplane" "$2/controlplane.yaml" > "$scratch/supervisor.log" 2>&1 &
owner=$!
trap 'if [ -n "$owner" ]; then kill -TERM "$owner" 2>/dev/null || true; wait "$owner" || true; fi; cat "$scratch/supervisor.log"' EXIT
interrupted=false
for attempt in $(seq 1 200); do
  reader=$(ps --ppid "$owner" -o pid=,comm= | awk '$2 == "yanet-dataplane" {print $1}')
  if [ -n "$reader" ] && grep -q '/memfd:yanet-l3b (deleted)' "/proc/$reader/maps" &&
     grep -q '^State:[[:space:]]*S' "/proc/$reader/status"; then
    kill -KILL "$reader"
    interrupted=true
    break
  fi
  sleep 0.025
done
test "$interrupted" = true
status=0
wait "$owner" || status=$?
owner=
test "$status" -eq 1
grep -Fq 'l3b guest instance did not drain; discard without reuse' "$scratch/supervisor.log"
! grep -Fq 'l3b guest admission drained before child shutdown' "$scratch/supervisor.log"
`
		const launcherPath = "/tmp/interrupt-l3b-bootstrap.sh"
		require.NoError(t, guest.WriteGuestFile(launcherPath, launcher))
		output, err := guest.ExecuteCommand(fmt.Sprintf("sh %q %q %q",
			launcherPath, guest.Paths.BuildDir, guest.Paths.ConfigDir,
		))
		require.NoError(t, err, "%s", output)
		require.Contains(t, output, "l3b guest instance did not drain; discard without reuse")
	})
}
