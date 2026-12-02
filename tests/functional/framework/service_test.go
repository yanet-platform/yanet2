package framework_test

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

// Test_GuestLifecycle_VM_RestoreAndRestart verifies that real managed services
// retain forwarding across snapshots and expose startup failure without DEBUG.
func Test_GuestLifecycle_VM_RestoreAndRestart(t *testing.T) {
	image := os.Getenv("YANET_GUEST_LIFECYCLE_IMAGE")
	if image == "" {
		t.Skip("set YANET_GUEST_LIFECYCLE_IMAGE to run the real-VM lifecycle test")
	}
	root, err := filepath.Abs("../../..")
	require.NoError(t, err)
	owner, err := framework.New(&framework.Config{Name: "guest-lifecycle", QEMUImage: image, ProjectRoot: root})
	require.NoError(t, err)
	manager := owner.Global()
	t.Cleanup(func() { require.NoError(t, manager.Stop()) })
	_, err = manager.Start()
	require.NoError(t, err)
	require.NoError(t, manager.WaitForReady(time.Minute))
	require.NoError(t, manager.PrepareLocalStorage())
	require.NoError(t, manager.Mount9P())
	t.Run("busy share prevents snapshot and remains eligible for unmount", func(t *testing.T) {
		require.NoError(t, manager.StartGuestService("hold-share", "/bin/sh", "-c", "cd /mnt/target; touch /tmp/share-held; exec sleep 60"))
		_, err := manager.ExecuteCommand("while ! test -f /tmp/share-held; do sleep 0.01; done")
		require.NoError(t, err)
		require.Error(t, manager.SaveSnapshot("busy-share"))
		require.NoError(t, manager.StopGuestService("hold-share"))
		require.NoError(t, manager.SaveSnapshot("released-share"))
	})
	// Exec succeeds before application readiness fails; preserve that later log.
	require.NoError(t, manager.StartGuestService("readiness-failure", "/bin/sh", "-c", `while ! test -f /tmp/readiness-fail; do sleep 0.01; done; head -c 20000 /dev/zero | tr '\000' x; printf 'readiness failure marker\n'; exit 7`))
	_, err = manager.ExecuteCommand(`touch /tmp/readiness-fail; while [ "$(systemctl show yanet-test-readiness-failure.service -p SubState --value)" = running ]; do sleep 0.01; done`)
	require.NoError(t, err)
	readinessArtifact := startupArtifact(t, manager.GuestServiceFailure("wait for readiness", errors.New("socket missing"), "readiness-failure"))
	t.Run("command deadline kills TERM-ignoring children", func(t *testing.T) {
		command := `trap 'exit 0' TERM; sh -c 'trap "" TERM; echo $$ > /tmp/command-child; exec sleep 60' & wait`
		_, err := manager.ExecuteCommandWithTimeout(command, time.Second)
		require.Error(t, err)
		_, err = manager.ExecuteCommand(`while kill -0 $(cat /tmp/command-child) 2>/dev/null; do sleep 0.01; done`)
		require.NoError(t, err)
	})
	t.Run("stop includes child processes", func(t *testing.T) {
		require.NoError(t, manager.StartGuestService("process-tree", "/bin/sh", "-c", "sleep 60 & echo $! > /tmp/lifecycle-child; wait"))
		_, err := manager.ExecuteCommand("while ! test -s /tmp/lifecycle-child; do sleep 0.01; done; kill -0 $(cat /tmp/lifecycle-child)")
		require.NoError(t, err)
		require.NoError(t, manager.StopGuestService("process-tree"))
		_, err = manager.ExecuteCommand("while kill -0 $(cat /tmp/lifecycle-child) 2>/dev/null; do sleep 0.01; done")
		require.NoError(t, err)
	})
	require.NoError(t, manager.StartYANET(framework.DataplaneConfig(framework.DataplaneOptions{}), framework.DefaultControlplaneConfig()))
	require.NoError(t, manager.WriteGuestFile(manager.Paths.ForwardYAML, framework.DefaultForwardConfig()))
	require.NoError(t, manager.WriteGuestFile(manager.Paths.ConfigDir+"/route0.yaml", framework.DefaultRouteConfig()))
	_, err = manager.ExecuteCommands(manager.CommonConfigCommands()...)
	require.NoError(t, err)
	require.NoError(t, manager.WaitForDatapathReady(10*time.Second))
	require.NoError(t, manager.StartLogTailers())
	require.NoError(t, manager.SaveSnapshot("lifecycle"))
	for range 3 {
		require.NoError(t, manager.RestoreClean("lifecycle"))
		manager.ResetConnections()
		require.NoError(t, manager.WaitForDatapathReady(10*time.Second))
	}
	previousLog, err := manager.ExecuteCommand("readlink /tmp/yanet/logs/yanet-dataplane.log")
	require.NoError(t, err)
	require.NoError(t, manager.RestartYANET())
	currentLog, err := manager.ExecuteCommand("readlink /tmp/yanet/logs/yanet-dataplane.log")
	require.NoError(t, err)
	require.NotEqual(t, previousLog, currentLog, "restart must allocate its own log")
	require.NoError(t, manager.WaitForDatapathReady(10*time.Second))
	require.NoError(t, manager.StartYANET(framework.DataplaneConfig(framework.DataplaneOptions{}), strings.Replace(framework.DefaultControlplaneConfig(), "0.0.0.0:8080", "127.0.0.1:8081", 1)))
	t.Run("TLS readiness uses the guest CLI trust configuration", func(t *testing.T) {
		_, err := manager.ExecuteCommand(`mkdir -p /tmp/readiness-tls /etc/yanet2 && cd /tmp/readiness-tls &&
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj /CN=readiness-ca -keyout ca.key -out ca.pem &&
openssl req -new -newkey rsa:2048 -nodes -subj /CN=localhost -keyout server.key -out server.csr &&
printf 'subjectAltName=IP:127.0.0.1\nextendedKeyUsage=serverAuth\nbasicConstraints=CA:FALSE\n' > extensions &&
openssl x509 -req -in server.csr -CA ca.pem -CAkey ca.key -CAcreateserial -days 1 -extfile extensions -out server.pem`)
		require.NoError(t, err)
		require.NoError(t, manager.WriteGuestFile("/etc/yanet2/cli.yaml", "ca: /tmp/readiness-tls/ca.pem\n"))
		for _, listener := range []string{
			`grpc:
      tls:
        endpoint: "127.0.0.1:8082"
        key_pairs:
          - type: file
            config:
              cert_file: /tmp/readiness-tls/server.pem
              key_file: /tmp/readiness-tls/server.key`,
			`endpoint: "127.0.0.1:8082"
    tls:
      key_pairs:
        - type: file
          config:
            cert_file: /tmp/readiness-tls/server.pem
            key_file: /tmp/readiness-tls/server.key`,
		} {
			config := strings.Replace(framework.DefaultControlplaneConfig(), `endpoint: "0.0.0.0:8080"`, listener, 1)
			require.NoError(t, manager.StartYANET(framework.DataplaneConfig(framework.DataplaneOptions{}), config))
		}
	})
	// A bad argument must preserve the real binary's terminal status.
	err = manager.StartGuestService("bad-dataplane", "/tmp/yanet/build/dataplane/yanet-dataplane", "/missing-config")
	// Successful exec can race immediate exit; inspect the retained state below.
	if err != nil {
		require.Contains(t, err.Error(), "bad-dataplane")
	}
	output, err := manager.ExecuteCommand(`while [ "$(systemctl show yanet-test-bad-dataplane.service -p SubState --value)" = running ]; do sleep 0.01; done; systemctl show yanet-test-bad-dataplane.service -p ExecMainStatus -p Result`)
	require.NoError(t, err)
	require.Contains(t, output, "ExecMainStatus=255")
	require.NoError(t, manager.StopGuestService("bad-dataplane"))
	require.NoError(t, manager.StopGuestService("yanet-controlplane"))
	require.NoError(t, manager.StopGuestService("yanet-dataplane"))
	err = manager.StartYANET("invalid: [", framework.DefaultControlplaneConfig())
	require.Error(t, err)
	require.Contains(t, err.Error(), "evidence:")
	require.Contains(t, err.Error(), "yanet-dataplane")
	require.False(t, strings.Contains(err.Error(), "CMD_START_"))
	artifact := startupArtifact(t, err)
	require.NoError(t, manager.Stop())
	data, readError := os.ReadFile(artifact)
	require.NoError(t, readError)
	var report struct{ Services []struct{ Log string } }
	require.NoError(t, json.Unmarshal(data, &report))
	require.NotEmpty(t, report.Services)
	require.Contains(t, report.Services[0].Log, "invalid config file:")
	data, readError = os.ReadFile(readinessArtifact)
	require.NoError(t, readError)
	var readinessReport struct {
		Services []struct {
			Log       string
			Truncated bool
			State     struct{ ExitStatus string }
		}
	}
	require.NoError(t, json.Unmarshal(data, &readinessReport))
	require.Len(t, readinessReport.Services, 1)
	require.Len(t, readinessReport.Services[0].Log, 8192)
	require.True(t, readinessReport.Services[0].Truncated)
	require.Contains(t, readinessReport.Services[0].Log, "readiness failure marker")
	require.Equal(t, "7", readinessReport.Services[0].State.ExitStatus)
}

// startupArtifact extracts a persisted failure report and schedules its removal.
func startupArtifact(t *testing.T, err error) string {
	t.Helper()
	require.Error(t, err)
	_, artifact, found := strings.Cut(err.Error(), "evidence: ")
	require.True(t, found)
	artifact, _, _ = strings.Cut(artifact, "\n")
	t.Cleanup(func() { _ = os.Remove(artifact) })
	return artifact
}
