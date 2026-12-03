package functional

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

func restoreBaselinePipelineCommands(fw *framework.TestFramework) []string {
	p := fw.Paths
	return []string{
		p.CLI("yanet-cli-function") + " update --name=virt --chains chain0:10=forward:forward0",
		p.CLI("yanet-cli-function") + " update --name=test --chains chain2:1=forward:forward0,route:route0",
		p.CLI("yanet-cli-pipeline") + " update --name=bootstrap --functions virt",
		p.CLI("yanet-cli-pipeline") + " update --name=test --functions test",
		p.CLI("yanet-cli-pipeline") + " update --name=dummy --functions",
		p.CLI("yanet-cli-device-plain") + " update --name=01:00.0 --input test:1 --output dummy:1",
		p.CLI("yanet-cli-device-plain") + " update --name=virtio_user_kni0 --input bootstrap:1 --output dummy:1",
	}
}

// liveChain is the chain of the test function, forwarding as the baseline
// does, with its weight left to fill in.
const liveChain = "live:%d=forward:forward0,route:route0"

// cliListEntry is one entry of a JSON list a yanet-cli command prints.
type cliListEntry struct {
	Name string `json:"name"`
}

// topologyCLIs returns the function and pipeline CLIs printing JSON.
func topologyCLIs(fw *framework.TestFramework) (functionCLI, pipelineCLI string) {
	return fw.Paths.CLI("yanet-cli-function") + " --format json",
		fw.Paths.CLI("yanet-cli-pipeline") + " --format json"
}

// liveFunctionJSON returns the test function as the function CLI shows it,
// with its one live chain of the weight.
func liveFunctionJSON(weight int) string {
	return fmt.Sprintf(
		`{"id":{"name":"test"},"chains":[{"chain":{"name":"live","modules":[`+
			`{"type":"forward","name":"forward0"},{"type":"route","name":"route0"}]},"weight":%d}]}`,
		weight,
	)
}

// livePacket returns a packet the test pipeline forwards from port 0.
func livePacket() []byte {
	return framework.CreateTCPIPv4Packet(
		net.ParseIP("192.0.2.1"), net.ParseIP("192.0.2.2"),
		[]byte("live topology replacement"), nil,
	)
}

// requireCLIRefusal runs a command that must fail and checks the status
// code of the JSON error it prints.
func requireCLIRefusal(t *testing.T, fw *framework.TestFramework, command, code string) {
	t.Helper()
	output, err := fw.ExecuteCommand(command)
	require.Error(t, err)
	var failure cliErrorEnvelope
	require.NoError(t, json.Unmarshal([]byte(output), &failure))
	require.False(t, failure.OK)
	require.Equal(t, code, failure.Error.Code)
}

// listedEntries returns the entries a JSON list command prints.
func listedEntries(t *testing.T, fw *framework.TestFramework, command string) []cliListEntry {
	t.Helper()
	output, err := fw.ExecuteCommand(command + " list")
	require.NoError(t, err)
	var entries []cliListEntry
	require.NoError(t, json.Unmarshal([]byte(output), &entries))
	return entries
}

// Test_Pipeline_LiveMutations_PreserveTraffic verifies that replacing the
// function and pipeline a device runs keeps forwarding every packet
// unchanged, each replacement reading back whole once acknowledged.
func Test_Pipeline_LiveMutations_PreserveTraffic(t *testing.T) {
	const mutations = 20

	withBootedVM(t, func(fw *framework.TestFramework) {
		functionCLI, pipelineCLI := topologyCLIs(fw)
		_, err := fw.ExecuteCommands(
			functionCLI+" update --name=test --chains "+fmt.Sprintf(liveChain, 1),
			functionCLI+" update --name=spare --chains "+fmt.Sprintf(liveChain, 1),
			pipelineCLI+" update --name=test --functions test",
		)
		require.NoError(t, err)

		packet := livePacket()
		expected, err := fw.SendPacketAndCapture(0, 0, packet, time.Second)
		require.NoError(t, err)
		parsed, err := fw.PacketParser.ParsePacket(expected)
		require.NoError(t, err)
		require.Equal(t, "192.0.2.1", parsed.SrcIP.String())
		require.Equal(t, "192.0.2.2", parsed.DstIP.String())
		require.Contains(t, string(expected), "live topology replacement")

		stop := make(chan struct{})
		started := make(chan struct{})
		var group errgroup.Group
		var packets atomic.Uint64
		group.Go(func() error {
			defer close(started)
			for {
				select {
				case <-stop:
					return nil
				default:
				}
				output, err := fw.SendPacketAndCapture(0, 0, packet, time.Second)
				if err != nil {
					return fmt.Errorf("packet %d during mutation: %w", packets.Load(), err)
				}
				if !bytes.Equal(expected, output) {
					return fmt.Errorf("packet %d changed during mutation: %x", packets.Load(), output)
				}
				if packets.Add(1) == 1 {
					// The first capture establishes traffic before mutations start.
					started <- struct{}{}
				}
			}
		})
		defer func() {
			close(stop)
			require.NoError(t, group.Wait())
			t.Logf("Verified %d unchanged packets across live mutations", packets.Load())
		}()
		<-started

		for idx := range mutations {
			weight := 1 + idx%7
			function := "test"
			if idx%2 == 0 {
				function = "spare"
			}
			_, err := fw.ExecuteCommands(
				functionCLI+" update --name=test --chains "+fmt.Sprintf(liveChain, weight),
				pipelineCLI+" update --name=test --functions "+function,
			)
			require.NoError(t, err)
			if idx == 0 {
				afterFirstMutation := packets.Load()
				require.Eventually(
					t,
					func() bool { return packets.Load() > afterFirstMutation },
					time.Second,
					10*time.Millisecond,
					"traffic must advance after the first mutation",
				)
			}
			output, err := fw.ExecuteCommand(functionCLI + " show --name=test")
			require.NoError(t, err)
			require.JSONEq(t, liveFunctionJSON(weight), output)
			output, err = fw.ExecuteCommand(pipelineCLI + " show --name=test")
			require.NoError(t, err)
			require.JSONEq(t, fmt.Sprintf(`{"id":{"name":"test"},"functions":[{"name":%q}]}`, function), output)
		}
	})
}

