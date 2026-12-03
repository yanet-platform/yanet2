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
	"github.com/yanet-platform/yanet2/tests/functional/framework"
	"golang.org/x/sync/errgroup"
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

// Test_Pipeline_LiveMutationsPreserveTraffic verifies that acknowledged
// replacements and refused mutations keep packets flowing.
//
// Complete definitions remain visible through the gateway.
// Detached topology can be deleted and recreated without stopping traffic.
func Test_Pipeline_LiveMutationsPreserveTraffic(t *testing.T) {
	withBootedVM(t, func(fw *framework.TestFramework) {
		function := fw.Paths.CLI("yanet-cli-function") + " --format json"
		pipeline := fw.Paths.CLI("yanet-cli-pipeline") + " --format json"
		_, err := fw.ExecuteCommands(
			function+" update --name=test --chains live:1=forward:forward0,route:route0",
			function+" update --name=spare --chains live:1=forward:forward0,route:route0",
			pipeline+" update --name=test --functions test",
		)
		require.NoError(t, err)

		packet := framework.CreateTCPIPv4Packet(
			net.ParseIP("192.0.2.1"), net.ParseIP("192.0.2.2"),
			[]byte("live topology replacement"), nil,
		)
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

		for idx := range 20 {
			weight := 1 + idx%7
			name := "test"
			if idx%2 == 0 {
				name = "spare"
			}
			_, err := fw.ExecuteCommands(
				fmt.Sprintf("%s update --name=test --chains live:%d=forward:forward0,route:route0", function, weight),
				pipeline+" update --name=test --functions "+name,
			)
			require.NoError(t, err)
			if idx == 0 {
				afterFirstMutation := packets.Load()
				require.Eventually(t, func() bool {
					return packets.Load() > afterFirstMutation
				}, time.Second, 10*time.Millisecond, "traffic must advance after the first mutation")
			}
			output, err := fw.ExecuteCommand(function + " show --name=test")
			require.NoError(t, err)
			require.JSONEq(t, fmt.Sprintf(`{"id":{"name":"test"},"chains":[{"chain":{"name":"live","modules":[{"type":"forward","name":"forward0"},{"type":"route","name":"route0"}]},"weight":%d}]}`, weight), output)
			output, err = fw.ExecuteCommand(pipeline + " show --name=test")
			require.NoError(t, err)
			require.JSONEq(t, fmt.Sprintf(`{"id":{"name":"test"},"functions":[{"name":%q}]}`, name), output)
		}

		beforeFunction, err := fw.ExecuteCommand(function + " show --name=test")
		require.NoError(t, err)
		beforePipeline, err := fw.ExecuteCommand(pipeline + " show --name=test")
		require.NoError(t, err)
		for _, tc := range []struct{ name, command, code string }{
			{"missing live module", function + " update --name=test --chains live:1=route:absent", "FailedPrecondition"},
			{"missing live function", pipeline + " update --name=test --functions absent", "FailedPrecondition"},
			{"delete live function", function + " delete --name=test", "FailedPrecondition"},
			{"delete live pipeline", pipeline + " delete --name=test", "FailedPrecondition"},
			{"get missing function", function + " show --name=absent", "NotFound"},
			{"get missing pipeline", pipeline + " show --name=absent", "NotFound"},
			{"delete missing function", function + " delete --name=absent", "NotFound"},
			{"delete missing pipeline", pipeline + " delete --name=absent", "NotFound"},
		} {
			t.Run(tc.name, func(t *testing.T) {
				output, err := fw.ExecuteCommand(tc.command)
				require.Error(t, err)
				var failure cliErrorEnvelope
				require.NoError(t, json.Unmarshal([]byte(output), &failure))
				require.False(t, failure.OK)
				require.Equal(t, tc.code, failure.Error.Code)
				output, err = fw.ExecuteCommand(function + " show --name=test")
				require.NoError(t, err)
				require.JSONEq(t, beforeFunction, output)
				output, err = fw.ExecuteCommand(pipeline + " show --name=test")
				require.NoError(t, err)
				require.JSONEq(t, beforePipeline, output)
			})
		}

		device := fw.Paths.CLI("yanet-cli-device-plain")
		_, err = fw.ExecuteCommands(
			pipeline+" update --name=retired --functions spare",
			device+" update --name=01:00.0 --input retired:1 --output dummy:1",
			pipeline+" delete --name=test",
			function+" delete --name=test",
			function+" update --name=test --chains live:1=forward:forward0,route:route0",
			pipeline+" update --name=test --functions test",
			device+" update --name=01:00.0 --input test:1 --output dummy:1",
			pipeline+" delete --name=retired",
			function+" delete --name=spare",
		)
		require.NoError(t, err, "detached topology can be reclaimed while its replacement forwards")
	})
}

