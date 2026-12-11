# YANET2 Lab

The lab turns the functional-test QEMU harness into a reusable local
YANET2 environment. A supervisor keeps one VM alive across commands, while
snapshot reset makes experiments repeatable.

## Quick start

```bash
make -C tests/functional prepare-vm
just lab doctor
just lab up
just lab status
just lab scenario list
just lab scenario run forward-route
just lab report
just lab down
```

`just lab` without a subcommand prints quick-start help and does not start a
VM. Build Linux x86_64 guest artifacts first with `make all` in a Linux build
environment; native macOS Mach-O binaries cannot run in the Linux guest. The
functional-test image must exist before `doctor` or `up`; create it with
`make -C tests/functional prepare-vm`. The lab also needs operator binaries
produced by the Meson build.

The first `up` can take several minutes because the functional harness may need
to prepare its booted template, baseline snapshot, and pinned
`yanet-bird2 2.15.1.1785924912.af804ec4-1` package. Later starts and `reset`
reuse the snapshot. Set `YANET_QEMU_IMAGE` to use a non-default image. Set
`YANET_VM_CPUS` and `YANET_VM_MEMORY` (megabytes, optionally with an `M` or
`G` suffix, e.g. `2048` or `16G`) to size the VM; a non-default size caches its
own booted and baseline templates, so the first `up` with a new size pays the
full preparation cost again. The size applies only when `up` starts a new
session: `up` reuses a running healthy session as is, so run `down` before
resizing. If an existing session is unhealthy, `up` returns its status instead
of replacing its supervisor; inspect it with `status`, `report`, or `down`.

## Commands

- `doctor` checks Go, Just, QEMU tooling (`qemu-system-x86_64`, `qemu-img`), SSH
  tooling (`ssh`, `ssh-keygen`), the disk image, required host artifacts, and
  optional Linux KVM.
- `up [SESSION]` starts or reuses a named session; `--session NAME` selects
  another one. The positional form is useful in scripts that use one session
  per experiment.
- `status [SESSION]` runs the pinned Operator Profile check read-only and prints the
  overall `READY` or `NOT_READY` verdict plus any failing scope. `--json` lists
  every scope with its `state`, plus `reason` on failing scopes. A Supervisor
  whose protocol version differs from the CLI's is reported as a `protocol
  mismatch` with a non-zero exit while leaving the VM untouched.
- `exec -- COMMAND ARG...` executes one command without shell interpolation.
- `shell` opens an SSH-backed interactive Bash session in the guest.
- `serial` attaches directly to the guest's ttyS0 Bash console. Press `Ctrl-]`
  to detach without stopping the VM.
- `reset` restores the known-good operator baseline QEMU snapshot.
- `report` records process and `kni0` state in the session directory.
- `down` stops the VM and supervisor and returns once the supervisor has
  exited, so a following `up` can start at once. It fails if the shutdown
  fails or the supervisor has not exited within two minutes; a `down` issued
  while `up` is still starting the lab can outlast that wait, and the
  supervisor then exits once startup has finished.
- `scenario list|run` discovers and runs the built-in guided scenarios.
- `manifest validate|run` checks or executes a custom manifest.

Add the global `--json` and `--session NAME` flags to commands intended for
scripts or separate experiments. In JSON mode, any failure writes exactly one
JSON value to stdout, leaves stderr empty, and exits non-zero. Exit status is
also non-zero when an environment check, manifest validation, command, or
packet probe fails.

## Manifests

Manifests are YAML documents governed by
[`lab/yanet2-lab.schema.json`](../lab/yanet2-lab.schema.json). Editors can load
the schema through the manifest's `$schema` field. Validation is deliberately
strict: unknown properties are rejected at every level, command arguments are
arrays, names must be unique, referenced files must exist, and paths cannot
escape the manifest directory.

```yaml
$schema: ../../yanet2-lab.schema.json
version: 1
name: example
steps:
  - name: inspect
    argv: [/tmp/yanet/cli/yanet-cli-inspect]
    timeout: 10s
