package functional

import (
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

// publisherCreateRegistryExtent is the block extent of the create registry in
// the block list of a publisher owner profile.
//
// It repeats the create registry extent the authority package owns. That
// extent is a sum of C structure sizes, and the functional tests are built in
// CI from a checkout without the generated code that package needs, so the
// value is stated here: change both together.
const publisherCreateRegistryExtent = 5243128

// Test_L3BPublisherLaunch checks a CP-only runtime in a guest with a running dataplane.
func Test_L3BPublisherLaunch(t *testing.T) {
	t.Skip("the l3b supervisor no longer has the --publisher mode this test drives; its only publisher mode is publisher-v2, which is prepared but not enabled")
	base := globalPool.Acquire()
	t.Cleanup(func() { globalPool.Release(base) })
	f := base.ForTest(t)
	require.NoError(t, f.RestoreClean("preyanet"))
	require.NoError(t, f.StartYANET(framework.DataplaneConfig(framework.DataplaneOptions{PacketRecircLimit: testPacketRecircLimit}), `gateway:
  instance_id: 0
  server: {endpoint: '0.0.0.0:8080'}
  auth: {mode: disabled}
`))
	blocks := fmt.Sprintf("[128, 256, 304, 304, 80, 512, 8388608, 512, 304, 176, 2048, 128, %d, 256]", publisherCreateRegistryExtent)
	script := `set -eux
d=$(mktemp -d)
owner=
trap 'rc=$?; if [ -n "$owner" ]; then kill -TERM "$owner" 2>/dev/null || true; wait "$owner" || true; fi; cat "$d"/*.log 2>/dev/null || true; cp "$d"/*.log /mnt/logs/ 2>/dev/null || true; echo "KEEP $d"; trap - EXIT; exit "$rc"' EXIT
cp /mnt/build/controlplane/l3b-supervisor /mnt/build/controlplane/yanet-controlplane "$d/"
cat >"$d/owner" <<'YAML'
instance: 9
participants: 1
guards: 2
claims_per_participant: 14
block_bytes: ` + blocks + `
YAML
cat >"$d/cp" <<'YAML'
gateway:
  instance_id: 0
  server: {endpoint: '127.0.0.1:0', http_endpoint: ''}
  auth: {mode: disabled}
modules:
  l3b:
    instance_id: 0
    memory_requirements: 8MB
    publisher:
      initialize_catalogue: true
      slot: 0
      epoch: 1
      profile: {instance: 9, participants: 1, guards: 2, claims_per_participant: 14, block_bytes: ` + blocks + `}
YAML
sed 's/128, 256/256, 128/' "$d/cp" >"$d/wrong"
sha256sum "$d"/owner "$d"/cp "$d"/wrong
rc=0
"$d/l3b-supervisor" --publisher "$d/owner" "$d/yanet-controlplane" "$d/wrong" >"$d/reject.log" 2>&1 || rc=$?
test "$rc" = 1
grep -Fq -e 'l3b instance attachment refused' -e 'publisher profile does not match launch roster' "$d/reject.log"
"$d/l3b-supervisor" --publisher "$d/owner" "$d/yanet-controlplane" "$d/cp" >"$d/accept.log" 2>&1 &
owner=$!
for i in $(seq 1 300); do
  kill -0 "$owner"
  if grep -Fq 'all built-in modules ready' "$d/accept.log"; then break; fi
  sleep .1
done
grep -Fq 'all built-in modules ready' "$d/accept.log"
grep -Eq 'read l3b publisher catalogue header.*"offset": *[1-9][0-9]*, *"identity": *[1-9][0-9]*, *"entries": *0' "$d/accept.log"
if grep -Eq 'registered service in registry.*l3b' "$d/accept.log"; then exit 1; fi
set -- $(ps --ppid "$owner" -o pid=)
test "$#" = 1
child=$1
sha256sum "/proc/$owner/exe" "/proc/$child/exe"
test "$(grep -c '/memfd:yanet-l3b (deleted)' "/proc/$child/maps")" = 1
kill -TERM "$owner"
wait "$owner"
owner=
test ! -d "/proc/$child"
grep -Fq 'l3b publisher admission drained before child shutdown' "$d/accept.log"
grep -Fq 'l3b publisher final catalogue read refused: epoch closed' "$d/accept.log"
echo 'verified: CP mapped once, incompatible extents rejected, child reaped, supervisor exit 0'
`
	const path = "/tmp/l3b-publisher-test.sh"
	require.NoError(t, f.WriteGuestFile(path, script))
	output, err := f.ExecuteCommandWithTimeout("sh "+path, 2*time.Minute)
	t.Log(output)
	require.NoError(t, err)
	require.Contains(t, output, "supervisor exit 0")
}
