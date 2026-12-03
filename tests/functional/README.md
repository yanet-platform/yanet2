# YANET Functional Testing Framework

`tests/functional/framework` provides the QEMU, serial-console, packet-socket,
and snapshot primitives used by the functional test packages. The preferred
test lifecycle is `SetupHarness`: it prepares a cached baseline template,
starts a reusable VM pool, and restores a clean booted VM for each test.

This document covers framework tests. For an interactive reusable VM, custom
manifests, or built-in packet scenarios, see [`docs/lab.md`](../../docs/lab.md).

## Requirements

- Go version required by the repository.
- QEMU with `qemu-system-x86_64` and `qemu-img`.
- `hdiutil` on macOS or `mkisofs` on Linux for the cloud-init image.
- A prepared functional-test image and Linux x86_64 guest artifacts.
- YANET dataplane, controlplane, operator, and CLI binaries built before the
  VM starts.

The guest is Linux x86_64. A macOS host uses QEMU TCG because KVM is not
available; TCG is slower and may need a larger `YANET_VM_READY_TIMEOUT`.
Native macOS Mach-O binaries cannot run inside the guest, so build guest
artifacts in a Linux x86_64 environment.

Prepare the image and artifacts from the repository root:

```bash
make all
make -C tests/functional prepare-vm
make -C tests/functional test
```

`make -C tests/functional check-deps` checks the host tools. The test target
runs `go test -count=1 -v ./main/...` after preparing the image.

## Staged L3B Smoke

`Test_L3B_StagedCLIEncapsulatesTCP` exercises the staged L3B CLI through the real
Gateway, then checks the resulting packet on the VM packet socket. It creates a
fresh service with one enabled IPv4 real, inspects structured JSON, installs the
module configuration, and activates a function/pipeline with a forwarding sink.
It does not configure the service through Go bindings or mutate published real
state. TCP from `10.0.0.1` to VIP `192.168.1.1` must produce exactly one IPIP
packet with outer source `192.0.2.1`, outer destination `172.16.0.10`, and a
byte-identical inner IP packet.

Use a dedicated Linux x86_64 checkout/container with its own real `build/`,
`target/`, Go caches, and VM images. Check available disk space before building.
Do not reuse another task's build or historical snapshot as candidate evidence.
The prepared guest reserves 256 2-MiB hugepages (512 MiB). The default dataplane
needs 96 MiB dataplane memory, 192 MiB control-plane memory, and 128 MiB DPDK
memory; plugin mode raises control-plane memory to 224 MiB. This preserves the
existing headroom while adding the 64 MiB L3B agent. A custom `YANET_QEMU_IMAGE`
must provide the same hugepage capacity. Reprepare an owned image after changing
cloud-init; an old image with 192 hugepages is insufficient.

Run from that checkout's root, with bounded build parallelism:

```bash
git submodule update --init
meson setup build
GOMAXPROCS=2 meson compile -C build -j2
MAKEFLAGS=-j2 CARGO_BUILD_JOBS=2 GOMAXPROCS=2 make all
go test -count=1 ./tests/functional/framework ./lab/...
make -C tests/functional check-deps
make -C tests/functional prepare-vm
YANET_VM_POOL_SIZE=1 go test -count=1 -v ./tests/functional/main -run '^Test_L3B_StagedCLIEncapsulatesTCP$'
YANET_VM_POOL_SIZE=1 go test -count=1 -v ./tests/functional/main/...
```

Save each command, its complete output, and exit status, including failures.
When piping output through `tee`, enable `set -o pipefail` in Bash so a failed
test cannot appear successful. Record the host/container identity, architecture,
image digest, QEMU acceleration (KVM or TCG), toolchain versions, and any
`YANET_*` overrides. `check-deps` checks VM host tools, not all build dependencies.

### Candidate Identity

Record the full revision rather than a short hash. An uncommitted candidate is
the base revision plus its tracked diff and the contents of every new source
file, not the base revision alone. Before building, retain the output of:

