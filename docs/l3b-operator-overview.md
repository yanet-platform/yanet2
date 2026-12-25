# l3b in YANET2: operator overview

This is target behavior, not completed implementation or conformance evidence.
Comparisons refer to Linux v6.12 IPVS and the pinned historical YANET1 revision
in the [MVP specification](l3b-mvp-spec.md), not universal compatibility with
current YANET1. The contracts below own the full rules.

## Upgrading to module ABI 80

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

The diagram shows the target integration. The current operator sends commands
to a Unix stream socket. This is not the BIRD `protocol monalive` interface:
that design uses periodic state requests and confirmations over Unix datagrams,
with withdrawal on missing confirmation rather than on stream closure.

```mermaid
flowchart LR
    M["Management system"] --> A["l3b adapter"]
    A -->|"atomic single-writer publication"| D[("Local desired snapshot")]
    D -->|"Service / VS / reals"| O["l3b operator"]
    D -->|"Service / policy reference"| ACL["ACL operator"]
    R["ACL adapter"] -->|"revision / rules"| ACL
    ACL -->|"ApplyServicePolicy"| G
    O -->|"check membership"| H["Monalive"]
    H -->|"results, failure history, freshness"| O
    O -->|"Service / VS / reals / ModuleConfig / health / resize"| G["Gateway"]
    G -->|"readback / publication confirmation"| O
    G --> C["l3b control plane"]
    C -->|"configuration and effective state"| S[("Shared memory")]
    P["Dataplane"] -->|"read configuration; read/write sessions"| S
    N["yanet-announcer"] -->|"poll Ready"| O
    O -->|"readiness"| N
    N -->|"VIP confirmations: protocol monalive"| B["BIRD / BGP"]
    B -->|"periodic state request"| N
    CL["Client"] -.->|"packet"| P
    P -.->|"IPIP / GRE"| RS["Real server"]
```

| Component | Responsibility |
| --- | --- |
| Management system | External desired Service/VS/real configuration |
| l3b adapter | Sole writer of complete,durable,versioned local desired snapshots for the l3b operator |
| Monalive | Checks reals,keeps failure history,sends results/freshness; operator controls check membership. No authoritative Q/H decision or direct Gateway/shared-memory access |
| ACL operator | Applies policy to an exact Service incarnation and publishes the confirmed result. |
| l3b operator | Owns Service create, reference update, delete,VS/reals/ModuleConfig,health integration,autogrow,Q/H,hysteresis,contributing ports/VS and final readiness. Confirms CP publication |
| Gateway | API entry and platform authorization,not health owner |
| l3b CP | Validates configuration/freshness,combines admin AND health; sole configuration/effective-state publisher |
| Dataplane | Processes packets and session writes; workers check health expiry before forwarding |
| yanet-announcer | Polls operator Ready,applies its routing policy/hysteresis and confirms VIPs to BIRD; BIRD independently expires unconfirmed routes. Existing no-op/include behavior is not proof of this not-yet-delivered integration |

Adapter and operator are node-local. The operator reads durable publications.
The adapter publishes one complete, versioned inventory to both operators.
For example, the following snapshot requests an empty parent:

```yaml
version: 1
parents: [{name: web, policy_ref: {source: local, key: ingress}}]
services: []
```

Before migrating, check each module's `binding_order` against the VS-to-parent
mapping. Each parent must occupy one contiguous run, with its VS names in
ASCII lexical order. For example, if `web` owns `http` and `https` and `dns`
owns `udp`, this order is representable:

```yaml
binding_order: {edge: [http, https, udp]}
```

Walk the existing order once. Reject a missing or duplicate VS, a parent
that reappears after its run ends, or a name that sorts before its previous
sibling. Compare the result with the full module inventory before rollout.
Resolve any mismatch explicitly: changing the order can change precedence.

Configure `yanet-acl-operator` with the same `services` path, its own Gateway
identity, `interval`, `timeout` and a `rules` path. The ACL adapter replaces
that file atomically with a complete PolicySnapshot in ProtoJSON:

```json
{"complete":true,"policies":[{"policyRef":{"source":"local","key":"ingress"},"revision":"42","denyAll":true}]}
```

The ACL operator reconciles through Gateway and atomically records results
next to the snapshot in `<services>.acl`. A lost reply requires readback.
The evidence file has its own 4 MiB limit. A valid 4 MiB inventory can
exceed it after JSON escaping of keys and revisions and base64 encoding
of binary identities, tokens and publications. Size the complete encoded
results, including all parents. On overflow the ACL operator reports
`ACL evidence exceeds snapshot budget; confirmation revoked` and persists
an empty result map. All VIPs using this snapshot lose confirmation:
no announcements or renewals until the evidence fits and is confirmed
again. Reduce the inventory or shorten keys and revisions, republish the
affected inputs and check that reconciliation restores the results.

Before issuing or renewing a route, compare generation and digest, Service
incarnation, reference, required revision, both tokens, publication and
adoption on every relevant worker, including idle workers. Also check
module adoption, serving and quorum. A pending result for the new generation
blocks announcements and renewals. It does not extend an existing lease.
Protective denial and emergency withdrawal do not wait for worker adoption.

An unreadable or invalid rules file is not a removal. Retain the last
confirmed policy without a time limit while the other checks still pass.
A complete snapshot missing a required entry installs protective denial
and withdraws the affected route. Intentional denial is a valid policy;
it satisfies only the policy check.

Operators and Monalive do not write shared memory. External common ACL precedes
l3b. Ready polling is an existing announcer pattern.

l3b operator manages Monalive configuration,not only membership. Reconcile check
settings and membership while preserving applicable checks for surviving reals.
Monalive restart starts health-disabled until fresh trusted results are accepted.
Checker-configuration provenance and CP ownership of expiry/effective publication
remain unchanged. This selects no new configuration transport or message schema.

Monalive runs the probes locally on the dataplane host. The director's
health assignment lists the checker IDs and evidence requirements once per VS.
Set `principal` to the checker's authenticated Gateway username (printable
ASCII, excluding `anonymous`). Only that identity may open a stream, submit observations, send
heartbeats or read outcomes. Run the dataplane, director, Monalive, operator
and announcer on the same host, boot and Linux time namespace. Health deadlines
and unrdup budgets use absolute CLOCK_BOOTTIME values. Deployment must enforce
this: the director does not compare the processes' time namespaces.

During one control plane run, unrdup remembers up to 131072 retired service
IDs across all configuration names. Deleting a configuration does not restore
its budget.
An update or deletion that exceeds this limit fails with `ResourceExhausted`
and leaves the current configuration in place. A control plane restart or a
cold start clears the retired ID history. On warm attach, active services
retain their budgets in shared memory.

If `GetHealthOutcome` cannot recover a lost acknowledgement because the result
has expired, the checker must open a new stream and submit a complete view.
The lookup itself leaves the stream unchanged. Replaying an evicted sequence
blocks further updates on that stream.
The director takes real addresses and ports from the current VS membership.
Adding or removing a real requires no director restart.

After a membership change, the checker must read the new `health_activation_id`,
open a stream and submit fresh results for every real/checker pair, including
administratively disabled reals. Until then the whole VS is health-disabled.
An empty VS has no activation. If a checker supplies quorum weights, configure
that source for every real in the VS.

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
   assume traffic has stopped. Use the same drain before a planned upgrade.
2. Once drained, stop both the director and dataplane and close all mappings.
   Prevent automatic restarts until both have stopped. Starting a dataplane
   truncates its storage before taking the liveness lock. Upgrade or roll back
   both binaries together. Pod recreation alone does not prove fresh storage.
3. Supply fresh dataplane storage and a new, empty runtime directory for
   the operator and snapshot publisher. Start the dataplane and director.
   Publish the current complete snapshot from its authoritative source with
   previous version zero. The publisher creates the lock on first publication;
   do not copy a bare services file into the directory. Start the operator as
   a first owner. Carry over no checkpoint, identities, versions, pending
   operations or withdrawal history.
