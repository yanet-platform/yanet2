# l3b in YANET2: operator overview

This describes the [v2 Gateway API](../modules/l3b/controlplane/l3bfb/v2/l3b_v2.fbs)
and its node-local client. The operator and checker are deployed separately
from the public control plane. Update them together: the old health stream
and standalone weight RPC are no longer available.

## Upgrading to module ABI 83

Rebuild the dataplane, plugins, native shared-memory views and standalone
CGO clients together. Stop all attached processes before replacing the old
shared memory, then restart them with matching builds. Load the
`l3b_ownership` object type alongside the VS and session table types.
Bound unrdup checks ownership independently of pipeline order. The pipeline
still controls delivery to L3B and any intervening ACL.

## Configuration objects

A virtual service(VS) has a VIP,protocol/port selector and real servers with
weights and administrative state. A Service groups VSes.
Each VS has exactly one Service for its incarnation; moving requires
delete/recreate and does not migrate sessions. Absent VS port means every port
of the selected protocols; explicit0 means only port0.

ModuleConfig confirms a revision of each bound Service and retains the exact VS set. Deletion is not cascading:
Service deletion rejects while it has live VSes or module references; referenced VS/ModuleConfig
objects cannot be deleted. A ModuleConfig's own outgoing VS links do not block
its deletion: those links disappear,not the VSes. Accepted deletion removes the
object from accepted configuration. Physical release can await old readers.
If authority confirms the name is absent, a fresh O17 lookup returns `NotFound`. O17 does not
report reclamation of the deleted ModuleConfig.

VS,real and ModuleConfig optional operator metadata participates in configuration
equality but not selection. Resize and traffic preserve it;
delete/recreate does not promise inheritance. Names and references use
ASCII letters, digits, `_`, `.` and `-`. ModuleConfig names and references
must be 1–79 bytes long. Service and VirtualService names and references
must be 1–255 bytes long. Names are exact identifiers, not DNS lookups:
case and trailing dots distinguish names.

## Component ownership

One L3B operator reconciles the topology of one instance through its Gateway.
The topology snapshot names each Service, its policy reference, VSes, reals
and checks. The ACL operator reads an independent rules snapshot and matches
policies to published Services by reference.

| Owner | Responsibility |
| --- | --- |
| Topology writer | Create and retire objects, bind Service references, assign checks and configure session capacity. |
| ACL operator | Apply each Service policy and verify worker adoption. |
| Checker | Report ordered probe results and sampled weights to the operator. |
| Operator | Compute Monalive quorum, send real state to the Gateway and announce eligible groups to BIRD. |
| L3B CP | Validate mutations, publish accepted state and adjust WLC selection. |
| Workers | Enforce ACL, administrative permission and deadlines and maintain sessions. |

A Service reference defaults to `slb/<service name>`. A missing policy
in a complete rules snapshot installs protective deny. Invalid or incomplete
input does not replace the previous policy. A policy write uses the Service
incarnation, Service token and policy token. The revision identifies input.
A fresh conditional write can replace translated rules at the same revision.
`ListServices` lists published Services even while workers are catching up.
Confirm each policy's revision, digest
and publication against the worker cohort with `BatchGetServicePolicies`.
A receipt alone does not establish adoption. Policy diagnostics do not
change a Monalive vote.

### Recovering a node after shared control-plane failure

Treat loss, hang or restart of the shared director as a node failure. A new
director can report ready while route, ACL and L3B disagree. Do not let it
write to the surviving dataplane or renew announcement permissions. The
deployment must detect even a restart between probes and keep this block
outside the failed process. This is an operating requirement, not an
automatic action provided by the L3B operator.

1. Block reannouncement and withdraw all node prefixes independently of the
   director. Check BIRD removal and withdrawal on every affected export.
   If the outcome is unknown, escalate and keep the block in place. Do not
   assume traffic has stopped.
2. Once drained, stop both the director and dataplane and close all mappings.
   Prevent automatic restarts until both have stopped. Starting a dataplane
   truncates its storage before taking the liveness lock.
   Pod recreation alone does not prove fresh storage.
3. Supply fresh dataplane storage. Start the dataplane and director,
   then submit the complete desired snapshot for the new operator epoch.
4. Verify routes, pipelines, Service policy adoption, L3B worker publication
   and probe results before lifting the external block. Local sessions do
   not transfer across the restart.

## Applying a change

Create the Service before its VSes. For each new object, acquire a permit
with `PrepareCreate`. Supply the exact parent incarnation and one 32-byte
assignment ID per managed real. The CLI represents IDs as base64. Initial
administrative permission is separate from the operational decision.