```bash
git rev-parse HEAD
git status --short
git diff --binary HEAD
git ls-files --others --exclude-standard
git submodule status --recursive
```

Save the diff as an evidence artifact and calculate its SHA256, together with
the SHA256 of every listed new source file. Preserve those files with the run.
After building, record artifact identities before running the smoke:

```bash
sha256sum build/dataplane/yanet-dataplane build/controlplane/yanet-controlplane
sha256sum target/release/yanet-cli*
sha256sum tests/functional/yanet-test.qcow2
```

For plugin runs, also hash the loaded
`build/modules/*/dataplane/*_dp_plugin.so` files. Retain the
smoke's provenance output alongside this manifest and its packet assertion
result. The harness stages executables, including `yanet-cli-l3b`, into guest
tmpfs and invokes them using `fw.Paths.CLI`; an ambient guest installation is
not a substitute. Snapshot fingerprints use file size and modification time,
not content hashes, so they do not replace this SHA256 manifest. Record image
hashes before boot, since running a VM can change its disk image.

### Negative Controls

Run each control in a separate disposable copy of the candidate environment,
with private writable artifacts and no shared cached baseline. Retain the exact
control diff or file operation, command, full log, and nonzero exit status.
Use the same anchored smoke command above for each control:

| Control | Change in the disposable copy | Required result |
|---------|-------------------------------|-----------------|
| Missing executable | Move `target/release/yanet-cli-l3b` out of the staging directory before harness setup; do not rebuild it. | Staging or executable verification fails, not a skip or fallback to an installed CLI. |
| Missing registration | Remove only the `modules.l3b` entry from `DefaultControlplaneConfig` in `tests/functional/framework/harness.go`. | The CLI operation through Gateway fails because the L3B service is absent; no direct binding fallback. |
| Wrong packet expectation | In `tests/functional/main/l3b_test.go`, change only the expected outer destination from `172.16.0.10` to `172.16.0.11`, leaving the configured real unchanged. | Packet comparison fails after successful CLI setup. |

A nonzero exit is necessary but not sufficient: an unrelated build, boot, or
tool failure does not validate a packet negative control. Confirm the intended
failure point in its log. Leave the original candidate untouched and rerun the
positive smoke and full main suite there after the controls. Never delete a
shared cache or restore files belonging to another task to reset a control.