4. Before permitting announcements, verify the new instance, routes,
   pipelines, per-service ACL adoption, L3B configuration, worker application
   and fresh health with quorum. Keep the node blocked if any evidence is missing.
   Local sessions do not transfer across the restart.

If only the L3B operator restarts, reuse the same runtime directory, including
locks, checkpoint, snapshot, pending operations and withdrawal history. Advance
the operator owner. BIRD can outlive the operator. Confirm withdrawal of the
current VIP set before readmission. If BIRD already has no announcements,
confirm absence. Retry removal of retired VIPs independently: they cannot
be announced and do not block the current set.
Unexpected absence or replacement of a managed object blocks reconciliation.
Never infer a reset from missing objects or remove live files.

If a snapshot write stops after the adapter records the selected header digest,
retry the exact same snapshot. A truncated or mismatched digest cannot prove
which snapshot was selected. Stop publication and preserve the runtime files
for recovery. If their integrity cannot be established, drain the node and
follow the full restart procedure above.

### Desired snapshot delivery

Desired snapshots contain the full managed inventory.
Перед созданием оператор сохраняет вид, имя и идентификатор `planned_incarnation` в `CreatePending`. Если запись не удалась, оператор не отправляет запрос. Оператор проверяет исход через O01 до согласования нового состава, даже если имя исчезло из снимка. Оператор сохраняет владение только при точном совпадении идентификаторов. Оператор удаляет намерение той же записью. При смене имени оператор сначала снимает привязки и удаляет выбывшую собственную VS. Новая VS получает отдельную таблицу сеансов.

The operator rereads snapshots on start and reconciles accepted CP state.
GetService/ListServices are not desired inventory. Atomic snapshot publication
does not imply simultaneous application. A read failure is not empty inventory
or deletion. At startup, absent usable retained state or an eligible source, wait.

For removal, the L3B operator retires the VSes, confirms their removal from
each affected module and waits for worker adoption. It then deletes the
retired VSes and the empty, unbound Service. CP's live-member guard does not solve
stale reconcile versus new intent returning a Service.

Use the deployment’s designated primary source. Allow a configured fallback
only at boot, with no usable retained state and no prior primary acceptance.
Accept only provably complete inventory for the managed scope. An authoritative
empty snapshot can remove objects. Missing, partial or unverified inputs retain
the last valid configuration. Repeated matching reads do not prove coherence
without a source guarantee. A boot fallback does not resume after the primary
source has been accepted, including after restart. Do not merge sources.

Recover by reconciling current intent and accepted CP state.
The two consumers share a versioned snapshot and its publication lock.
Neither treats the age of a confirmed snapshot as a reason for deletion.

## Applying a change

Mutations use expected configuration tokens. Full replacement and separate
admin/weight operations do not merge concurrent changes; stale tokens yield
Aborted. Unavailable or lost reply means uncertain outcome,not rejection or
permission to retry blindly. Reconcile it. Each operation accepts as a whole;
preaccept failure leaves the candidate nonauthoritative. Acceptance,publication
and serving readiness are distinct. Worker visibility may lag; no global
simultaneous-application barrier is promised. Installed CLI migration is versioned
and rejects unsupported legacy input instead of silently preserving old behavior.

ModuleConfig adoption status is ADOPTED(all relevant workers),PENDING,
UNAVAILABLE or NOT_APPLICABLE(no active participants). Idle relevant workers
count. ADOPTED neither guarantees ongoing serving readiness nor certifies every
linked VS's latest state. Counter/health observations retain identities,provenance
and expiry; unavailable is not zero or healthy. The counter catalogue is a
contract,not implementation evidence.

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

