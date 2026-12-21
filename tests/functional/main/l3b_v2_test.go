package functional

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

// Test_L3B_V2Module exercises publication, recovery and dataplane loss through the Gateway.
func Test_L3B_V2Module(t *testing.T) {
	withBootedVM(t, func(machine *framework.TestFramework) {
		machine.Run("Publish_via_Gateway", func(machine *framework.TestFramework, t *testing.T) {
			dataplane := framework.DataplaneConfig(framework.DataplaneOptions{PacketRecircLimit: testPacketRecircLimit})
			config := l3bControlplaneConfig(t, 90000, 321)
			machine.AdoptRunningConfig(dataplane, config)
			require.NoError(t, machine.RestartYANET())
			require.NoError(t, machine.WaitForDatapathReady(15*time.Second))
			paths := machine.Paths
			shared := framework.DefaultGuestPaths()
			dir, err := machine.ExecuteCommand("mktemp -d /run/l3b.XXXXXXXX")
			require.NoError(t, err)
			dir = strings.TrimSpace(dir)
			require.Regexp(t, "^/run/l3b[.][a-zA-Z0-9]{8}$", dir)
			output, err := machine.ExecuteCommand("install -m 700 " + shared.BuildDir + "/tests/functional/l3b-functional-guest " + dir + "/guest")
			require.NoError(t, err, output)
			// A Go test binary exits successfully even when its filter matches nothing.
			tests, err := machine.ExecuteCommand(dir + "/guest -test.list '^Test_Gateway_'")
			require.NoError(t, err)
			run := func(name string) error {
				t.Helper()
				test := "Test_Gateway_" + name
				require.Contains(t, strings.Fields(tests), test)
				result, err := machine.ExecuteCommandWithTimeout("cd "+dir+" && ./guest -test.run '^"+test+"$' -test.v", time.Minute)
				t.Log(result)
				return err
			}
			require.NoError(t, run("ModulePublication"))
			require.NoError(t, machine.StopGuestService("yanet-controlplane"))
			require.NoError(t, machine.CreateConfigFile("recovery-v2.yaml", l3bControlplaneConfig(t, 80000, 654)))
			require.NoError(t, machine.StartGuestService("yanet-controlplane",
				paths.BuildDir+"/controlplane/yanet-controlplane", "-c", shared.ConfigDir+"/recovery-v2.yaml",
			))
			require.Eventually(t, func() bool {
				_, err := machine.ExecuteCommand(paths.CLI("yanet-cli-ready") + " controlplane --endpoint grpc://127.0.0.1:8080 --format json")
				return err == nil
			}, 45*time.Second, time.Second)
			require.NoError(t, run("Recovery"))

			// StartYANET leaves the first publication to the guest, unlike RestartYANET.
			for _, name := range []string{"DataplaneExit", "ColdStart"} {
				probed := false
				require.NoError(t, machine.StartYANETWithProbe(dataplane, config, func() error {
					probed = true
					return run("StorageReady")
				}))
				require.True(t, probed)
				require.NoError(t, run(name))
			}
		})
	})
}