// Test_Pipeline_LiveRefusals_KeepDefinitions verifies that a refused change
// to the function or pipeline a device runs, or to an absent name, reports
// its status and leaves both definitions and forwarding as they were.
func Test_Pipeline_LiveRefusals_KeepDefinitions(t *testing.T) {
	withBootedVM(t, func(fw *framework.TestFramework) {
		functionCLI, pipelineCLI := topologyCLIs(fw)
		beforeFunction, err := fw.ExecuteCommand(functionCLI + " show --name=test")
		require.NoError(t, err)
		beforePipeline, err := fw.ExecuteCommand(pipelineCLI + " show --name=test")
		require.NoError(t, err)

		cases := []struct {
			name    string
			command string
			code    string
		}{
			{
				name:    "missing live module",
				command: functionCLI + " update --name=test --chains live:1=route:absent",
				code:    "FailedPrecondition",
			},
			{
				name:    "missing live function",
				command: pipelineCLI + " update --name=test --functions absent",
				code:    "FailedPrecondition",
			},
			{name: "delete live function", command: functionCLI + " delete --name=test", code: "FailedPrecondition"},
			{name: "delete live pipeline", command: pipelineCLI + " delete --name=test", code: "FailedPrecondition"},
			{name: "get missing function", command: functionCLI + " show --name=absent", code: "NotFound"},
			{name: "get missing pipeline", command: pipelineCLI + " show --name=absent", code: "NotFound"},
			{name: "delete missing function", command: functionCLI + " delete --name=absent", code: "NotFound"},
			{name: "delete missing pipeline", command: pipelineCLI + " delete --name=absent", code: "NotFound"},
		}
		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				requireCLIRefusal(t, fw, tc.command, tc.code)
				output, err := fw.ExecuteCommand(functionCLI + " show --name=test")
				require.NoError(t, err)
				require.JSONEq(t, beforeFunction, output)
				output, err = fw.ExecuteCommand(pipelineCLI + " show --name=test")
				require.NoError(t, err)
				require.JSONEq(t, beforePipeline, output)
			})
		}

		_, err = fw.SendPacketAndCapture(0, 0, livePacket(), time.Second)
		require.NoError(t, err, "the refused changes leave the device forwarding")
	})
}

// Test_Pipeline_DetachedTopology_Reclaimed verifies that a function and a
// pipeline no device runs any more can be deleted and recreated while the
// device runs their replacement.
func Test_Pipeline_DetachedTopology_Reclaimed(t *testing.T) {
	withBootedVM(t, func(fw *framework.TestFramework) {
		functionCLI, pipelineCLI := topologyCLIs(fw)
		deviceCLI := fw.Paths.CLI("yanet-cli-device-plain")
		_, err := fw.ExecuteCommands(
			functionCLI+" update --name=spare --chains "+fmt.Sprintf(liveChain, 1),
			pipelineCLI+" update --name=retired --functions spare",
			deviceCLI+" update --name=01:00.0 --input retired:1 --output dummy:1",
			pipelineCLI+" delete --name=test",
			functionCLI+" delete --name=test",
			functionCLI+" update --name=test --chains "+fmt.Sprintf(liveChain, 1),
			pipelineCLI+" update --name=test --functions test",
			deviceCLI+" update --name=01:00.0 --input test:1 --output dummy:1",
			pipelineCLI+" delete --name=retired",
			functionCLI+" delete --name=spare",
		)
		require.NoError(t, err)

		_, err = fw.SendPacketAndCapture(0, 0, livePacket(), time.Second)
		require.NoError(t, err, "the recreated topology forwards")
	})
}