List VSes with the parent filter, follow every cursor and retain the
membership revision. Each member carries its own name, incarnation, token
and retiring flag. Bind the complete membership to the module. Use
`UpdateRealServerState` for administrative changes only.

When a probe changes, replace the assignment ID. Read the actual token
returned for each new assignment. Even a return to a previous ID gets a
new token. To recover after a lost reply, read `ListRealServerStates`
and reconcile against the current assignment and sequence. A configuration
edit can invalidate a cursor; operational updates do not freeze the live
values between pages. Use the server's default page size and continue to
`end.complete`.

## Packet path

```mermaid
flowchart TB
    P["TCP/UDP to VIP"] --> A["External common ACL"]
    A --> M["Optional set_mss: TCP/IPv6 only"]
    M --> V["VS classification: IP, protocol, port"]
    V --> ACL{"Current parent policy permits this packet?"}
    ACL -->|"no or unavailable"| Drop["Drop before session access"]
    ACL -->|"yes"| B{"Branch"}
    B -->|"initial SYN"| N["New selection without lookup; write required"]
    B -->|"UDP OPS"| O["New selection without sessions"]
    B -->|"other"| L["Stateful lookup or selection"]
    N --> H
    O --> H
    L --> H{"Health deadline current?"}
    H -->|"no"| D["Authorized reschedule and recheck, or drop"]
    H -->|"yes"| E["IPIP / GRE encapsulation"]
    E --> R["Real server"]
```

A VIP in the module exclusion list is blocked independently of route
announcements. Check the installed module and worker adoption separately
from BIRD. An announcement does not establish permission to forward.

l3b itself answers Echo for a configured, non-excluded VIP if a linked VS has at least one configured
real,even disabled/unhealthy/zero-weight. All-empty or unclaimed VIP gets no reply.
Echo is not health. Echo and supported ICMP errors use an existing-session
delivery path without new real selection. External
ACL may filter first. A matched empty VS drops at selection,not lookup of another VS.

Forwarding uses IPIP(default if absent) or GRE; invalid/unknown mode and NAT reject.
IPVS additionally supports NAT/direct routing; YANET1's other NAT modules are not
balancer modes. Inner DSCP/ECN is copied outward; optional later dscp marking has
separate scope/configuration. A separate `set_mss <conf>` before l3b works only on
TCP/IPv6 SYN without RST,including SYN+ACK: reduce existing MSS to configurable
uint16 limit(default1220),never increase/insert. Explicit0 remains0. No packet
growth; adjust TCP checksum. IPv4/UDP are unchanged. Valid MD5/AO bypasses this
modification; malformed applicable options drop before l3b. Legacy mss_fix/fix_mss
reject; this is a broken-PMTUD workaround,not a universal MTU guarantee.

## Capacity and selection

HASH/WRR reserve100*N slots per VS,including disabled,unhealthy and zero-weight
bindings. Configured weights of all administratively enabled reals must fit,
independent of health. Shared pools limit aggregate reserves,not extra VS capacity.
WLC reserves1600*N. Physical memory includes retained generations separately.
Overflow rejects the whole mutation,without truncation/partial fill; weights are
0..16777215. The same address in two VSes consumes two bindings.

The operator supplies the initial session capacity and ceiling for each VS.
The operator defaults are equal. To allow growth, set a power-of-two ceiling
from 16 to 2³⁰ above the rounded initial size.
Public L3B CP checks once a second and requests local O14 at 75% or
more physical front occupancy, including expired slots awaiting reuse.
This proposed trigger does not guarantee room for every new flow.
CP doubles only if the ceiling, the layer overflow-bucket limit and memory
for both tables and metadata allow it. For WLC the sample key array must
fit both layers. Retirement or a retained second layer blocks growth.
CP rechecks after
contention, conflict or refusal. Growth advances the VS token; reconcile
against fresh readback before retrying a replacement. Replacement preserves
capacity and cannot lower the ceiling below it.

Schedulers are interleaved WRR,HASH and adaptive WLC. Historical YANET1 PURR maps
to changed-order WRR; historical contiguous-run WRR maps to HASH. With fixed
eligible weights WRR matches IPVS's GCD-threshold order,not a promised traffic
share. WLC periodically adapts a hash selector from complete logical-session
counts; IPVS WLC's per-new-connection weighted overhead is different. WLC power
above100 rejects; requested0 is retained with effective10.
If eligibility expires and a probe restores it, WLC uses fallback weights of `min(configured, 100)` for eligible reals until successful activation or confirmation of a new complete sample. A failed sample blocks WLC and serving readiness while a worker still owns its slot.
Weight0 excludes new selection but preserves eligible enabled/healthy pins
outside explicit bypass. Scheduler changes preserve sessions,weights and WRR
cursors; survivor weights/admin state survive full replacement. Operational updates set the working weight. Re-added reals have new
incarnations and cannot inherit old pins.

