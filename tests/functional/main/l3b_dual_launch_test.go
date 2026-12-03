package functional

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

// Test_L3BDualRuntimeLaunch verifies that admission stays held until runtime
// child shutdown completes.
func Test_L3BDualRuntimeLaunch(t *testing.T) {
	base := globalPool.Acquire()
	t.Cleanup(func() { globalPool.Release(base) })
	f := base.ForTest(t)
	require.NoError(t, f.RestoreClean("preyanet"))
	const blocks = "[128, 256, 304, 304, 80, 512, 8388608, 512, 304, 176, 2048, 128, 256, 256]"
	require.NoError(t, f.WriteGuestFile("/tmp/l3b-owner.yaml", "instance: 9\nparticipants: 2\nguards: 4\nclaims_per_participant: 14\nblock_bytes: "+blocks+"\n"))
	require.NoError(t, f.WriteGuestFile("/tmp/l3b-dp.yaml", framework.DataplaneConfig(framework.DataplaneOptions{PacketRecircLimit: testPacketRecircLimit})))
	require.NoError(t, f.WriteGuestFile("/tmp/l3b-cp.yaml", `gateway:
  instance_id: 0
  server: {endpoint: '127.0.0.1:0', http_endpoint: ''}
  auth: {mode: disabled}
modules:
  l3b:
    instance_id: 0
    memory_requirements: 8MB
    publisher:
      initialize_catalogue: true
      prepare_front: {service: svc, vs: vs, policy_json: '{"source":"cw==","key":"aw==","revision":"cg==","denyAll":{}}'}
      slot: 0
      epoch: 1
      profile: {instance: 9, participants: 2, guards: 4, claims_per_participant: 14, block_bytes: `+blocks+`}
`))
	const script = `set -eu
d=$(mktemp -d); owner=
trap 'if [ -n "$owner" ]; then kill -TERM -"$owner" || true; wait "$owner" || true; fi; cat "$d"/*.log; rm -rf "$d"' EXIT
modprobe vfio-pci
"$1/dpdk-devbind.py" --bind=vfio-pci 01:00.0 02:00.0
cp /mnt/build/controlplane/l3b-supervisor "$d/"
dp="$2/dataplane/yanet-dataplane"; cpbin="$2/controlplane/yanet-controlplane"
launch(){ "$d/l3b-supervisor" --publisher-dp /tmp/l3b-owner.yaml "$1" "$dp" /tmp/l3b-dp.yaml "$cpbin" /tmp/l3b-cp.yaml; }
sed 's/128, 256/256, 128/' /tmp/l3b-owner.yaml >"$d/wrong"
rc=0; launch "$d/wrong" >"$d/reject.log" 2>&1 || rc=$?;test "$rc" = 1;grep -Fq 'l3b DP runtime attachment refused' "$d/reject.log"
setsid "$d/l3b-supervisor" --publisher-dp /tmp/l3b-owner.yaml /tmp/l3b-owner.yaml "$dp" /tmp/l3b-dp.yaml "$cpbin" /tmp/l3b-cp.yaml >"$d/accept.log" 2>&1 & owner=$!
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
kill -INT -"$owner";rc=0;wait "$owner"||rc=$?;owner=
# Group SIGINT can race the supervisor context against a child exit.
test "$rc" = 0 || test "$rc" = 1
if grep -Fq 'l3b publisher admission drained before child shutdown' "$d/accept.log";then exit 1;fi
if grep -Fq 'l3b guest shutdown timed out' "$d/accept.log";then exit 1;fi
if grep -Fq 'instance did not drain' "$d/accept.log";then exit 1;fi
grep -q 'dataplane is stopped' "$d/accept.log"
grep -q 'deallocate dataplane' "$d/accept.log"
`
	require.NoError(t, f.WriteGuestFile("/tmp/l3b-dual.sh", script))
	out, err := f.ExecuteCommandWithTimeout(fmt.Sprintf("sh /tmp/l3b-dual.sh %q %q", f.Paths.DPDKDevbindDir, f.Paths.BuildDir), 3*time.Minute)
	t.Log(out)
	require.NoError(t, err)
}
