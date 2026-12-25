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
- `l3b-options` boots L3B with a bound virtual service and verifies IPv4
  source-route, Record Route, and Timestamp option admission: admitted echo
  requests get an Echo Reply, while malformed and remaining-route vectors are
  dropped.
- `unrdup-a7` boots L3B and unrdup, binds an unrdup service to its adjacent
  L3B module, and verifies that a mismatched ICMP-error carrier drops and a
  matching carrier clones as IPv4-in-IPv4 to peer egress.
- `unrdup-a7-samepath` runs the A7 checks on the same unrdup -> L3B chain and
  adds a plain echo answered by L3B and a remaining-LSRR echo dropped at the
  first admission.
- `l3b-five-reals` starts live IPv4 and IPv6 HTTP VIPs backed by five reals and
  compares HASH, WRR and WLC scheduling on IPv6.
- `l3b-ha` tests manual BIRD withdrawal and recovery with continuous HTTP.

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

#### Live dashboard in YANET2 Web

After the scenario passes, start Vite from the repository root on the host
(with dependencies installed by `npm ci`). Use the session from the command above:

```bash
VITE_L3B_LAB=l3b-demo npm run dev -w web
```

Open http://127.0.0.1:3000/modules/l3b-live with the local gateway selected.
For a remote host, forward the port over SSH. The dev server calls `just lab exec`
against this checkout. Open only one dashboard and stop the terminal demo first.

Switch between HASH, WRR and WLC. Each has its own IPv6 VIP and state.
The page sends bursts of 40 new HTTP connections. Lines and charts show
observed responses over up to 20 bursts; forwarded packets are cumulative
dataplane counters. Changing a setting starts a new window. WLC uses active
sessions, so short requests may leave its selector weights unchanged.

Change a weight with Enter or blur. **Drain** disables a real for new flows.
**Fail probe** and **Restore** change one real at a time. Each check temporarily
blocks the listeners marked down on this VIP and then removes the rules.
**Recheck all** probes all five listeners without blocking any of them.
**Pause motion** stops animation only. Closing the page stops new bursts
but keeps the settings. Use **Reset VIP** on each changed VIP to restore
equal weights, enable all reals and refresh health.

#### Terminal walkthrough

For an interactive demo, run this in the guest shell (80×24 or larger):

```bash
python3 /tmp/yanet/l3b-demo/live.py
```

Press **2** to change IPv6 WRR weights from equal shares to 10:5:3:1:1.
Watch real-1 take about half the new connections. Press **3** to drain it
(CHECK UP, ADMIN OFF), then **4** to enable it but reject TCP connections
to its WRR listener (CHECK DOWN, ADMIN ON). **5** removes the isolation,
checks the listeners and enables real-1. **1** only equalizes weights;
**r** also restores real-1. Each phase counts fresh HTTP responses through
the VIP and checks the responder identity. Health comes from direct probes
at startup, isolation and recovery, not from operator quorum.

Press **q** to restore the previous weights and real-1 admin setting.
Use a dedicated session: the demo replaces the health stream and temporarily
adds an ip6tables rule inside the guest. If cleanup is interrupted, run
`just lab --session l3b-demo reset` on the host before rerunning the scenario.

For a one-command walkthrough of the live service, distribution bars, weight
tuning, a drain drill, and IPv4 hash vs IPv6 WRR comparison, run this in the
guest shell. Each run refreshes health on the original three VIPs, enables the five
reals and sets equal weights before tuning. Success requires all three
selectors to return to equal weights with every real live. You can repeat
the walkthrough without rebooting.

Run the short check first. Use the guest shell for the long run (10,000
fresh connections per phase, 40,000 total) to avoid the `exec` timeout:

```bash
ROUNDS=1000 bash /tmp/yanet/l3b-demo/show.sh
bash /tmp/yanet/l3b-demo/show.sh
```

The drain and recovery checks count HTTP responses, not forwarded packets.
Recovery requires a response from real-1 for runs of at least 20 connections
per phase (one weighted cycle). To test locally without a VM, run
`python3 -B lab/scenarios/l3b-five-reals/test_demo.py` on a host with Bash 4+ and jq.

Run the requests manually in the guest shell to inspect individual responses.
The response identifies the real and its local port. The original IPv4 VIP
still uses flow hashing.

```bash
curl --noproxy '*' -fsS --max-time 5 http://198.51.100.10:18080/
yanet-cli-l3b v2 vs status --name l3b-demo
yanet-cli-l3b v2 vs list-sessions --name l3b-demo
demo=/tmp/yanet/l3b-demo/demo.py
python3 "$demo" snapshot l3b-demo
python3 "$demo" disable l3b-demo 192.0.2.11
curl --noproxy '*' -fsS --max-time 5 http://198.51.100.10:18080/
python3 "$demo" enable l3b-demo 192.0.2.11
python3 "$demo" weights l3b-demo-v6-wrr \
    192.0.2.11=10 192.0.2.12=5 192.0.2.13=3 192.0.2.14=1 192.0.2.15=1
```

The helper reads the current accepted token and real incarnation before each
`v2 vs set-real-state` or `v2 vs set-real-weight`. The IPv6 VIPs use `hash`
(::10), `wrr` (::11) and `wlc` (::12).
V2 has no zero hash mask. All three IPv6 VIPs can reach multiple reals across fresh flows.

```bash
for vip in 2001:db8:10::10 2001:db8:10::11 2001:db8:10::12; do
    for request in {1..10}; do
        curl --noproxy '*' -gfsS --max-time 5 "http://[$vip]:18080/"
    done
done
```

Each `curl` opens a new connection. Compare the answering reals and their
forwarded packet counts before and after the requests:

```bash
for service in l3b-demo-v6-hash l3b-demo-v6-wrr l3b-demo-v6-wlc; do
    yanet-cli-l3b v2 vs status --name "$service"
    yanet-cli-l3b v2 vs list-sessions --name "$service"
    python3 /tmp/yanet/l3b-demo/demo.py snapshot "$service"
done
```

The guest boot filter creates a local checker certificate and fills in the
VM clock domain. The checker probes each HTTP listener once per VIP over the
real namespace and submits the results via the gateway's HTTPS API. Health
expires after one hour. Recheck a VIP with `python3 /tmp/yanet/l3b-demo/demo.py health l3b-demo`.

The host does not have a route to the VIPs. To run one request without an
interactive shell, use `just lab --session l3b-demo exec -- curl` with the
same arguments. The reals listen on `127.0.0.1`, `2001:db8:20::1`,
`2001:db8:20::2`, and `2001:db8:20::3` on ports `18081`–`18085` in the guest's `l3b-reals` namespace.
The three IPv6 VIPs use distinct listener addresses so a client can reuse
its source port. L3B sends IPv6
traffic inside IPv4 (protocol 41) to the same IPv4 real endpoints. Linux SIT
decapsulates it there, and guest-local DNAT maps each tunnel to its listener.
A request such as `ip netns exec l3b-reals curl http://127.0.0.1:18081/` checks
the listener directly and bypasses L3B. The guest needs IPIP and SIT support,
`iptables`, `ip6tables`, `ip`, `jq`, `curl`, `openssl`, `python3`, and `systemd-run`. If an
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

### Manual L3B routing drill

Run from the root of a full checkout: the guest reads `l3b-five-reals`
files from the mounted tree. In addition to the five-real prerequisites
above, the guest needs `bird`, `birdc` and Python 3.12+. Keep
`YANET_QEMU_IMAGE` set to the image prepared above, or leave it unset for
`tests/functional/yanet-test.qcow2`. Choose a fresh session name. Keep the
scenario name `l3b-ha` even if you change the session name.

```bash
export YANET_VM_READY_TIMEOUT=300s
session=l3b-ha
just lab --session "$session" scenario run l3b-ha &&
  just lab --session "$session" shell
```

Two guest BIRD instances exchange the three host prefixes over eBGP on a
control veth. The `client` namespace imports them with the YANET next hop
on `kni0`. There is no client default or static VIP route. The automated
scenario simulates listener faults, withdraws the IPv4 and IPv6 VIP routes,
then restores them. It writes `traffic.log` in the guest.

In the manual drill, **you** withdraw and announce the routes. Listener
faults do not change the administrative state, selector weights, or recorded
health results. Those results expire after one hour. This drill does not
test Monalive, operator reconciliation, quorum, lease expiry, or automatic
announcement.

Run one block at a time in the guest. Stop if a command fails.
Each log watch lasts at most 60 seconds. Press Ctrl+C once **all three
VIPs** meet the stated condition. The background monitor keeps sending
requests. If the watch times out, stop the drill and follow the recovery
instructions below.

**Observe listener faults.** Wait for each VIP's cumulative counts to show
`Connection refused`, `timed out`, and `HTTP-500`. The HTTP socket timeout
is one second. `./real.sh start N` clears the fault on real `N` and starts
any missing listeners.

```bash
cd /tmp/yanet/l3b-ha || exit 1
./show.sh >manual.log 2>&1 & dashboard=$!
./real.sh stop 1 &&
  ./real.sh delay 3 2000 &&
  ./real.sh error 4 500 &&
  timeout 60s tail -f manual.log
```

**Restore listeners and check the baseline.** `up` checks the BIRD peer
and client kernel routes (`dev kni0`, `proto bird`).
Each VIP must return a fresh HTTP 200 response with the expected body.

```bash
./real.sh restore-all && ./show.sh up
```

**Withdraw the routes.** `withdraw` uses local `birdc` queries to check that
the VIP protocols and both export views have no routes. A failed query or
nonzero count fails the command. Separately, `down` checks that the routes disappear and
requests fail with `Network is unreachable`. Before announcing again,
wait for the background monitor to log `peer=False kernel=-` for each VIP.

```bash
./export.sh withdraw && ./show.sh down && timeout 60s tail -f manual.log
```

**Announce the routes.** If either enable command fails, the script tries to
withdraw both protocols, checks local withdrawal and returns an error.
Resolve any withdrawal errors before retrying. On success, wait for an
`HTTP recovery observed` line for
each VIP. Recovery time starts when the monitor first detects a missing
kernel route. It ends at the first sample with a restored route and a new
successful HTTP response. This includes time spent waiting to announce.

```bash
./export.sh announce && ./show.sh up && timeout 60s tail -n +1 -f manual.log
```

**Recover after a timeout or interruption.** Check the monitor with
`kill -0 "$dashboard"` and inspect `manual.log`. The separate `show.sh up`
and `show.sh down` checks report `convergence failed` after about 45 seconds.
Inspect `ip -n client route` and `ip -n client -6 route`.
Run `./real.sh restore-all`. If health results expired, refresh them for
each VS with the demo helper above. Run `./export.sh announce && ./show.sh up`
to verify recovery. Save the log and stop any surviving monitor before
restarting at **Observe listener faults**.

Stop the monitor with `kill "$dashboard"`. Save any guest logs you need
before stopping the VM. Rerunning `bash smoke.sh` overwrites `traffic.log`.
Exit the guest shell. From the same host shell at the checkout root,
locate the original scenario report and stop the session:

```bash
root_hash=$(printf '%s' "$(pwd -P)" | sha256sum | cut -c1-12)
cat "/tmp/yanet2-lab-$(id -u)/$root_hash/$session/last-report.json"
just lab --session "$session" down
```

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