## Sessions and existing traffic

A session is an affinity pin,not TCP state. RST does not immediately delete it;
IPVS state/direction-specific behavior is not copied. Classes are syn,established,
time_wait,udp,other. `tcp` is fallback,not a class. For each of the three TCP
classes, each VS independently resolves
per-VS class → per-VS tcp → global class → global tcp →60000ms. Global fields are
in l3b.policy.session_timeouts. Absent/null inherits; explicit0 stops. Classes do
not inherit each other. Global tcp=60000,tcp_syn=5000 plus VS tcp=10000 yields
10000 ms for all three TCP classes. VS tcp_syn=0 changes only syn. UDP and
other independently default to 60000 ms.
Resolve at create/full replacement; global changes alone rewrite neither accepted
VS nor old deadlines. Front/back share one VS policy.

On permitted writes set deadline=now+timeout. Any SYN chooses syn; otherwise
FIN/RST chooses time_wait; otherwise established. ACK with60000ms refreshes from
now by60seconds. FIN followed by ACK can choose different classes: no endpoint
state is remembered. A received SYN+ACK is syn,not handshake proof. Echo,queries
and ordinary UDP OPS never refresh; delivered ICMP error uses other except quoted
UDP under OPS.

Initial `SYN && !ACK && !RST`,including repeats,selects anew without affinity
lookup and atomically writes the selected pin after preparation. WRR/WLC may
choose another real; concurrent pins do not turn it into an affinity hit.
SYN+ACK/SYN+RST retain lookup. Portless connections of one client/VIP share a key:
a second connection's SYN may replace the first connection's pin and redirect
later packets; per-connection affinity is not promised.

Every ordinary UDP OPS packet selects without lookup,pin use,insert,refresh,
rebind or migration under all schedulers. It adds no new session contribution to
WLC. Switching does not clear old records; a live authoritative old pin may work
again after exit. Mixed-VS TCP stays stateful. IPVS OPS may allocate a one-packet
connection object. Saved pin A can deliver ICMP for an OPS packet actually sent
to B; OPS retains no choice history and guarantees no correct reverse affinity.

There is no manual session-delete command. ListSessions is read-only and shows
saved real; ownership query separately reports owned/not-owned/indeterminate,
not real identity. Required insertion failure counted-drops,not historical
forward-anyway behavior. Stateless retry can select differently and break TCP;
SYN retransmission selects anew and retries the required write. Changing this
failure rule requires an explicit contract decision. UDP OPS does not write.

## Health and announcement

The operator sends `BatchUpdateRealServerState` groups by VS. Each target
identifies a real incarnation and assignment, supplies the expected token
and a strictly increasing sequence, and sets all three operational values:
enabled, weight and absolute Linux CLOCK_BOOTTIME deadline in milliseconds.
A disabled target has a zero deadline. Weight zero prevents new selections.
It can preserve existing pins for an enabled, unexpired real.

Inspect every group and target result. A successful target returns its new
token. A token conflict returns the current state. Invalid targets can fail
alongside successful ones; a failed publication does not commit its group.
Renewals leave the topology token unchanged.

For announcements, process each checker event in order. An UP real adds
its working weight to W; DOWN contributes zero, including inhibited DOWN.
Raise the VS at W >= Q + H. Otherwise withdraw at W = 0 or W < Q - H.
Inside the band keep the previous decision. The upper test runs first,
including at Q = H = 0. A group needs at least one participating VS and
every participating VS must pass.

A transport reconnect or an expired dataplane deadline does not supply a
new Monalive event. Workers can therefore stop admitting traffic while
the route remains announced. Inspect the last probe, worker deadline,
policy adoption and BIRD route independently.

## UNRDUP

The CP owns per-VIP fanout credit. A direct update carries the current
balance up to the new burst. A removed VIP earns credit at its old rate
until it reaches its old burst. Only partially filled budgets need history.
A VIP that was full at removal or refilled while absent gets the entire
new burst on return. Restarting the CP clears this history. The client
supplies neither a retirement list nor a budget ID.

## Further reading

See the [packet contract](l3b-packet-contract.md) for packet processing and
the [v2 schema](../modules/l3b/controlplane/l3bfb/v2/l3b_v2.fbs) for current
RPCs. Earlier [design](l3b-contract.md), [observation](l3b-observations-contract.md)
and [MVP](l3b-mvp-spec.md) documents describe the previous integration.
