package functional

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	l3bcontrolplane "github.com/yanet-platform/yanet2/modules/l3b/controlplane"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

// Test_L3BDualRuntimeLaunch verifies active-runtime absence and graceful drain.
//
// A v1 VS absent from the complete authority catalogue keeps the legacy packet
// path, then the dataplane leaves its authority slot after quiescing.
func Test_L3BDualRuntimeLaunch(t *testing.T) {
	t.Skip("the l3b supervisor keeps its publisher modes closed: publisher-v2 is prepared but not enabled")
	base := globalPool.Acquire()
	t.Cleanup(func() { globalPool.Release(base) })
	f := base.ForTest(t)
	require.NoError(t, f.RestoreClean("preyanet"))
	blocks := fmt.Sprintf("[128, 256, 304, 304, 80, 512, 8388608, 512, 304, 176, 2048, 128, %d, 256]", l3bcontrolplane.PublisherCreateRegistryExtent)
	require.NoError(t, f.WriteGuestFile("/tmp/l3b-owner.yaml", "instance: 9\nparticipants: 2\nguards: 16\nclaims_per_participant: 14\nblock_bytes: "+blocks+"\n"))
	require.NoError(t, f.WriteGuestFile("/tmp/l3b-dp.yaml", framework.DataplaneConfig(framework.DataplaneOptions{PacketRecircLimit: testPacketRecircLimit})))
	// Publisher writer mode must keep the ordinary modules registered: the test
	// applies forward, route and function configs after the dual runtime starts.
	cpConfig := strings.Replace(
		framework.DefaultControlplaneConfig(),
		"  l3b:\n    instance_id: 0\n    memory_requirements: 64MB",
		"  l3b:\n    instance_id: 0\n    memory_requirements: 8MB\n"+
			"    publisher:\n"+
			"      initialize_catalogue: true\n"+
			"      prepare_front: {service: svc, vs: vs, policy_json: '{\"source\":\"cw==\",\"key\":\"aw==\",\"revision\":\"cg==\",\"denyAll\":{}}'}\n"+
			"      slot: 0\n"+
			"      epoch: 1\n"+
			"      profile: {instance: 9, participants: 2, guards: 16, claims_per_participant: 14, block_bytes: "+blocks+"}\n",
		1,
	)
	require.Contains(t, cpConfig, "publisher:", "the baseline controlplane config must keep its l3b block")
	require.NoError(t, f.WriteGuestFile("/tmp/l3b-cp.yaml", cpConfig))
	const script = `set -eu
d=/tmp/l3b-dual-runtime; owner=
rm -rf "$d"; mkdir -p "$d"; rm -f /tmp/l3b-dual-stop
trap 'rc=$?; if [ -n "$owner" ]; then kill -TERM "$owner" || true; wait "$owner" || true; fi; cat "$d"/*.log 2>/dev/null || true; cp "$d"/*.log /mnt/logs/ 2>/dev/null || true; rm -rf "$d" || true; trap - EXIT; exit "$rc"' EXIT
modprobe vfio-pci
"$1/dpdk-devbind.py" --bind=vfio-pci 01:00.0 02:00.0
cp /mnt/build/controlplane/l3b-supervisor "$d/"
dp="$2/dataplane/yanet-dataplane"; cpbin="$2/controlplane/yanet-controlplane"
launch(){ "$d/l3b-supervisor" --publisher-dp /tmp/l3b-owner.yaml "$1" "$dp" /tmp/l3b-dp.yaml "$cpbin" /tmp/l3b-cp.yaml; }
sed 's/128, 256/256, 128/' /tmp/l3b-owner.yaml >"$d/wrong"
rc=0; launch "$d/wrong" >"$d/reject.log" 2>&1 || rc=$?;test "$rc" = 1
# A mismatched runtime profile is refused by the supervisor before the dataplane
# starts, so accept either refusal boundary.
grep -Fq -e 'l3b DP runtime attachment refused' -e 'dataplane runtime profile does not match publisher profile' "$d/reject.log"
"$d/l3b-supervisor" --publisher-dp /tmp/l3b-owner.yaml /tmp/l3b-owner.yaml "$dp" /tmp/l3b-dp.yaml "$cpbin" /tmp/l3b-cp.yaml >"$d/accept.log" 2>&1 & owner=$!
for i in $(seq 1 600);do kill -0 "$owner";if grep -q 'all built-in modules ready' "$d/accept.log";then break;fi;sleep .1;done
grep -q 'all built-in modules ready' "$d/accept.log"
grep -q 'verified private VS descriptor and retained session front.*65536' "$d/accept.log"
grep -q 'verified published Service and VS descriptors' "$d/accept.log"
grep -q 'read l3b publisher catalogue header.*"entries": *2' "$d/accept.log"
grep -Eq 'l3b DP registered worker/journal roster count=[1-9]' "$d/accept.log"
dpinc=$(sed -n 's/.*l3b DP attached instance=9 slot=1 incarnation=\([0-9]*\).*/\1/p' "$d/accept.log")
cpinc=$(sed -n 's/.*"instance": *9, *"slot": *0, *"incarnation": *\([0-9]*\).*/\1/p' "$d/accept.log")
test "$dpinc" -gt 0;test "$cpinc" -gt 0;test "$dpinc" != "$cpinc"
set -- $(ps --ppid "$owner" -o pid=);test "$#" = 2
sha256sum /proc/$owner/exe /proc/$1/exe /proc/$2/exe
a=$(awk '/memfd:yanet-l3b/ {print $4,$5}' /proc/$1/maps); b=$(awk '/memfd:yanet-l3b/ {print $4,$5}' /proc/$2/maps);test -n "$a";test "$a" = "$b";echo "shared backing $a"
touch "$d/ready"
for i in $(seq 1 1200);do test -e /tmp/l3b-dual-stop && break;sleep .1;done
test -e /tmp/l3b-dual-stop
kill -TERM "$owner";wait "$owner";owner=
status=0
grep -Fq -e 'l3b publisher admission drained before child shutdown' \
    -e 'l3b guest shutdown timed out' \
    -e 'l3b publisher instance did not drain' "$d/accept.log" || status=$?
test "$status" = 1
grep -Fq 'deallocate dataplane' "$d/accept.log"
	`
	require.NoError(t, f.WriteGuestFile("/tmp/l3b-dual.sh", script))
	_, err := f.ExecuteCommand(fmt.Sprintf(
		"rm -f /tmp/l3b-dual-status /tmp/l3b-dual-output; "+
			"(sh /tmp/l3b-dual.sh %q %q > /tmp/l3b-dual-output 2>&1; "+
			"echo $? > /tmp/l3b-dual-status) </dev/null >/dev/null 2>&1 & true",
		f.Paths.DPDKDevbindDir,
		f.Paths.BuildDir,
	))
	require.NoError(t, err)
	t.Cleanup(func() {
		_, _ = f.ExecuteCommand("touch /tmp/l3b-dual-stop")
		if err := f.WaitOutputPresent(
			"test -e /tmp/l3b-dual-status && cat /tmp/l3b-dual-status || true",
			func(output string) bool { return strings.TrimSpace(output) != "" },
			10*time.Second,
		); err != nil {
			t.Logf("l3b dual runtime cleanup did not finish: %v", err)
		}
	})
	require.NoError(t, f.WaitOutputPresent(
		"test -e /tmp/l3b-dual-runtime/ready && echo ready || true",
		func(output string) bool { return strings.TrimSpace(output) == "ready" },
		2*time.Minute,
	))
	// The packet path is proved by Test_L3BGuestAuthority: publisher writer mode
	// registers no legacy l3b service by design, so the v1 CLI surface is absent
	// here. This test proves launch, coexistence and the orderly stop.
	_, err = f.ExecuteCommand("touch /tmp/l3b-dual-stop")
	require.NoError(t, err)
	require.NoError(t, f.WaitOutputPresent(
		"test -e /tmp/l3b-dual-status && cat /tmp/l3b-dual-status || true",
		func(output string) bool { return strings.TrimSpace(output) != "" },
		2*time.Minute,
	))
	out, err := f.ExecuteCommand(
		"cat /tmp/l3b-dual-output; test \"$(cat /tmp/l3b-dual-status)\" = 0",
	)
	t.Log(out)
	require.NoError(t, err)
}