probes:
  - name: packet
    ingress: 0
    egress: 0
    timeout: 1s
    send: {pcap: input.pcap}
    expect: {pcap: expected.pcap}
```

The first version intentionally exposes only the two QEMU packet ports used by
the functional framework, numbered `0` and `1`. Each probe currently accepts
one packet in its input PCAP and either one expected packet (compared after
stripping Ethernet padding) or `expect: {drop: true}`. On mismatch, the
report includes both packets as hex.

`files` can copy local fixtures into the guest before steps run. Its
`destination` is a guest path; `source` is relative to the manifest. Commands
are transported as `argv`, quoted by the runner, and never evaluated by the
host shell. Fixture files are limited to 64 KiB and packet captures must use
the Ethernet link type.

`boot` starts YANET with custom dataplane and controlplane YAML instead of the
baseline. It restores the pre-YANET snapshot, so the operator baseline
(route/forward/decap/pipeline, BIRD, `fn:lab`) is not available in boot
manifests. Common baseline configuration (kni0 interface, forwarding rules,
route FIB) is still applied after the custom boot.

## Built-in scenarios

- `forward-route` validates the baseline forward/route pipeline with a UDP
  packet and an exact PCAP expectation.
- `decap` configures an unmanaged decapsulation module and verifies an exact
  IPv4-in-IPv4 transformation.
- `nat64` configures an unmanaged prefix and mapping and verifies an exact
  IPv4-to-IPv6 transformation.
- `l3b-five-reals` starts live IPv4 and IPv6 HTTP VIPs backed by five reals and
  compares hash and link-counter scheduling on IPv6.

Run `reset` between unrelated experiments. Scenario execution is fail-fast and
writes its latest structured report to the session runtime directory under the
system temporary directory.

### Try the L3B VIP

Start a new session or stop a session that was started by an older build before
running this scenario.

```bash
just lab --session l3b-demo scenario run l3b-five-reals
just lab --session l3b-demo shell
```

Run the requests in the guest shell. The response identifies the real and its
local port. The original IPv4 VIP still uses masked flow hashing.

```bash
curl --noproxy '*' -fsS --max-time 5 http://198.51.100.10:18080/
yanet-cli-l3b show-service --name l3b-demo
yanet-cli-l3b list-sessions --name l3b-demo
yanet-cli-counters --kind object real/{0..4}

# Disable real-1 for new connections, then re-enable it.
yanet-cli-l3b update-real-server-state --name l3b-demo --index 0
curl --noproxy '*' -fsS --max-time 5 http://198.51.100.10:18080/
yanet-cli-l3b update-real-server-state --name l3b-demo --index 0 --enabled
```

The IPv6 VIPs use the same five reals and a zero hash mask. The hash VIP selects
slot zero for every new connection. The counter VIP uses the module link's
per-worker packet counter to select a slot. The zero hash mask means a fallback
to hashing would also select slot zero, so it cannot produce the spread checked
by the scenario.

```bash
for vip in 2001:db8:10::10 2001:db8:10::11; do
    for request in {1..10}; do
        curl --noproxy '*' -gfsS --max-time 5 "http://[$vip]:18080/"
    done
done
```

Each `curl` starts a fresh connection. Expect one real for `2001:db8:10::10`
and more than one for `2001:db8:10::11`. This is not strict HTTP round-robin:
packets advance the counter, including packets from TCP connections already
pinned to a real. There is no guarantee of a particular order or even spread.

To inspect both v1 services from the guest, run the following before and after
more requests. In the counter output, `object_name` identifies the service.
The first value per instance in `incoming` and `real/N` counts packets (the
second counts bytes). Link `packets` counts the packets dispatched to that
service by the L3B module.

```bash
for service in l3b-demo-v6-hash l3b-demo-v6-counter; do
    yanet-cli-l3b show-service --name "$service" --format json
    yanet-cli-l3b list-sessions --name "$service"
