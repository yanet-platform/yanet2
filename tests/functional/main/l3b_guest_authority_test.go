package functional

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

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