When a valid full `services.yaml` snapshot confirms that it excludes a VIP,
block traffic processing for that VIP and withdraw its route, even if its VS
still exists. This includes ordinary forwarding, Echo replies and delivery or
peer fanout of ICMP errors for that VIP. Do not block other VIPs of the same Service. Read or validation
failure does not change prior decisions. CP publishes the VIP block for all
these paths. Publish a planned block before withdrawal. Emergency withdrawal
does not wait for CP. Approve and verify a reader-lag bound before activation.
Only a new complete, valid snapshot that includes the VIP can trigger
reinstatement. While the block remains, confirm current local publication,
fresh health and quorum, an eligible real for each contributing VS. Do not rely on traffic through
the VIP or on an advertised route. Publish removal of the block only while
the same intent generation and all prerequisite evidence are still current
at the publication decision. Otherwise keep the block.
Workers may process direct traffic after applying that admission. Confirm
adoption and recheck current readiness before setting Ready and announcing.
The restart and failure recovery barrier for BIRD removal and export still applies.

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

Each VS has a session table,initially65536 configurable slots,rounded up to a
power of two. l3b operator initiates MVP autogrow through CP O14; dataplane never
changes capacity implicitly. Every actual growth is at least ×2,with VS token,
memory admission,no physical back and a finite configurable per-VS ceiling.
Autogrow requests exactly ×2. Skip it if the result exceeds the ceiling or
peak-memory admission cannot cover both tables. CP makes final admission.
O02 uses an explicit ceiling or deployment default. O03 requires it. Trigger
metric, thresholds and exact memory accounting remain technical work. Shrink is desirable later,not required for
MVP and currently forbidden. Required-write failure still drops; autogrow does
not promise no overflow. An existing ACL-map growth loop is a pattern,not l3b
implementation evidence. Historical10000-VS/100000-real estimates are superseded
by owner target100000VS×average1000reals≈100million bindings. Current registry cap
2097151 is unchanged; widening,pools and ABI require separate implementation gates.

Schedulers are interleaved WRR,HASH and adaptive WLC. Historical YANET1 PURR maps
to changed-order WRR; historical contiguous-run WRR maps to HASH. With fixed
eligible weights WRR matches IPVS's GCD-threshold order,not a promised traffic
share. WLC periodically adapts a hash selector from complete logical-session
counts; IPVS WLC's per-new-connection weighted overhead is different. WLC power
above100 rejects; requested0 is retained with effective10.
If eligibility expires and a probe restores it, WLC uses fallback weights of `min(configured, 100)` for eligible reals until successful activation or confirmation of a new complete sample. A failed sample blocks WLC and serving readiness while a worker still owns its slot.
Weight0 excludes new selection but preserves eligible enabled/healthy pins
outside explicit bypass. Scheduler changes preserve sessions,weights and WRR
cursors; survivor weights/admin state survive full replacement. Separate weight
operations change them. Removed/readded reals have new incarnations and start
admin-disabled; old sessions never attach to them.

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

New selection requires administrative enablement,current trusted health from
every required checker and nonzero scheduling weight. Empty required-checker set
is health-ineligible. New/readded reals start disabled. Restored configuration
alone is not health; expired observations/checker/stream forbid forwarding.
Attempt timeout defaults500ms,target100ms; retries has no implicit default.
Success resets each checker's streak; streak>retries disables,so retries2 fails
on the third failure. Required checkers aggregate AND. Integration must implement
these target rules; a library's existing behavior is not proof. Reconnect is not
restart: preserve history only with trustworthy complete continuity evidence.
Workers enforce expiry before selection/pin forwarding even if CP disable fails.
Stateful invalid pins may reschedule UDP or TCP SYN without RST(including
SYN+ACK); other TCP drops. Initial SYN and UDP OPS have their separate branches.
Reverse ICMP invalid pins drop without reselection.