done
yanet-cli-counters --kind object incoming real/{0..4}
yanet-cli-counters --kind module_object_link --module-type l3b --module-name l3b-demo packets
```

The custom boot uses the default L3B v1 control plane. It does not activate
`publisher_v2` or register the L3B v2 RPC service, so this demo does not test
v2 WRR or WLC.

The host does not have a route to the VIPs. To run one request without an
interactive shell, use `just lab --session l3b-demo exec -- curl` with the
same arguments. The reals listen on `127.0.0.1`, `2001:db8:20::1`, and
`2001:db8:20::2` on ports `18081`–`18085` in the guest's `l3b-reals` namespace.
The two IPv6 VIPs use distinct listener addresses so a client can reuse
its source port. L3B sends IPv6
traffic inside IPv4 (protocol 41) to the same IPv4 real endpoints. Linux SIT
decapsulates it there, and guest-local DNAT maps each tunnel to its listener.
A request such as `ip netns exec l3b-reals curl http://127.0.0.1:18081/` checks
the listener directly and bypasses L3B. The guest needs IPIP and SIT support,
`iptables`, `ip6tables`, `ip`, `jq`, `curl`, `python3`, and `systemd-run`. If an
older image lacks `iptables` or `ip6tables`, prepare an image at a new path so
the lab does not reuse an old boot snapshot:

```bash
env -u YANET_QEMU_IMAGE make -C tests/functional QEMU_IMAGE=yanet-l3b.qcow2 prepare-vm
export YANET_QEMU_IMAGE="$PWD/tests/functional/yanet-l3b.qcow2"
```

The scenario boots a custom dataplane, so `status` still checks for the
operator profile and does not report `READY`. The scenario's own checks
report readiness. Use `just lab --session l3b-demo report` to locate the
runtime reports. Exit the guest shell, then use
`just lab --session l3b-demo reset` to restore the baseline and remove the
demo or `just lab --session l3b-demo down` to stop the VM. Reset before
rerunning the scenario in the same session.

## Operator baseline

The saved lab baseline runs the route, forward, decap, and pipeline operators,
BIRD, and the BIRD adapter. It includes permanent IPv4 and IPv6 neighbours,
default routes, and BIRD routes for `198.51.100.0/24` and
`2001:db8:100::/48`. `status` requires the dataplane and control plane, every
operator process, every readiness service, the active `route0` adapter
session, and both imported routes, and reports each scope's `state`, plus
`reason` on failing scopes, in `--json` output.

BIRD comes from the pinned
[`v2.15.1-yanet.1`](https://github.com/yanet-platform/bird/releases/tag/v2.15.1-yanet.1)
release asset. It is built from `af804ec4`, which exports the interface index
the current BIRD adapter requires.

The operators reconcile `fn:route`, `fn:forward`, `fn:decap`, and the `test`
pipeline. Use `fn:lab` for manual modules that should participate in that
pipeline without being overwritten by reconciliation. The built-in decap and
NAT64 scenarios follow this rule and use separate `decap_lab` and `nat64_lab`
module names.

## Guest shells

Both `just lab shell` and `just lab serial` start Bash with
`/tmp/yanet/cli` on `PATH`. They enable each YANET CLI's dynamic Bash
completion and show the guest paths for CLI binaries, configuration, logs, and
build artifacts. `shell` is the normal choice because it has a native SSH TTY;
use `serial` to inspect the QEMU console directly. While any supervisor
operation is active, other VM commands report `lab is busy` and exit non-zero
without queueing. Detaching `serial` with `Ctrl-]` leaves the VM running and
waits for a fresh shell prompt before the next framed command is accepted.
`down` closes the serial attachment and waits for the active operation to
finish before it shuts the VM down; `reset` restores the guest snapshot and
reapplies this shell setup.

## Troubleshooting

Run `just lab doctor` first. If `up` fails, its error points to
`supervisor.log`, which contains the functional harness and QEMU startup logs.
Use `just lab report`, `just lab status`, and guest commands such as
`just lab exec -- ps aux` before resetting the VM. Every runtime directory is
owned by the current user with mode `0700`; keys, sockets, locks, and reports
reject unsafe file types or permissions. Reports do not copy the host
environment or other secret sources.

Development ideas and delivered milestones live in
[`lab/ROADMAP.md`](../lab/ROADMAP.md).