Missing binaries, missing registration, invalid CLI JSON, packet timeouts,
unexpected extra packets, or byte mismatches are failures, not reasons to skip.
Separate environment/setup failures from packet-contract failures in the run
report. A passing smoke proves only this fresh-service CLI-to-packet path. It
does not establish replacement ownership safety (C2 #2622), counter-allocation
rejection safety (C3 #2624), or qualification/deployment readiness.

## Minimal Test Package

Use one `Harness` for the package. `SetupHarness` owns preparation and starts
the pool; the caller must call `Harness.Shutdown` and the returned cleanup
function when the package finishes.

```go
package functional

import (
	"fmt"
	"os"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/yanet-platform/yanet2/tests/functional/framework"
)

var harness *framework.Harness

func TestMain(m *testing.M) {
	h, cleanup, err := framework.SetupHarness(framework.HarnessConfig{
		PoolName:    "example",
		BaselineTag: "example",
	})
	if err != nil {
		fmt.Fprintf(os.Stderr, "failed to set up harness: %v\n", err)
		os.Exit(1)
	}
	harness = h
	code := m.Run()
	if err := h.Shutdown(); err != nil {
		fmt.Fprintf(os.Stderr, "failed to shut down harness: %v\n", err)
		code = 1
	}
	cleanup()
	os.Exit(code)
}

func TestExample(t *testing.T) {
	harness.WithBootedVM(t, func(fw *framework.TestFramework) {
		fw.Run("guest-command", func(fw *framework.TestFramework, t *testing.T) {
			output, err := fw.ExecuteCommand("uname -s")
			require.NoError(t, err)
			require.Contains(t, output, "Linux")
		})
	})
}
```

`Harness.WithBootedVM` acquires a pool slot, restores the booted snapshot,
runs the callback, and releases the slot through `t.Cleanup`. It does not start
one new VM for each test. Set `YANET_VM_POOL_SIZE` to increase the number of
long-lived slots; the default is `1`.

The reference package is
[`tests/functional/main/framework_test.go`](main/framework_test.go). It shows
how to add package-specific `Dataplane` options and readiness hooks.

## Harness Configuration

`framework.SetupHarness(framework.HarnessConfig{...})` accepts:

- `PoolName`: name used for VM instances and logs.
- `PoolSize`: number of VM slots; zero uses `YANET_VM_POOL_SIZE`.
- `BaselineTag`: cache namespace for the baseline snapshot. It is required for
  custom YAML, hooks, or extra fingerprint files.
- `QEMUImage`: image path; empty uses `YANET_QEMU_IMAGE` or the standard test
  image under `tests/functional`.
- `ProjectRoot`: canonical repository root; empty uses the current project.
- `Dataplane`, `Controlplane`, `Forward`, `Route`: custom YAML strings. Empty
  values use the framework defaults.
- `Prepare`, `AfterStart`, `ProfileReady`: hooks for custom baseline setup and
  readiness checks.
- `FingerprintFiles`: extra files included in baseline cache invalidation.
- `SkipCommonConfig`: omit the standard kni0, forwarding, route, and pipeline
  setup when the test supplies its own setup.
- `EnableSSHForward`: reserve a host port forwarding to guest SSH for manual
  debugging.
- `ForceStop`: stop VMs even when `YANET_KEEP_VM_ALIVE` is set.

The baseline cache is fingerprinted from the image, generated YAML, binaries,
plugins, and configured extra files. Use a distinct `BaselineTag` when two
packages intentionally need different captured guest state.

## Test Isolation

`ForTest(t)` creates a test-scoped framework with the full test name and logger.
`Harness.WithBootedVM` already returns such a scope for the acquired VM.

`fw.Run(name, fn)` creates a Go subtest and resets packet-socket connections
before calling `fn`. Use it for subtests that intentionally build on the state
left by earlier subtests while keeping each socket stream clean.

`fw.RunWith(snapshot, name, fn)` restores a named VM snapshot, reconnects the
serial console and sockets, then runs the subtest. Use it when a subtest needs
the exact state captured by that snapshot. `fw.RestoreBooted()` is the direct
restore primitive for the booted template; `Harness.Restore` also provides a
baseline fast path and a pre-YANET fallback for non-test callers.

The framework unmounts 9P shares before snapshot operations and remounts them
afterward. Baseline templates copy YANET files to guest tmpfs so running
processes do not hold 9P files open during `loadvm`.

## Guest Paths and Commands

`fw.Paths` describes paths inside the guest:

- `DefaultGuestPaths` uses 9P mounts such as `/mnt/target/release`,
  `/mnt/build`, `/mnt/config`, and `/mnt/logs`.
- `LocalGuestPaths` uses guest tmpfs paths such as `/tmp/yanet/cli`,
  `/tmp/yanet/build`, `/tmp/yanet/config`, and `/tmp/yanet/logs`.

Use `fw.Paths.CLI("yanet-cli-route")` instead of hard-coding a guest CLI path.
The framework exposes:

- `ExecuteCommand(command)` for the default serial command timeout.
- `ExecuteCommandWithTimeout(command, timeout)` for a bounded custom timeout.
- `ExecuteCommands(commands...)` for fail-fast sequential commands.
- `ExecuteCommandsSeparately(commands...)` when every command result is needed.
- `ResetConnections()` to close stale packet sockets after a snapshot restore.

Commands are executed in the guest through the serial console. They are shell
commands inside the guest; host-side arguments should be quoted or passed
through the manifest `argv` rules instead of interpolating untrusted input.

## Packet APIs

The default topology exposes packet interfaces `0` and `1`. Socket clients are
created lazily by `GetSocketClient(index)` and are reset between `Run` calls.

- `SendPacketAndCapture` sends one raw packet and captures one response packet.
- `SendPacketAndCaptureAll` captures all matching response packets until the
  timeout.
- `SendPacketAndCaptureAllUnfiltered` captures every packet observed on the
  selected egress, including packets that are not matched as responses.
- `SendPacketAndParse` returns parsed input and output `PacketInfo` values.
- `SendPacketAndParseAll` and `SendPacketsAndParseAll` parse multiple outputs.

Packet helpers in `packet_builder.go` and the DSL in `packet_dsl.go` build
Ethernet/IP/TCP/UDP fixtures. Use `cmp_options.go` when comparing packet
structures and `packet_parser.go` when raw bytes need structured inspection.

Example packet assertion:

The example assumes the test package imports `time` and defines the packet
fixture and expected bytes.

```go
fw.Run("forwards-udp", func(fw *framework.TestFramework, t *testing.T) {
	input := buildPacket()
	output, err := fw.SendPacketAndCapture(0, 0, input, 2*time.Second)
	require.NoError(t, err)
	require.Equal(t, expectedPacket, output)
})
```

Use `SendPacketAndCaptureAllUnfiltered` when the assertion is about a drop or
when unrelated packets on the egress must be observed rather than filtered.

## Snapshots and Custom Setup

`SetupHarness` captures a reusable `baseline` template after its prepare and
configuration hooks complete. For a custom package:

1. Set a unique `BaselineTag`.
2. Provide custom YAML or hooks in `HarnessConfig`.
3. Use `WithBootedVM` for tests that can start from the captured template.
4. Use `Restore` when the package needs the baseline fast path and fallback.
5. Use `PrepareLocalStorage`, `SaveSnapshot`, and `RestoreAndReconnect` only
   when the test owns an additional snapshot lifecycle.

`SaveSnapshot` captures full VM state. 9P shares must be unmounted before a
manual save; the framework handles this for its standard snapshot helpers.

## Debugging

Environment variables:

- `YANET_QEMU_IMAGE` overrides the base image path.
- `YANET_VM_POOL_SIZE` sets the number of pool slots.
- `YANET_VM_READY_TIMEOUT` overrides readiness timeout with a Go duration such
  as `5m`.
- `YANET_TEST_DEBUG=1` enables verbose framework logging and packet dumps.
- `YANET_KEEP_VM_ALIVE=1` keeps QEMU running after tests for investigation and
  also enables debug logging; `ForceStop` overrides it for a harness.

Use the Makefile targets from `tests/functional`:

```bash
make check-deps
make prepare-vm
make test-run TEST=TestFramework
make debug-vm
make clean
```

The standard test run uses serial access and does not require SSH. SSH host
forwarding is optional and is enabled only when `EnableSSHForward` or the
keep-alive debugging mode requests it.

When debugging a failed run, preserve artifacts with `YANET_TEST_DEBUG=1` and
inspect the QEMU working directory, serial log, QEMU log, and packet dumps.
Use `docs/lab.md` for the reusable Lab supervisor's `report`, `exec`, `shell`,
and `serial` commands.

## Layout

```text
tests/functional/
├── framework/       QEMU, harness, pool, serial, socket, packet, and snapshot APIs
├── main/             primary functional test package and TestMain reference
├── testdata/         YAML and packet fixtures
├── Makefile          image, test, debug, and cleanup targets
└── README.md         this document
```

Related code references:

- `tests/functional/framework/harness.go` - `HarnessConfig`, setup, pool, and
  restore lifecycle.
- `tests/functional/framework/framework.go` - test scope, command, packet, and
  snapshot methods.
- `tests/functional/framework/pool.go` - pool sizing and template startup.
- `tests/functional/main/framework_test.go` - package-level TestMain example.