l3b operator owns Q/H,hysteresis and contributing VS/ports. W is the sum of
supplied live-real quorum weights,including dynamic checker contributions,not
automatically scheduling weights. Up when W≥Q+H; down when W<Q−H or W=0; otherwise
retain previous state. Defaults Q=1,H=0. At Q10/H2,up at12,down below8,retain8–11.
All contributing VSes of a VIP prefix(/32 or/128) must pass. Excluding a VS needs
an empty final announce group; omission alone may retain a legacy-derived group.
One failed real does not necessarily withdraw the prefix. Administrative disable
or scheduling weight0 in l3b alone does not change W. Preserve current
VS/real/checker/revision provenance. A real has a separate static quorum weight
or one designated checker supplies its dynamic weight. A missing weight does
not refresh the last value. Do not substitute scheduling weight or assume a
default. See the [observation contract](l3b-observations-contract.md).
Initialize quorum down on startup, restart, recreation of a contributing VS or
a change in configured contributing membership. Fresh evidence must reach the
up threshold. Metadata changes and ordinary health or W changes do not reset
hysteresis. Restart still requires withdrawal of all managed VIPs.
A VS change does not reset quorum if the VS is outside the contributing set
before and after the change and that set stays unchanged.

An empty contributing set is not ready. Withdraw the VIP route when its last
contributing VS disappears.
Quorum alone is insufficient. Every contributing VS also needs confirmed current
publication and at least one published real eligible for new traffic. Do not
compare available l3b capacity against Q again. For example,Q10 with ten healthy
quorum-weight1 reals and only one admin-enabled l3b real can remain ready; disabling
that last eligible real withdraws despite quorum. This does not promise capacity Q.

VS creation/linking requires confirmation for changed membership.

Announcer polls final operator Ready and applies its own route policy/hysteresis,
without another Q/H calculation. Normal disable publishes before withdrawal;
emergency withdrawal/permit expiry never waits for CP or disable publication,
whose obligation remains. Recovery requires publication and serving readiness.
Monalive,operator or announcer crash/hang/restart withdraws **all managed VIPs**.
The operator opens a Unix stream per command to an external announcer.
Closing it is normal even after an announce. A withdrawal needs a matching
VIP, owner and serial reply followed by EOF. The announcer must independently
expire permissions and confirm removal and export before replying. Neither
a static include nor the BIRD-to-route import stream provides this guarantee.

In the manual HA lab, run `./export.sh withdraw` in the staged scenario
directory. It disables `vip4` and `vip6` and checks for zero routes from both
protocols and in the local `client4` and `client6` export views. This covers
only the three lab VIPs. It does not detect director failure or prove delivery
to a peer. Use `./show.sh down` for the separate lab observation.

Unknown withdrawal outcome blocks recovery; fresh health/serving are required.

Permit expiry,BIRD removal and peer application differ. The online barrier is
confirmed managed-table removal/export to all dependent peers,with withdraw
before reannounce. BGP has no per-withdraw application ACK; qualification captures
peer application. Hold time covers BGP-peer loss,not announcer loss with BIRD alive.
Disable GR/LLGR retention for VIPs or include it in the verified withdrawal budget.
Historical timing examples are neither l3b defaults nor proved bounds.

All timeouts,intervals and freshness budgets are configurable and diagnostic:
session TTL per VS; health/stream/clock in checker/activation contexts;
Ready timeout/staleness,polling,hysteresis,lease with operator/announcer; scan/check
with BIRD and hold with BGP. Validate combinations against end-to-end detection,
BIRD cadence,cleanup/application budgets; lease expiry alone promises no exact
removal time. Heartbeats prove source liveness,not fresh check results.

## Four operational scenarios

All operator→CP calls go through Gateway. Confirmation arrows may represent
separate status queries,not synchronous all-worker application. Completed probe
results,including unchanged successes,are needed for freshness. Initial snapshots
precede deltas and every observation uses current identities. In all four paths
operator computes Q/H for current membership and combines l3b gates. Management
changes arrive through adapter desired snapshots. These are normal paths,not a
crash-protocol implementation. Any Monalive/operator/announcer crash/hang/restart
interrupts permission and requires independent withdrawal of all managed VIPs. Only current VIPs gate readmission.
Unconfirmed outcomes stop dependent steps; independent expiry continues. Backend
invocation alone is not successful route application.