// Test_Pipeline_IdleDeletionAndRecreation verifies that disconnected
// definitions retain ordering and missing references.
//
// Deleting and recreating a referenced function through the gateway
// preserves the disconnected pipeline.
func Test_Pipeline_IdleDeletionAndRecreation(t *testing.T) {
	withBootedVM(t, func(fw *framework.TestFramework) {
		function := fw.Paths.CLI("yanet-cli-function") + " --format json"
		pipeline := fw.Paths.CLI("yanet-cli-pipeline") + " --format json"
		_, err := fw.ExecuteCommands(
			function+" update --name=idle --chains first:3=route:absent --chains second:7=forward:absent",
			pipeline+" update --name=idle --functions absent,idle,test",
		)
		require.NoError(t, err)
		beforeFunction, err := fw.ExecuteCommand(function + " show --name=idle")
		require.NoError(t, err)
		require.JSONEq(t, `{"id":{"name":"idle"},"chains":[{"chain":{"name":"first","modules":[{"type":"route","name":"absent"}]},"weight":3},{"chain":{"name":"second","modules":[{"type":"forward","name":"absent"}]},"weight":7}]}`, beforeFunction)
		beforePipeline, err := fw.ExecuteCommand(pipeline + " show --name=idle")
		require.NoError(t, err)
		require.JSONEq(t, `{"id":{"name":"idle"},"functions":[{"name":"absent"},{"name":"idle"},{"name":"test"}]}`, beforePipeline)

		for _, command := range []string{function, pipeline} {
			output, err := fw.ExecuteCommand(command + " list")
			require.NoError(t, err)
			var names []struct{ Name string }
			require.NoError(t, json.Unmarshal([]byte(output), &names))
			require.Contains(t, names, struct{ Name string }{"idle"})
		}
		_, err = fw.ExecuteCommand(function + " delete --name=idle")
		require.NoError(t, err)
		output, err := fw.ExecuteCommand(pipeline + " show --name=idle")
		require.NoError(t, err)
		require.JSONEq(t, beforePipeline, output)
		_, err = fw.ExecuteCommands(
			function+" update --name=idle --chains first:3=route:absent --chains second:7=forward:absent",
			pipeline+" delete --name=idle",
			pipeline+" update --name=idle --functions absent,idle,test",
		)
		require.NoError(t, err)
		for _, tc := range []struct{ command, expected string }{
			{function, beforeFunction}, {pipeline, beforePipeline},
		} {
			output, err := fw.ExecuteCommand(tc.command + " show --name=idle")
			require.NoError(t, err)
			require.JSONEq(t, tc.expected, output)
			_, err = fw.ExecuteCommand(tc.command + " delete --name=idle")
			require.NoError(t, err)
			output, err = fw.ExecuteCommand(tc.command + " list")
			require.NoError(t, err)
			var names []struct{ Name string }
			require.NoError(t, json.Unmarshal([]byte(output), &names))
			require.NotContains(t, names, struct{ Name string }{"idle"})
			output, err = fw.ExecuteCommand(tc.command + " show --name=idle")
			require.Error(t, err)
			var failure cliErrorEnvelope
			require.NoError(t, json.Unmarshal([]byte(output), &failure))
			require.Equal(t, "NotFound", failure.Error.Code)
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
