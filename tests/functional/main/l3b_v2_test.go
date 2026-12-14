package functional

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

func Test_L3B_V2Module(t *testing.T) {
	binary := filepath.Join(t.TempDir(), "guest")
	build := exec.CommandContext(t.Context(), "go", "test", "-c", "-o", binary, "./testdata/l3bv2")
	build.Env = append(os.Environ(), "CGO_ENABLED=0", "GOARCH=amd64", "GOOS=linux")
	output, err := build.CombinedOutput()
	require.NoError(t, err, string(output))
	data, err := os.ReadFile(binary)
	require.NoError(t, err)
	supervisor := filepath.Join(t.TempDir(), "l3b-supervisor")
	compile := exec.CommandContext(t.Context(), "go", "build", "-o", supervisor, "../../../modules/l3b/cmd/l3b-supervisor")
	compile.Env = build.Env
	output, err = compile.CombinedOutput()
	require.NoError(t, err, string(output))
	program, err := os.ReadFile(supervisor)
	require.NoError(t, err)
	withBootedVM(t, func(machine *framework.TestFramework) {
		machine.Run("Publish_via_Gateway", func(machine *framework.TestFramework, t *testing.T) {
			config := l3bControlplaneConfig(t)
			machine.AdoptRunningConfig(framework.DataplaneConfig(framework.DataplaneOptions{PacketRecircLimit: testPacketRecircLimit}), config)
			require.NoError(t, machine.RestartYANET())
			require.NoError(t, machine.WaitForDatapathReady(15*time.Second))
			require.NoError(t, machine.CreateConfigFile("guest-v2", string(data)))
			result, err := machine.ExecuteCommandWithTimeout("install -m 700 /mnt/config/guest-v2 /run/guest-v2 && /run/guest-v2 -test.v", time.Minute)
			require.NoError(t, err, result)
			require.Contains(t, result, "--- PASS: Test_Gateway_ModulePublication")
			t.Log(result)
			require.NoError(t, machine.StopGuestService("yanet-controlplane"))
			paths := machine.Paths
			recovery := strings.Replace(config, "tcp: 321", "tcp: 654", 1)
			recovery = strings.Replace(recovery, "create_permit_lifetime_ms: 90000", "create_permit_lifetime_ms: 80000", 1)
			require.NoError(t, machine.CreateConfigFile("recovery-v2.yaml", recovery))
			require.NoError(t, machine.StartGuestService("yanet-controlplane",
				paths.BuildDir+"/controlplane/yanet-controlplane", "-c", "/mnt/config/recovery-v2.yaml",
			))
			require.Eventually(t, func() bool {
				_, err := machine.ExecuteCommand(paths.CLI("yanet-cli-ready") + " controlplane --endpoint grpc://127.0.0.1:8080 --format json")
				return err == nil
			}, 45*time.Second, time.Second)
			result, err = machine.ExecuteCommandWithTimeout("L3B_RECOVER=1 /run/guest-v2 -test.v", time.Minute)
			require.NoError(t, err, result)
			require.Contains(t, result, "--- PASS: Test_Gateway_ModulePublication")
			t.Log(result)
			require.NoError(t, machine.CreateConfigFile("supervisor-v2", string(program)))
			_, err = machine.ExecuteCommand("install -m 700 /mnt/config/supervisor-v2 /run/l3b-supervisor")
			require.NoError(t, err)
			require.NoError(t, machine.StopGuestService("yanet-controlplane"))
			require.NoError(t, machine.StopGuestService("yanet-dataplane"))
			for attempt := range 2 {
				require.NoError(t, machine.StartGuestService("l3b-supervisor", "/run/l3b-supervisor", "publisher-v2",
					paths.BuildDir+"/dataplane/yanet-dataplane", paths.ConfigDir+"/dataplane.yaml",
					paths.BuildDir+"/controlplane/yanet-controlplane", paths.ConfigDir+"/controlplane.yaml",
				))
				func() {
					defer func() { require.NoError(t, machine.StopGuestService("l3b-supervisor")) }()
					log := paths.LogDir + "/l3b-supervisor.log"
					defer func() {
						if t.Failed() {
							tail, _ := machine.ExecuteCommand("tail -20 " + log)
							t.Log(tail)
						}
					}()
					require.Eventually(t, func() bool {
						_, err := machine.ExecuteCommand(paths.CLI("yanet-cli-ready") + " controlplane --endpoint grpc://127.0.0.1:8080 --format json")
						return err == nil
					}, 55*time.Second, time.Second)
					order, err := machine.ExecuteCommand("grep 'l3b-supervisor:' " + log)
					require.NoError(t, err)
					require.Contains(t, order, "l3b-supervisor: dataplane ready\nl3b-supervisor: control plane started")
					t.Log(order)
					command := "L3B_SUPERVISED=1 /run/guest-v2 -test.v"
					if attempt == 0 {
						command = "L3B_EXIT=1 " + command
					}
					result, err := machine.ExecuteCommandWithTimeout(command, time.Minute)
					require.NoError(t, err, result)
					require.Contains(t, result, "--- PASS: Test_Gateway_ModulePublication")
					t.Log(result)
				}()
			}
		})
	})
}