O02 and O03 return the VS incarnation and token, not individual real incarnations.
After acceptance, read the coherent O11/F30 snapshot and confirm the VS and real
incarnations are still current before binding checks. If current identities
cannot be confirmed, reconcile before binding. Pre-binding results cannot
establish eligibility or refresh health.

### New Service and VS

Separate operations,not one transaction. Confirm each dependency; announce last
only if the whole contributing prefix is ready.

```mermaid
sequenceDiagram
    autonumber
    participant M as Management
    participant A as l3b adapter
    participant D as Desired snapshot
    participant O as l3b operator
    participant P as ACL operator
    participant H as Monalive
    participant C as l3b CP via Gateway
    participant N as yanet-announcer
    M->>A: Desired Service, VS, reals
    A->>D: Atomically publish Service and VS/reals
    D-->>O: Service, VS/reals and parent Services
    D-->>P: Same generation and policy reference
    O->>C: Create Service with required policy reference
    C-->>O: Accepted incarnation and token
    O->>C: Verify accepted Service
    C-->>O: Current Service confirmed
    P->>C: Apply rules for the current incarnation and reference
    P->>C: Read back accepted policy and publication
    P->>D: Persist the per-generation result in the ACL sidecar
    O->>C: Create VS with parent incarnation, reals disabled
    C-->>O: Accepted VS incarnation and token
    O->>C: Check exact membership, then bind the Service revision in ModuleConfig
    C-->>O: Confirmed expansion
    O->>C: Read accepted VS through O11
    C-->>O: Coherent snapshot with VS and real identities
    O->>O: Confirm current VS and real incarnations
    alt Incarnations confirmed current
        O->>H: Bind and start checks for current real incarnations
        H->>O: Required probe results
        O->>C: Initial health for current incarnations
        C-->>O: Accepted, publication not yet proved
        O->>C: Administratively enable reals
        O->>D: Read the matching ACL result
        O->>C: Confirm policy and module publications for the current cohort
        C-->>O: Publications and serving readiness confirmed
        N->>O: Poll Ready
        alt Whole contributing prefix ready and permission fresh
            O-->>N: Ready
            N->>N: Apply BIRD announcement after own hysteresis
        else Readiness unconfirmed
            O-->>N: Not ready
            Note over N: No new announcement
        end
    else Incarnations unconfirmed or superseded
        Note over O,H: Reconcile without binding checks or accepting new health
    end
```

### Real membership and weight changes

Full replacement preserves survivor weights,admin state and sessions; it does
not renew health. Start authoritative checks for new reals after O11 readback
and identity binding. Stop removed checks only after confirmed membership publication.
Weight change is separate. New reals follow the first scenario's enable/health
path; lost prefix readiness uses the withdrawal path below.

```mermaid
sequenceDiagram
    autonumber
    participant M as Management
    participant O as l3b operator
    participant H as Monalive
    participant C as l3b CP via Gateway
    participant W as Dataplane
    M->>O: New real membership via adapter desired snapshot
    O->>C: Replace full list
    alt Rejected before acceptance
        C-->>O: Rejected, old membership retained
        Note over O,H: Old checks continue
    else Outcome or publication unconfirmed
        C-->>O: Uncertain or incomplete
        Note over O: Reconcile, do not stop old checks
    else Accepted and successfully published
        Note over C: Survivors retain state, new reals disabled, old incarnations fenced
        C->>W: Publish new membership
        C-->>O: Required publication confirmed
        Note over W: No simultaneous all-worker switch
        O->>H: Stop removed checks
        O->>C: Read accepted VS through O11
        C-->>O: Coherent snapshot with VS and real identities
        O->>O: Confirm current VS and real incarnations
        alt Incarnations confirmed current
            O->>H: Start checks bound to new real incarnations
        else Incarnations unconfirmed or superseded
            Note over O,H: Reconcile without binding checks or accepting new health
        end
    end
    opt Replacement settled and separate weight change requested
        M->>O: Weight change
        O->>C: Weight operation
        C-->>O: Outcome and publication state
        Note over C: Weight0 excludes new choice, eligible pins survive
    end
```