// Test_Pipeline_IdleDeletionAndRecreation verifies that disconnected
// definitions retain ordering and missing references.
//
// Deleting and recreating a referenced function through the gateway
// preserves the disconnected pipeline.
func Test_Pipeline_IdleDeletionAndRecreation(t *testing.T) {
	const idleChains = "--chains first:3=route:absent --chains second:7=forward:absent"
	const idleFunctions = "--functions absent,idle,test"

	withBootedVM(t, func(fw *framework.TestFramework) {
		functionCLI, pipelineCLI := topologyCLIs(fw)
		_, err := fw.ExecuteCommands(
			functionCLI+" update --name=idle "+idleChains,
			pipelineCLI+" update --name=idle "+idleFunctions,
		)
		require.NoError(t, err)
		beforeFunction, err := fw.ExecuteCommand(functionCLI + " show --name=idle")
		require.NoError(t, err)
		require.JSONEq(t, `{"id":{"name":"idle"},"chains":[`+
			`{"chain":{"name":"first","modules":[{"type":"route","name":"absent"}]},"weight":3},`+
			`{"chain":{"name":"second","modules":[{"type":"forward","name":"absent"}]},"weight":7}]}`,
			beforeFunction,
		)
		beforePipeline, err := fw.ExecuteCommand(pipelineCLI + " show --name=idle")
		require.NoError(t, err)
		require.JSONEq(t,
			`{"id":{"name":"idle"},"functions":[{"name":"absent"},{"name":"idle"},{"name":"test"}]}`,
			beforePipeline,
		)

		for _, command := range []string{functionCLI, pipelineCLI} {
			require.Contains(t, listedEntries(t, fw, command), cliListEntry{Name: "idle"})
		}
		_, err = fw.ExecuteCommand(functionCLI + " delete --name=idle")
		require.NoError(t, err)
		output, err := fw.ExecuteCommand(pipelineCLI + " show --name=idle")
		require.NoError(t, err)
		require.JSONEq(t, beforePipeline, output)
		_, err = fw.ExecuteCommands(
			functionCLI+" update --name=idle "+idleChains,
			pipelineCLI+" delete --name=idle",
			pipelineCLI+" update --name=idle "+idleFunctions,
		)
		require.NoError(t, err)

		for _, tc := range []struct{ command, expected string }{
			{command: functionCLI, expected: beforeFunction},
			{command: pipelineCLI, expected: beforePipeline},
		} {
			output, err := fw.ExecuteCommand(tc.command + " show --name=idle")
			require.NoError(t, err)
			require.JSONEq(t, tc.expected, output)
			_, err = fw.ExecuteCommand(tc.command + " delete --name=idle")
			require.NoError(t, err)
			require.NotContains(t, listedEntries(t, fw, tc.command), cliListEntry{Name: "idle"})
			requireCLIRefusal(t, fw, tc.command+" show --name=idle", "NotFound")
		}
	})
}

// TestNoPipelines checks that no packet will be forwarded through device if
// pipeline assignment map is zero. Each run gets a clean isolated VM so that
// pipeline bindings from other tests do not leak in.
func TestNoPipelines(t *testing.T) {
	t.Parallel()
	runner := newBootedRunner(t)
	runner.RunBooted("Isolated_No_Pipelines", func(fw *framework.TestFramework, t *testing.T) {
		runNoPipelinesTest(fw, t)
	})
}

func runNoPipelinesTest(fw *framework.TestFramework, t *testing.T) {
	fw.Run("Configure_Device_No_Pipelines", func(fw *framework.TestFramework, t *testing.T) {
		p := fw.Paths
		commands := []string{
			// Clear both device assignment maps entirely. Unlike dummy pipeline
			// bindings, an empty input/output mapping guarantees packets have no
			// processing path and keeps the test aligned with its original intent.
			p.CLI("yanet-cli-device-plain") + " update --name=virtio_user_kni0",
			p.CLI("yanet-cli-device-plain") + " update --name=01:00.0",
		}

		_, err := fw.ExecuteCommands(commands...)
		require.NoError(t, err, "Failed to configure device with empty pipelines")
	})

	fw.Run("Test_Packet_Dropped", func(fw *framework.TestFramework, t *testing.T) {
		// Use SrcMAC for both src and dst -- framework skips packets
		// with MAC not equal to the framework one.
		packet := framework.CreateTCPIPv4Packet(
			net.ParseIP("10.0.0.1"),
			net.ParseIP("10.0.0.2"),
			make([]byte, 1000),
			&framework.TCPPacketOpts{
				DstMAC: framework.SrcMAC,
			},
		)

		inputPacket, outputPacket, err := fw.SendPacketAndParse(0, 0, packet, 200*time.Millisecond)
		require.Error(t, err, "Should get error when packet is dropped")
		var netErr net.Error
		require.ErrorAs(t, err, &netErr, "Error should be a net.Error")
		require.True(t, netErr.Timeout(), "Error should be a timeout")
		require.NotNil(t, inputPacket, "Input packet should be parsed")
		require.Nil(t, outputPacket, "Packet should be dropped - no pipelines")
	})

	fw.Run("Restore_Baseline_Device_Pipelines", func(fw *framework.TestFramework, t *testing.T) {
		_, err := fw.ExecuteCommands(restoreBaselinePipelineCommands(fw)...)
		require.NoError(t, err, "Failed to restore baseline device and pipeline bindings")
	})
}