### Full replacement: A/B to C/D

VIP is already announced. C/D start admin-disabled; A/B sessions do not migrate.
Unpublished required disable for a removed real rejects the entire replacement.

```mermaid
sequenceDiagram
    autonumber
    participant M as Management
    participant O as l3b operator
    participant H as Monalive
    participant C as l3b CP via Gateway
    participant W as Dataplane
    participant N as yanet-announcer
    M->>O: Replace A/B with C/D via adapter desired snapshot
    O->>C: Full real-list replacement
    C->>C: Check no unpublished required disable for A/B
    alt Rejected before acceptance
        C-->>O: Whole request rejected, A/B remain
        Note over O,H: A/B checks continue
    else Outcome or publication unconfirmed
        C-->>O: Uncertain or incomplete
        Note over O: Reconcile, retain A/B checks
    else Accepted and successfully published
        C->>W: Atomic new-membership publication
        C-->>O: Publication confirmed, C/D disabled
        Note over W: No A/B session migration to C/D
        opt Prefix lost readiness
            N->>O: Poll Ready
            O-->>N: Not ready
            N->>N: Apply BIRD withdrawal
        end
        O->>H: Stop A/B checks
        O->>C: Read accepted VS through O11
        C-->>O: Coherent snapshot with VS and real identities
        O->>O: Confirm current VS and real incarnations
        alt Incarnations confirmed current
            O->>H: Start checks bound to C/D incarnations
            H->>O: Required C/D probe results
            O->>C: Current C/D health, initial view before deltas
            C-->>O: Observations accepted
            O->>C: Administratively enable C/D
            N->>O: Poll Ready
            alt Whole prefix ready and permission fresh
                O-->>N: Ready
                N->>N: Apply BIRD announcement after hysteresis
            else Unconfirmed
                O-->>N: Not ready
                Note over N: No reannouncement
            end
        else Incarnations unconfirmed or superseded
            Note over O,H: Reconcile without binding checks or accepting new health
        end
        Note over W,N: Full replacement can interrupt service
    end
```

### Checks, hysteresis and announcement

Target checker behavior at retries2,with initial stream view already accepted
and other constraints unchanged. Checker retries,Q/H and announcer intervals
are three distinct layers; worker expiry remains independent.

```mermaid
sequenceDiagram
    autonumber
    participant H as Monalive
    participant O as l3b operator
    participant C as l3b CP via Gateway
    participant W as Dataplane
    participant N as yanet-announcer
    Note over H: retries = 2
    H->>H: Failure1, threshold not exceeded
    H->>H: Failure2, threshold not exceeded
    H->>H: Failure3, checker becomes ineligible
    H->>O: Required checker lost eligibility
    O->>C: Deliver health observation
    C->>W: Publish disable
    C-->>O: Required disable publication confirmed
    N->>O: Poll Ready
    alt Prefix lost readiness
        O-->>N: Not ready
        N->>N: Apply BIRD withdrawal
    else Prefix remains ready
        O-->>N: Ready
        Note over N: One failed real need not withdraw VIP
    end
    Note over W: Check expiry before forwarding even without disable publication
    H->>H: Success resets streak to0
    H->>O: New successful result
    O->>C: Deliver health observation
    alt All required checkers eligible and admin enabled
        C->>W: Publish recovery
        N->>O: Poll Ready
        alt Whole prefix ready and permission fresh
            O-->>N: Ready
            N->>N: Reannounce after hysteresis if withdrawn
        else Unconfirmed
            O-->>N: Not ready
        end
    else Other checker failure or admin prohibition remains
        C-->>O: One checker success did not restore real eligibility
    end
    Note over N: Up/down intervals never renew announcement permission
```

## Full contracts

[Representation,operations,sessions](l3b-contract.md),
[health/freshness](l3b-observations-contract.md),
[packet processing](l3b-packet-contract.md) and
[integration/MVP completion](l3b-mvp-spec.md) retain their own authority.
