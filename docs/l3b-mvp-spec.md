# l3b Full MVP Specification

> The [current operator overview](l3b-operator-overview.md) supersedes this
> document for operator ownership, Service ACL delivery, real updates,
> health, quorum and UNRDUP budgets. Use the [v2 schema](../modules/l3b/controlplane/l3bpb/v2/l3b.proto)
> for the current RPCs.

Status: **candidate; accountable approval outstanding; runtime evidence NOT RUN**.
This is the integration spine, not a smaller fixed-topology MVP or a production
pilot. It does not close an issue, select production grants or authorize a run.

## Document authority

The [representation contract](l3b-contract.md) owns F01–F41, O01–O30 and C01–C08;
the [packet contract](l3b-packet-contract.md) owns packet admission/disposition;
the [observation contract](l3b-observations-contract.md) owns external health.
Those requirements remain binding target semantics. Engineering proposals below
do not silently override them. A conflict must be resolved in the owning contract
and corresponding language version before dependent implementation.

Four separate outcomes are tracked: semantic approval, verified implementation,
integration admission, and complete issue acceptance. A delivered slice may
support one outcome without satisfying the others. All test vectors here are
obligations, not passing execution evidence.

## Baselines and reproducibility

| Input | Revision and use |
| --- | --- |
| Target representation/packet text | PR [#3007](https://github.com/yanet-platform/yanet2/pull/3007), `917f23e7ffb153bb2a46dea72e1673c3906a0ed5`; candidate, not implementation. |
| YANET2 implementation | `fc194e3b7e7bdd7170d4a3317b20f99a9e12c357`; source inspection only. |
| YANET1 historical comparison | `6b30c2f376c5148a661eadb57fd316d3b453e085`; do not call this current YANET1. |
| YANET1 available newer tree | `af3531a88a8c5b0ab140353686ab23d13cd9e200`; scheduler/controlplane/worker differences and the bounded fixture denominator are reconciled below, not universal behavioral equivalence. |
| Linux/IPVS comparison | Linux v6.12, `adc218676eef25575469234709c2d87185ca223a`; a fixed comparison baseline, not a claim about the newest kernel. |

Source inspection is not a traffic test. A cited implementation is not a
normative specification for l3b. Examples compare fixed inputs, not universal
traffic-share, progress or churn guarantees.

## Complete delivery inventory

| ID | Outcome and acceptance boundary | Existing public work |
| --- | --- | --- |
| M01 | Representation, presence, full-key identities, permits/CAS, errors and cancellation agree across direct clients and CLI. Given a stale token and equal replacement, the server returns Aborted without mutation. | #2718–#2722, #2719, #2770/#2772/#2773 |
| M02 | Atomic structural publication, last-valid state, recoverable ownership and reader-safe retirement. Given failure before acceptance, no candidate becomes authoritative; after acceptance, recovery settles that same outcome without a second publication. | #2723–#2727, #2729/#2730, #3243 |
| M03 | VS-owned sessions,complete transport-aware keys,concurrent authority,grow-only front/back,no resurrection and bounded inspection. l3b operator initiates autogrow through O14 with CAS/admission/back limits; parameters remain open. Front supersession followed by expiry/reuse never restores old back authority. | #2724/#2728,#2743–#2747,#2623 |
| M04 | WRR/HASH/WLC, zero-weight and health eligibility, complete all-worker WLC samples and guarded publication/confirmation. Given one missing required worker, no partial sample is published. | #2762–#2765; reuse calculator #3125 |
| M05 | External common ACL and one first-class Service grouping VSes; one immutable parent per VS. The L3B operator owns Service lifecycle and policy references. The ACL operator publishes rules. | #2736–#2740 |
| M06 | Ordinary packets,sources,IPIP/GRE,Echo/ICMP,safe buffers,lengths,metadata and explicit RFC deviations. Separate set_mss before l3b clamps an existing TCP/IPv6 MSS(default1220),never inserts. Preparation failure writes no session. | #2742/#2748/#2749/#2750–#2755/#2760/#2761 |
| M07 | Read-only ownership query, unique ingress/service association and bounded unrdup fanout. Given indeterminate ownership, no clone or token spend occurs. | #2756–#2759; shared #2011 |
| M08 | Accepted readback versus live status,all-worker adoption,counter identity/arithmetic and cleanup visibility. An idle lagging relevant worker prevents ADOPTED. | #2731–#2734/#2746/#3121 |
| M09 | Actual-hop authorization,health fencing/freshness,operator lifecycle and announcement/withdrawal. The l3b operator consumes l3b adapter desired snapshots. Delayed A→B→A input cannot certify later A. | #2735/#2775/#2776 |
| M10 | Installed CLI and versioned incompatible migration, not merely a workspace build. Given a packaged installation, the l3b command is discoverable and rejects unsupported legacy input. | #2719/#2720/#2771–#2773 |
| M11 | Reusable Lab reports, protected scenario, reset/cleanup and authorized stand/load automation. Given failed preparation, cleanup releases only resources owned by that run and produces a failure artifact. | #2716/#2766–#2769/#2717 |
| M12 | Full compatibility/source-assertion mapping, predeclared qualification and accountable launch verdict. Given missing evidence or an unapproved metric, launch remains unqualified. | #2770–#2774/#2717 |

Cross-cutting work is path-specific: #2791 head-segment reads, #2792 logical IP
lengths, #2787 post-encapsulation metadata, #1887/#2004 publication/layout and
#2913/#2839 recovery applicability require actual call-path evidence. Full
repository-wide closure of those issues is not a blanket l3b gate. #3120 remains
research into the accepted DF/MTU/reassembly risk, not a newly invented launch gate.

## Source comparisons

### Schedulers and sessions

YANET1 references below use the historical revision above. Linux links pin the
comparison revision, not a moving branch.

| ID | Evidence actually inspected | l3b disposition and required vector |
| --- | --- | --- |
| X01 WRR/HASH | YANET1 `dataplane/globalbase.cpp:1851–1884` emits contiguous weight runs, truncating when reservation is exhausted. `dataplane/worker.cpp:4220–4278` chooses hash or the worker's roundRobinCounter according to PURE_ROUND_ROBIN. | HASH preserves contiguous authored runs; WRR uses per-worker/per-VS interleaving. Admission rejects overflow rather than silently skipping reals. Verify [4,3,2] and [6,4], reorder, failed preparation and cursor preservation. |
| X02 Interleaved WRR | Linux [`ip_vs_wrr.c`](https://github.com/torvalds/linux/blob/adc218676eef25575469234709c2d87185ca223a/net/netfilter/ipvs/ip_vs_wrr.c), `ip_vs_wrr_init_svc`, `ip_vs_wrr_schedule`: service mark, GCD decrement, initial max−(g−1), service sched_lock and overload filtering. | Fixed eligible positive weights have the contract's threshold ordering. l3b does not inherit IPVS's shared service lock, live mark adjustment or overload flag. Its expanded length remains sum(weights), not sum/g. |
| X03 Adaptive WLC | YANET1 `controlplane/balancer.cpp:980–1129`, `reconfigure_wlc` and `calculate_wlc_weight`, samples connection totals then adjusts hash-selector weights; out-of-range power resolves to default. | l3b retains the adaptive formula, not machine-overflow behavior. Public power >100 rejects. Requested 0 is retained and effective 10. Exact half-up and cap precede narrowing. |
| X04 IPVS WLC | Linux [`ip_vs_wlc.c`](https://github.com/torvalds/linux/blob/adc218676eef25575469234709c2d87185ca223a/net/netfilter/ipvs/ip_vs_wlc.c), `ip_vs_wlc_schedule`; [`include/net/ip_vs.h:1845–1855`](https://github.com/torvalds/linux/blob/adc218676eef25575469234709c2d87185ca223a/include/net/ip_vs.h#L1845-L1855) uses active*256+inactive overhead and cross-multiplied normalized comparisons. | l3b WLC is not IPVS WLC: a complete sampled logical-session count feeds an adaptive hash selector, not per-new-connection least overhead. Test definition of counted authority, not equality to IPVS choices. |
| X05 Invalid pins and failed insertion | YANET1 `dataplane/worker.cpp:4170–4278`: enabled hits,UDP/TCP SYN&&!RST reschedule,insertion failure accounting then forwarding. | Initial SYN&&!ACK&&!RST,including repeat,selects without lookup and requires a new pin write. Other stateful packets keep reschedule permissions. Required-write failure drops; full incarnation and late commit are deliberate safety changes. |
| X06 TCP lifetime | Linux [`ip_vs_proto_tcp.c:365–406`](https://github.com/torvalds/linux/blob/adc218676eef25575469234709c2d87185ca223a/net/netfilter/ipvs/ip_vs_proto_tcp.c#L365-L406) defines state timeouts including CLOSE=10*HZ and separate active-state classification. | Three TCP classes syn/established/time_wait plus udp/other are affinity classification,not endpoint/IPVS state. Any SYN wins; otherwise FIN/RST chooses time_wait,else established. Per-VS class→per-VS tcp→global class→global tcp→60000ms; tcp is fallback,not a class. Absent/null inherits,explicit0 remains. Check WLC until authoritative expiry. |
| X07 UDP OPS | Linux [`ip_vs_core.c:537–551`](https://github.com/torvalds/linux/blob/adc218676eef25575469234709c2d87185ca223a/net/netfilter/ipvs/ip_vs_core.c#L537-L551) makes UDP ONE_PACKET connection objects; [`ip_vs_conn.c:164–183`](https://github.com/torvalds/linux/blob/adc218676eef25575469234709c2d87185ca223a/net/netfilter/ipvs/ip_vs_conn.c#L164-L183) avoids hashing; lines468–485 expire on put/timer. | Every ordinary UDP OPS selects without lookup,insert,refresh,rebind or migration. No old pin is used; switching does not clear tables. No persistent affinity does not mean IPVS allocates no connection object. |
| X08 Newer YANET1 is different | At `af3531a88a8c5b0ab140353686ab23d13cd9e200`, `common/scheduler.h` contains rr/wrr/wlc, not chash; `controlplane/balancer.cpp:925–933` only flushes in its WLC thread. `dataplane/globalbase.cpp:1589–1702`, `wlc_ratio`, `count_real_connections`, `evaluate_service_ring` computes adaptive weights in generation processing, casts the scaled weight and emits contiguous capped runs. | Do not call the historical hash-adaptive construction the current universal YANET1 implementation. l3b's exact Go calculator and selected Make/Adjust/Update behavior are explicit target choices; the newer counter-derived totals do not prove the target logical-session sampler. |

X01–X08 alone do not establish Echo, source-template, MSS/tunnel or unrdup parity.
The following bounded source reconciliation adds the configuration/script/packet
denominator; inspection is not executed compatibility acceptance.

### Legacy assertion denominator and dispositions (D07)

H and N denote the two exact YANET1 revisions in the baseline table. Enumerate
`autotest` text matches for balancer/metabalancer and unit paths bearing those names,
then include every file in each matching unit and every referenced configuration,
generator and PCAP. Also inspect parent dataplane.conf and autotest.cpp setup/
comparison semantics. This yields 17 H units and 14 N units, not just named YAMLs.
All unit paths below are under `autotest/units/001_one_port/`; file counts are
text/PCAP, stored records are send/expect, not runtime results or assertion counts.

| Unit | H files; records | N files; records | PCAP batches and semantic disposition |
| --- | --- | --- | --- |
| 048_acl_balancer_route | 6/16; 96/64 | Same | 001 single enabled real, 002 eligible expansion, 003 exact ports/pools, 005 live pins, 006 no eligible target, 007 surviving pins after disable/enable, 008 all real fragments drop: retained. 004 unconfigured-port routing bypass is external; l3b no-match itself drops. |
| 049_balancer_chash | 4/4; 256/256 | Absent | 001–002 standalone CHASH placement deferred, not the whole fixture: retain UDP state, weights/admin readback, counters, IPIP/source/inner preservation. Exact distributions [5,5,117,1] then [38,36,28,26] are historical, not HASH/WLC targets. |
| 049_balancer_pure_l3 | 4/8; 48/48 | Same | 001–004 retain portless key identity across changed ports, separate actual TCP/UDP and explicit port0. Eligible stateful lookup hits preserve pins. Initial SYN may replace the shared pin and UDP OPS does not use it. Derive portless from absence and reject the legacy flag. Exact scheduler placements require target hash vectors. |
| 049_balancer_real_ipv4 | 4/2; 24/24 | Same | 001 retains v4/v4, v4/v6, v6/v4 IPIP, transport-separated pools/sessions. Seven CLI blocks distinguish session expiry from cumulative counters; no exact 60-second GC promise. |
| 049_balancer_reload | 4/14; 72/72 | Same | 001–007 retain manual-state/session/counter continuity during replacement. GB_* latches/flush are source machinery, replaced by target acceptance/adoption protocol. Exact HASH destinations are source vectors, not target cursor-WRR. |
| 049_balancer_tcp_udp | 4/2; 8/8 | Same | 001 retains separate TCP/UDP VSes at same VIP/port with independent pools; it does not test target mixed-protocol VS shape. |
| 049_balancer_version | 5/0; 0/0 | Same | Four CLI blocks preserve labels "10", "0", arbitrary text and reload changes as F39 metadata, not tokens. Legacy automatic real-label inheritance is not retained; populate independent real metadata explicitly. |
| 049_balancer_wrr | 4/2; 32/32 | Same | 001 is weighted HASH, weights[4,3,2,1], destination histogram[15,11,2,4], not target cursor-WRR. Target threshold sequence is A,A,B,A,B,C,A,B,C,D, modulo initial cursor. |
| 049_metabalancer_decap | 6/14; 23/22 | Same | 001–002 external admitted early-decap followed by retained l3b forwarding. 003/005 nonlocal intact routing; 004/006 local/KNI delivery; 007 one early-decap plus standalone ACL drop/counter: external composition assertions, not l3b ACL or no-match forwarding. |
| 055_balancer_wlc | 5/6; 224/224 | 4/6; 96/96 | 001–003 retain eligible transition/adaptive intent, not interchangeable H/N placement. H batches128/64/32, N32/32/32; H-only check.py computes histograms without an additional pass/fail assertion. Target exact rounded formula, logical sampler and selected chash construction supersede N truncation/contiguous runs. |
| 056_balancer_icmp_rate_limit | 5/2; 10500/10500 | Same | 001 entirely commented in YAML: inactive fixture, not rate-limit evidence. Quote association/wire clone shape retained; external distributor owns query/fanout/original disposition. Explicit budget/all-or-none/trusted association require new vectors; legacy ring saturation has no selected rate threshold. |
| 056_balancer_ops | 4/5; 8/12 | Same | Retain001 TCP state,002 UDP stateless selection and replay002→003-expect after pool change. TCP ops:true migrates to false/absent because target rejects. Add old UDP pins,unavailable lookup,full tables and OPS transitions; exercise SYN under the new no-lookup rule. |
| 056_balancer_vs_ping_reply | 4/6; 5/5 | Same | 001 IPv4 empty/payload Echo, 002 IPv6, 003 all reals disabled: retain one VIP reply, identity/sequence/payload, independent real state. Egress hop64 is initial65 minus external route hop, not initial64. |
| 065_balancer_gre | 4/8; 16/16 | Same | 001–004 all inner/outer family pairs, GRE protocol47, zero flags/version, EtherType0800/86dd, inner preservation/source derivation retained. Optional GRE rejection, headroom/length failures and distinguishing ID/TC vectors remain target tests. |
| 068_balancer_outer_source_network | 4/22; 22/22 | Same | 001–011 retain literal-v4 and byte-ceiling-v6 splice cases: /64,/80,/66,/128,/126,/119,/103,/95,/77. Legacy v4 CIDR input migrates to bare host, including 123.0.12.0; do not normalize it as a network or invent rejection of a .0 host. |
| 080_balancer_pure_round_robin | 4/2; 12/12 | Absent | 001 retains equal-weight cyclic UDP OPS versus repeated hash choice; PURR intent→WRR, weighted-hash intent→HASH. Per-worker/per-VS cursor deliberately replaces worker-global/cross-VS coupling and exact initial real. |
| 083_balancer_dscp | 4/8; 64/64 | Absent | 001 omitted inheritance, 002 always, 003 onlyDefault, 004 never across all family pairs. Preserve inner/ECN; explicit external post-l3b dscp supplies marking. Reject old l3b marking fields, do not silently synthesize conflicting shared-real policy. |

Totals: H 75 text +121 PCAP, 11410 stored send/11381 expect records; N62+107,
10950/10921. The inactive ICMP family contributes 10500/10500 to each total and
must not count as an active test. OPS reuses one send file against two expectations;
stored-file counts and scheduled sends differ. Independent offline header/record
enumeration reproduced these totals; no packet was sent. Only 048 YAML allocator
assertions, WLC contents and three removed units differ in these bounded trees.

Configuration migration is assertion-specific: legacy rr means HASH/unit weights;
legacy wrr means weighted HASH; PURR means target WRR. Never translate by spelling.
Every retained wire assertion additionally preserves inner bytes/ports, family-correct
tunnel type, source derivation and successful-output byte count. VLAN/MAC/next-hop
and later TTL decrement belong to route/pipeline setup. Ordinary expected outer hop63
follows handoff hop64 and one route hop; Echo uses the separate initial65 rule.
The legacy ordinary fixture preserves inner hop64 throughout. See the [packet
contract's forwarding deviation](l3b-packet-contract.md#l3b-to-real-outer-headers)
for why the outer route decrement is not proof of inner-hop RFC conformance.
Fixtures with zero TC/flow label or IPv4 ID1 do not distinguish general header rules.
Exact source selection sequences are not proof of current target placement or shares.

<a id="echo-reserved-flag-comparison"></a>

For an IPv4 Echo Request already admitted to the reply handler, YANET1's
[`balancer_icmp_reply_handle`](https://github.com/yanet-platform/yanet/blob/af3531a88a8c5b0ab140353686ab23d13cd9e200/dataplane/worker.cpp#L4416-L4441)
leaves the reserved flag unchanged before `balancer_flow`. The
[checksum helper](https://github.com/yanet-platform/yanet/blob/af3531a88a8c5b0ab140353686ab23d13cd9e200/dataplane/checksum.h#L88-L92)
only writes the header checksum. This is source evidence for `0→0` and `1→1`
before routing, not an on-wire result. The
[previous l3b contract](https://github.com/yanet-platform/yanet2/blob/75ce110e6945359a0ca7762c9c8a324e1cca3fc4/docs/l3b-packet-contract.md#L175-L183)
also preserved the flag. The [selected l3b contract](l3b-packet-contract.md#packet-path-rules)
requires `0→0` and `1→0` at handoff under RFC 1812 §4.2.2.3 (R04 below).
This is an intentional difference for input `1`, not a fix for an observed
failure. Both reserved-flag vectors in the contract are **NOT RUN**.

Important assertion-level qualifications:

- 048 has 21 CLI blocks and 27 allocator scalar assertions at nine checkpoints.
  Preserve semantic admin/state/output counters; numeric ID capacity and 90-second
  old allocator retirement are not target guarantees. Empty legacy service-list
  removal is not target ModuleConfig unlink or VS replacement.
- 049_metabalancer 003's comment claims both source and destination disallowed,
  but sources match the allowed prefixes; it tests destination nonmatch. 007 asserts
  one external ACL drop.
- Stored ping 002's second IPv6 request/reply uses ID/sequence1/1; gen.py specifies2/2.
  Both are source artifacts; never silently regenerate one and claim identical evidence.
- Source-template /126 and /128 splice zero bytes; /119's unchanged result is due
  to this input byte, not a general invariant. /103 truncates the fourth R byte;
  /95 retains four; /77 additionally overwrites the last two with M6. Host-bit and
  dormant-family/presence cases still need distinguishing target vectors.
- DSCP40 input TC[00,04,FC,FF] yields always[A0,A0,A0,A3],
  onlyDefault[A0,04,FC,FF], never[00,04,FC,FF]. This is an external marking mapping,
  not l3b-owned policy or proof that conflicting per-VS marks can be migrated.
- No configured NAT scenario or inner address/port rewrite assertion occurs in
  these 17/14 units. Cross-family encapsulation is not NAT. This establishes a zero
  NAT-assertion denominator for this corpus only, not blanket reconciliation of
  arbitrary NAT tests/IPVS paths. Target NAT-mode rejection remains independently
  required; the earlier IPVS recomputation comparison remains distinct.

The harness `autotest.cpp:477–540` compares expected packet length and all bytes,
not just selected fields; truncated captures are zero-filled to original length.
`step_sendPackets` binds expectations per port, and per-unit setup clears legacy
balancer state. CLI prose/sorting, exact legacy connection presentation, numeric
allocator IDs and reload latches migrate to the target bounded readback/identity
interfaces, not golden target strings. This is
source reconciliation of the stated denominator, not passing new target tests or
a claim to have exhaustively reviewed every RFC or every unrelated NAT subsystem.

### Checkable arithmetic examples

For WRR [4,3,2], thresholds 4,3,2,1 yield A / AB / ABC / ABC,
or `A,A,B,A,B,C,A,B,C`. For [6,4], g=2 and thresholds 6,4,2 yield
`A,A,B,A,B`; repeat twice for `A,A,B,A,B,A,A,B,A,B` and length 10.
These examples describe the ring, not the initial cursor position.

For WLC weights [10,10], counts [0,30], p=10, W=20,C=30:
the first raw weight is 100 and the second is 10. The exact result is [100,10].
These computations do not benchmark the sampler or establish worker consistency.

## Engineering integration and proof boundary

### RFC review and selected checksum policy

This table records reviewed protocol boundaries; it is not a blanket conformance
certificate. An unknown/update status must not be converted into a passing claim.

| ID | Governing sections and force | Selected disposition |
| --- | --- | --- |
| R01 IPv6 options | RFC 8200 sections 4.1/4.2 and its update RFC 9673 sections 5.1/5.2/5.2.2 distinguish HBH router skip SHOULD/configured-discard MAY and operator-configuration SHOULD from Destination Options. | Keep bounded fixed admission; correct the packet companion's obsolete blanket error-signalling qualification. No new knob or option execution. |
| R02 ECN | RFC 6040 sections 4.1–4.3; RFC 9601 sections 3–4/6.1.2 explicitly includes GRE and requires safe configuration for unknown/non-ECN egresses. | Keep normal-mode inheritance only with evidenced compatible real decapsulation. The normal-only implementation does not acquire a compatibility exception merely by citing legacy behavior. |
| R03 IPv4 ID | RFC 6864 sections 4/4.1/4.3/5.3.1: non-atomic sources including tunnel ingresses MUST NOT repeat IDs for the same tuple within one MDL. DF0 is non-atomic without requiring observed fragmentation. | Preserve accepted ID/DF policy and research scope, but describe conditional nonconformance of colliding copied IDs as well as constant ID1; no automatic DF1, allocator or new launch gate. |
| R04 Echo | RFC 1122 section 3.2.2.6 source-route reversal MUST and RR/Timestamp update SHOULD; RFC 4443 section 4.2 IPv6 multicast Echo SHOULD/unicast reply-source MUST; [RFC 1812 section 4.2.2.3](https://www.rfc-editor.org/rfc/rfc1812.html#section-4.2.2.3) forbids setting the reserved IPv4 flag in originated datagrams or dropping an input solely because the flag is set. | Clear the reserved flag in generated IPv4 Echo Replies before computing or updating the IPv4 header checksum. Do not drop requests because of this flag alone. Other endpoint limitations remain; opaque preservation does not fulfill those obligations. |
| R05 Transport checksums | RFC 9293 section 3.1 TCP endpoint checksum requirement; RFC 1122 section 4.1.3.4 UDP endpoint rules; RFC 8200 section 8.1 and RFC 6936 section 5 (requirements 8–10) include qualified zero-checksum tunnel/middlebox considerations. | Inner transport is not automatically terminated by IPIP/GRE ingress. The selected policy leaves full transport verification to the endpoint; IPv4 header validation is a separate router obligation under RFC 1812 sections 4.2.2.5/5.2.2. |

RFC 8200 verified erratum 5945 corrects fragmentation text; reported, held and
rejected errata are not adopted standards changes. RFC 9673 verified erratum 8164
is editorial; RFC 6935 verified erratum 4006 corrects the middlebox cross-reference
to requirements 8,9,10. The RFC review is bounded: the full RFC inventory, updates
and every applicable source assertion remain D07, not an asserted complete audit.

**Selected ordinary checksum policy (D03; implementation and qualification NOT RUN):**
separate bounded IPv4-header validation from whole-message TCP/UDP validation.
RFC 1812 sections 4.2.2.5/5.2.2 require received IPv4 header verification in the
router role; that is not the same as an inner transport endpoint requirement.
Check the validated IPv4 header, including options, before ordinary
lookup/state effects, but leave ordinary TCP/UDP integrity verification to the
destination endpoint. Structural admission, safe reads, ICMP checks and correct
checksum adjustment on supported mutations remain mandatory either way.

The inspected historical YANET1 `balancer_tunnel` (`worker.cpp:4290–4440`) builds
outer headers without an inner TCP/UDP validation step. Linux v6.12
`ip_vs_proto_tcp.c` and `ip_vs_proto_udp.c`, `*_snat_handler`/`*_dnat_handler`,
guard their `*_csum_check` calls by `cp->app != NULL`; this is not universal
ordinary-path transport validation. Distinguish verification from generation:
UDP `udp_csum_check` skips a zero checksum, but the NAT handler's non-partial
zero-checksum path falls through to full recomputation, not byte preservation
(`ip_vs_proto_udp.c:183–209`, corresponding DNAT branch). These bounded findings
do not prove that every possible Linux hook or ingress configuration skips checks.

For encapsulated ingress, an outer checksum result is not proof of inner
transport integrity. Hardware may expose an inner result, but its exact domain
and provenance must be proved; absent that evidence, mandatory verification needs
software work proportional to the covered bytes. No measured performance cost
is asserted. Omitting transport verification admits residual state pollution:
a corrupt packet may create/refresh affinity, consume a selection and affect WLC
counts before the endpoint rejects it. Bounds on session resources still apply;
do not claim this exposure is harmless or automatically self-healing.

UDP zero-checksum and trailing-byte admission were selected separately:
do not reject solely for a zero UDP
checksum (including IPv6 tunnel traffic), nor solely for `UDP length < validated
IP transport extent`, while requiring `8 <= UDP length <= that extent` in the
non-jumbogram MVP. Preserve the admitted IP packet rather than trimming to UDP
length; Ethernet padding remains outside that IP extent. This does not permit an
ordinary IPv6 UDP endpoint to ignore its checksum obligations or promise support
for every zero-checksum tunnel deployment. No NAT-scope approval follows from it.

The earlier strict whole-TCP/UDP alternative is not selected. The
[packet contract](l3b-packet-contract.md#packet-drop-precedence) owns the selected
S5 order, UDP bounds, counter attribution and conformance vectors. The semantic
choice is resolved; actual header-check implementation, ingress trust proof and
cost measurements remain unverified. No such product tests have been run.

The following is a design work ledger, not a claim that source inspection has
proved cross-process correctness. Each proof must name actual shared objects,
primitive semantics, memory ordering and crash cut-points before implementation.

### Publisher, sessions and recovery

One control plane serves one instance. The native generation is the single
publication authority. Keep immutable accepted exports in the Go publisher,
indexed by native entity, not by name. Install the export before publishing
the candidate. A pinned generation selects the matching version even during
worker adoption, after replacement, or after deletion and recreation.
Reject a missing export for a live entity as unavailable. Release a rejected
candidate without consuming the grant. After acceptance, release old exports
only after the corresponding native reader rights end.

The dataplane owns the working configuration, selectors, counters and sessions
in shared memory. It never dereferences Go pointers. During control-plane
absence, workers continue using their valid generation and enforce health
deadlines. An operator restart preserves accepted state, grants, publication
evidence and outstanding disable obligations. Control-plane loss instead
requires emergency withdrawal and a cold start with fresh storage; never
attach a replacement director to a live instance or infer an empty catalogue.

### Publication and observation ordering (D01/D05)

One bounded VS final section serializes observation acceptance, publisher settlement
and destructive O03/O04. Allocate outside it; inside, recheck owner epoch,
exact protected predecessor allocation, CAS/targets, sample/observation applicability
and every removal obligation. No network call, worker wait or hazard scan occurs
inside. Cross-domain creation/deletion acquires Service before VS, with immutable
kind/incarnation ordering for multiple handles; no inverse acquisition is permitted.
A catalogue final section precedes Service and VS sections in lock order and is
used only for catalogue mutations. Revalidate its protected predecessor allocation
inside it; a competing predecessor requires private repreparation, never overwrites
an accepted creation. It has its own enrolled slot, READY intent, single root
acceptance and settlement protocol. Stalled catalogue recovery does not retain
Service/VS locks; unrelated live-root/health operations never acquire this final
lock and use protected catalogue acquisition plus their own domains instead.
A single immutable catalogue root contains live typed references and member-set
revisions. Its switch accepts create/delete/parent enrollment; a prepared handle is
not a created VS. Membership remains the projection of live VS parent references,
not an independently authoritative list.

Live update: reserve resources; publish sealed READY intent; enter the final section
and recheck; SC-CAS the exact protected predecessor locator to the candidate root.
This successful switch is the sole acceptance
point and selects configuration/token and runtime publication provenance together.
Keep intent and predecessor/candidate evidence until idempotent settlement transfers
ownership and enqueues the pre-reserved retirement record. No next interfering
transition or success acknowledgement may erase unsettled evidence. Reused locator
equality without allocation/predecessor checks cannot accept an old continuation.

D05 acceptance reserves a retained obligation slot before accepting a disabling
transition. Observation state is an immutable history record selected by its own
atomic root under the VS final section. READY intent binds exact message/content,
predecessor history allocation, new sequence/history/deadlines and obligation
reference. Its root switch is observation acceptance, distinct from later effective
publication. Before switch, recover old history and release only proven unaccepted
reservations; after switch, settle that same message/obligation once. Complete
views and heartbeats use this protocol too; heartbeat changes stream liveness only,
not probe history/deadlines. Duplicate/conflict checks use current history, so a
lost reply cannot reaccept it. No interfering observation/publication proceeds
before settlement. Later disables for the same identity/activation may join pending coverage,
but recovery-enable stays unpublished. A READY publication intent names covered
disable serials and accepted-history boundary, not just disabled bytes; recheck that
boundary in the final section and rebuild if a new disable is uncovered. A disabled
root switch is the publication fact; settlement installs its protected receipt before
allowing removal or interfering publication. Equal disabled bytes cover a new obligation
only through a new proven publication outcome, never a predating receipt. This does
not introduce a publication barrier for every observation delta. Removal checks every
removed incarnation in the same section: pending rejects the whole request, uncertain
authority/receipt returns Unavailable. Failure retains obligation and publication
target indefinitely; bounded exhaustion rejects new admission before acceptance.

A lost reply does not authorize replay. Reconcile against the accepted root
and protected receipts while the publisher is live. Missing or inconsistent
evidence means unavailable. Neither a worker acknowledgement nor a cached
outcome is the acceptance point.

Reader acquisition starts with the instance-resident catalogue root: protect its
allocation, resolve a typed handle while that protection remains held, then protect
the handle before dropping the catalogue guard. A generation-held handle reference
is an alternative structural starting right, not an unprotected pointer. Retain the
handle guard through root access and overlap VS-descriptor acquisition with it.
The immutable parent reference holds a structural Service-handle right.
Reserve all simultaneous guards before
entry. For each replaceable allocation: load root locator; publish it in an exclusively owned stable
guard; reread root; dereference only if equal. Mismatch clears the guard and consumes
an attempt. Read allocation identity only after protection. Location ABA may acquire
the current allocation there, not a remembered predecessor. Reclamation detaches
candidates before a complete SC roster scan and frees only absent locations with
all structural/dependency rights ended; validate allocation identity before freeing
reused blocks. A validated old reader is visible to the scan; a later reader must
observe root change or acquire a newer allocation. Reuse/abnormal guard cleanup needs
non-resumption proof. Catalogue and frozen-handle references are structural
rights too.

Bootstrap uses a fixed control record at an ABI-defined mapping offset outside
all allocators. Exclusive instance creation initializes it and fixed pool/roster
extents before making the mapping attachable. Its atomic phase is INITIALIZING,
READY or CLOSED; immutable context binds creator incarnation and layout digest.
Only READY permits attachment; legacy attachers cannot access the new ABI. A crash
in INITIALIZING is detected as incomplete bootstrap and refuses ordinary attach.
After proving creator/participants cannot resume, an explicitly authorized fresh
instance restart may replace the mapping; automatic in-place salvage is not promised.
No registry mutator enters before the instance is ready. ABI migration
creates a new instance with coordinated detach/restart, never reinterprets old live
objects. Missing bootstrap evidence refuses attach. This integration is required,
not claimed present in the baseline.

Finite backing capacity and recycling apply to non-block records too: frozen
handles retire after catalogue/generation links, prepared operations, cursors and
guards all end; settled intents retire after receipt/retirement transfers and the
next operation no longer needs their evidence; disable receipts retire only after
current history summarizes coverage and no pending removal/reconciliation references
them. Compact current activation/stream/high-watermarks and pending coverage survive
old-history eviction. Old history retires after validators/guards end. Non-reused
issuance avoids historical name/stream tombstone lists. Quarantine may exhaust
admission; normal settled churn must recycle once these predicates hold.

Qualification injects interruption at every table row, enrollment check and block
claim/transfer; pauses readers at every acquisition step; races disable/remove/settle
in both orders; and reuses locations with distinct identities. Assert one accepted
result, no freed reachable storage, no skipped participant or lost obligation, and
bounded retained resources. These proof/test obligations are **NOT RUN**, not a
cross-process correctness certificate from source inspection.

Session updates reuse the current session-table boundary but must realize the
contract's exact-key front authority/back suppression. Preparation precedes each
bounded final validation/commit. A competing winner is reclassified, never blindly
overwritten; reprepare if full real key or incarnation changes. A front write and
suppression become authoritative together. Suppression outlives front expiry/reuse
until the affected back retires safely. Resize has one capacity/chain/token outcome,
one front and at most one physical back; an empty observation is not a proof that
no crossing writer can populate it. The exact suppression representation and atomic
commit primitive are not selected by these outcome statements. The following
construction selects them for the engineering proposal.

Use a fixed exact-key stripe function across both table generations and resize;
all forwarding, inspection, ownership queries, WLC reads and writers acquire the
same stripe before resolving authority. Stripe identity includes VS incarnation
and the complete canonical key, never a physical bucket or worker index. Bounded
try-acquisition failure is unavailable/counted-drop, not a fabricated miss. The
baseline `lib/statemap/fwtable.h` supplies layered storage and bucket locking but
does not supply this cross-layer authority transaction; its generation-barrier
reclamation is not replaced by a local empty scan.
Physical storage additionally retains bucket/slot locks: acquire exact-key stripe
first, then all touched physical buckets in immutable allocation/bucket order.
Reserve a front slot exclusively through COMMITTED and settlement; another key
cannot recycle it under a different stripe. Enumeration copies key/slot-version
under the physical lock, releases it, then takes stripe followed by physical lock
and revalidates that identity before reading authority. A mismatch retries within
the same finite scan budget, otherwise reports unavailable/incomplete. Never take
a stripe while retaining a physical lock from discovery. Interrupted physical-lock
holders use the same exact-participant fencing/intent repair as stripe holders.

Once a layer becomes back, its exact-key slot identities are immutable; back hits
refresh/copy into front rather than write back. Reserve one suppression bit per
physical back slot before growth. Store each bit in its own atomic slot cell,
not a shared non-atomic bitmap word. Rollback restores only that slot's prior bit,
never an entire word containing other stripes' commits. The bit is scoped to back allocation identity
and slot, not front slot/key lifetime. Never clear it when front expires or reuses
storage. Retire the whole bitmap only with that exact back after every reader and
crossing writer right ends. This bounds suppression by admitted back capacity,
not traffic history. A genuine absent-back key needs no suppression entry.

Every stripe has a fixed recoverable write-intent cell with atomic states
IDLE/PREPARING/READY/COMMITTED/SETTLED. Reset to PREPARING before building the next
payload; stale payload cannot remain visible under an old COMMITTED marker.
Stripe locks and physical locks/reservations atomically name the non-reused worker/journal incarnation
on acquisition, so a fixed physical-metadata scan discovers pre-READY claims.
PREPARING changes no existing record contents; after exact non-resumption release
its owner-tagged claims and leave authority unchanged. Under its lock, after all
fallible packet preparation, sample session time once, reclassify current authority,
and reserve front storage before modifying anything visible. Seal old/new front
references, affected back bit and prior bit, key/allocation identities and operation
serial in READY intent. Apply the prepared front and suppression changes while
locked, then atomically mark COMMITTED as the linearization point before unlocking.
Complete storage/watermark effects and publish SETTLED before releasing physical
reservations/locks. SETTLED recovery only cleans journal/lock ownership, never
replays storage writes another key may already have superseded. Reuse a journal
incarnation only after every physical owner tag and helper right ends; a new
incarnation prevents delayed cleanup from touching a subsequent transaction.
Readers cannot observe a half transaction because they use the same stripe lock.
No allocation, packet preparation or failing write remains after READY; if that
cannot be ensured the operation must reject before READY. A dead/interrupted holder
leaves the stripe unavailable, not automatically unlocked. After exact worker
non-resumption proof, READY without COMMITTED restores the recorded old references
and bit; COMMITTED finishes the new references/bit. Old resources remain reserved
until intent settlement, so rollback never reads reused storage. A live preempted
holder may resume; management must not repair its intent. Control-plane
absence does not terminate lawful worker transactions.

The stable VS handle's current descriptor root is also the sole authoritative
session-chain/capacity/token root. Even a packet retaining old configuration
acquires that current root under a separate guard to resolve session storage;
it never writes through an old descriptor-cached front. Every transaction enrolls
against the current chain admission/generation, then rechecks it after stripe
acquisition before reading/writing. Control-plane preparation never persistently
closes worker admission: a crash there must leave session traffic usable. Reserve
all resources and a complete helpable resize intent first. Under final VS ordering,
install an immutable READY envelope retaining the predecessor's accepted snapshot
and naming the prepared candidate and abort envelope. This is protocol state, not
acceptance of new capacity/token. Its published locator is the sole conditional
decision word; no control-plane-owned mutex is needed by helpers after READY.
The initiating owner performs no unguarded root write after publication. Ordinary
publishers also use exact-predecessor root CAS, so an obsolete prepared store cannot
overwrite a READY envelope or its winning result. A surviving owner resumes only
by the same idempotent helper operations, not a second path to commit. Its retained
management lock may delay other management work but cannot prevent worker helping.
Its published locator is the sole conditional
decision word: workers may CAS that exact READY envelope to either the candidate
or the prepared abort envelope (same accepted snapshot as predecessor). Both are
distinct allocations; no allocation is republished. Other VS mutations help or
return unavailable until this operation settles, never bypass its final ordering.

Surviving workers service this finite helping protocol outside RX, even if the
control plane disappears. READY closes new old-chain transaction enrollment; a
full stable enrolled-writer scan must establish that old-chain transactions have
settled before candidate CAS. A finite scan that cannot establish quiescence may
CAS to abort instead, reopening the old chain without modifying its accepted
capacity/token. Candidate and abort race on the same exact root value; only one
wins. A delayed helper's CAS cannot change a later root. All helper effects are
idempotent atomics against this immutable operation/allocation identity; settlement
records are pre-reserved, never packet-path allocation or identity issuance.
Helpers are enrolled in the fixed worker-incarnation roster; reclamation must respect
their rights too. A stalled worker may prevent growth, not force a dead control
plane to hold session admission closed. Missing quiescence never authorizes
clearing a live writer. Candidate CAS selects one prepared VS descriptor containing new front,
old-front-as-back, suppression cells, capacity and accepted token together. A
chain index is derived only, never a second acceptance root. Live reconciliation and
readback use the VS root/intent test above. Recheck no crossing old-front writer
before this switch; helpers reopen admission for the chosen generation after
idempotent settlement. The READY/abort envelopes retain the prior accepted snapshot
and result identity; only candidate CAS is irreversible resize acceptance. This
requires a new helpable root-envelope variant, not use of the baseline PID mutex.
Qualification must kill the control plane before/after READY and at each helper
step while workers continue lookup/insert/refresh, including competing abort/commit.
Worker packet execution, sampler servicing and control-loop helping are explicitly
non-overlapping execution lanes on each worker: finish the complete packet guard/
enrollment before control work, and finish that work before another packet. They
cannot overwrite/clear a still-live transaction's record. A delegated concurrent
helper needs a different pre-associated exclusive slot and guards. A transaction
publishes HELD with the exact chain/root identity, rechecks that root before shared
effects, and finally seals/hands off its record after its last write. The resize
scan uses these individual activity records, not worker membership or aggregate0.

Enumerate helper writes strictly: before the decision, only operation-private
scratch/decision evidence may change. Candidate/abort CAS is the sole shared-chain
decision. Admission is derived from the protected current root kind and that
root's operation-settlement flag, not a separately reopened gate. Settlement flags
and ownership releases target the exact winning allocation/operation with atomic
conditional transitions; a prior root check followed by an unconditional write is
forbidden. Losing helpers perform no chain/admission/watermark writes. The back's
historical maximum is logically frozen by ending all old-front writers, not by a
late helper rewriting its storage. All later retirement references that exact back.
Private scratch is retained until every admitted helper ends; abort cannot free it
while a losing helper might resume. Thus delayed helpers cannot reopen/freeze a
later generation. No raw enqueue/free is permitted outside the guarded identity-
conditional settlement/reclamation protocol.

Decode envelope kind explicitly during recovery/readback:

| Current protected root | Meaning and permitted recovery |
| --- | --- |
| READY | Undecided resize; expose predecessor's accepted snapshot/provenance. A live enrolled helper may complete the same decision or abort; no new token/capacity or publication receipt exists yet. |
| Candidate, not settled | Resize accepted at successful CAS. Finish only that operation's ownership/retirement transfers; never republish, recheck as a fresh request or undo it. |
| Abort, not settled | Definite nonacceptance of resize, predecessor accepted snapshot/token/provenance retained. Finish reservation cleanup and derived admission, no successful-publication receipt. |
| Settled candidate/abort, reply lost | Preserve the corresponding definite accepted/rejected result; caller uncertainty is not permission to repeat. |

READY is published only after final authority/CAS/applicability checks and reserves
the exclusive VS ordering position until decision/settlement. Authority transfer,
configuration changes and assignment mutations cannot bypass it: they help abort/
settle first or keep the domain unavailable while fencing every admitted helper.
Candidate CAS additionally needs current enrolled helper rights and the complete
old-writer quiescence proof. Locator equality without those predicates is not
authority. READY/abort never count as disabled-state publication receipts in D05.
Only one physical back is allowed; a second growth
must fail resource/precondition admission until it can retire, never add a third
layer. Each committed session deadline updates a checked historical maximum via
atomic max after COMMITTED and before settlement/unlock; the intent retains that
deadline so interrupted settlement can complete the same monotone update. Growth
settles crossing transactions before freezing the back's retire_not_before watermark.
No retirement starts before now >= that historical maximum, even when all records
are suppressed/expired/replaced sooner. A proved-never-committed back is separate;
an empty scan is not such proof. Back retirement then closes acquisition and fences
crossing writers before checking remaining authority and detaching; guard drainage follows asynchronously.
No empty scan alone authorizes detachment. Stripe/intent/bitmap memory is charged
alongside tables, including retained old descriptors. Conformance must interrupt
each READY/write/COMMITTED/unlock boundary, collide same key across workers, expire
and reuse front, and race resize/retirement with back-hit copy. All are **NOT RUN**.

### API, ABI and installed clients

Keep module `l3b`, CLI `yanet-cli-l3b` and one new incompatible Gateway service.
Coordinate CLI, CP and dataplane migration. Use a separate protobuf package
and service version. Do not reuse tags or promise rolling ABI compatibility. Convert old input explicitly without a
second writer or hidden aliases. Attach state only after identity and ABI version
checks. If migration requires draining and recreation, document session loss.
The exact schema and migration matrix remain technical work.

The implementation inventory includes `modules/l3b/controlplane/l3bpb/v2/l3b.proto`,
`modules/l3b/controlplane/service_v2.go`, `modules/l3b/controlplane/module_publisher.go`,
`modules/l3b/controlplane/l3bshm/`, `modules/l3b/dataplane/`,
`objects/l3b/controlplane/l3bshm/` and `modules/l3b/cli/`.
Final versioned package/tags and shared layout require an explicit reviewed schema
and migration matrix; no implicit reuse of old tags, old mutation bypass, rolling
upgrade or transparent fallback is allowed. Record field presence, full-key and
incarnation representation, allocation/cursor widths and errors before codegen.

External common ACL precedes l3b. DSCP after l3b
has separate configuration and no shared atomic update. Shared-real conflicting
marks require a migration decision, not a silent prefix-policy conversion.

Every CLI change reaches the workspace membership, root Makefile selection and
Debian install manifest as well as the Rust command. Validate the installed package,
not just `cargo build`. Direct and CLI clients send one complete atomic vector;
uncertain mutation results use readback, never implicit retry or destructive recreate.

### Service groups

Service is a public API object distinct from VS and ModuleConfig. One Service
groups explicitly referenced member VSes, for example
TCP `192.0.2.1:80`, TCP `192.0.2.1:443` and TCP `192.0.2.2:80`. A VS belongs
to exactly one Service for its entire incarnation. Moving requires retirement, unlink,
delete and create, not an in-place parent change; sessions do not migrate.
Member schedulers, real pools, health and sessions remain independent.

F40/F41 and O18–O23 in the representation contract define identity,
readback, deletion and observation. O02–O05/O09–O12/O14/O16
operate on VSes, not Service groups.

D01 must prove create/delete enrollment ordering,
bounded retained memory and crash recovery of the one Service/token decision.
Include empty Services and readers retained after last-member deletion.
Each ModuleConfig confirms a membership revision and keeps the accepted VS set
until its next explicit update. The parent policy has an independent token.
Ordinary traffic fails closed before session lookup until a matching ACL
is available. A policy change preserves existing pins.
The ordinary packet path remains separate from Echo, ICMP
delivery and the external distributor's projected-service budget identity.

<a id="operator-acl-integration"></a>
#### Operator integration of Service

The adapter publishes one complete, versioned inventory to both operators.
For example, the following snapshot requests an empty parent:

```yaml
version: 1
parents: [{name: web, policy_ref: {source: local, key: ingress}}]
services: []
```

Configure `yanet-acl-operator` with the same `services` path, its own Gateway
identity, `interval`, `timeout` and a `rules` path. The ACL adapter replaces
that file atomically with a complete PolicySnapshot in ProtoJSON:

```json
{"complete":true,"policies":[{"policyRef":{"source":"local","key":"ingress"},"revision":"42","denyAll":true}]}
```

The ACL operator reconciles through Gateway and atomically records results
next to the snapshot in `<services>.acl`. A lost reply requires readback.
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

The L3B operator owns O18–O20 (Service creation, reference updates and
deletion), obtains the created parent incarnation and owns VS/reals/ModuleConfig,
health,table growth and final readiness. It retires, unlinks and deletes VSes before it
deletes an unwanted empty Service. O20's live-member prohibition does not solve
every new-intent race.

The l3b operator rereads desired snapshots on startup and reconciles CP readback.
O21/O22 are accepted state,not desired inventory. Source read failure is not an
empty set or deletion; cold start without publication waits.

l3b operator owns Q/H,hysteresis state,contributing ports/VS and final VIP readiness.
Monalive supplies check results,failure history and freshness; a legacy quorum
flag cannot replace operator calculation. Announcer/BIRD execute,not recalculate.
Formula,W composition and serving gates remain unchanged; scheduling weight
does not substitute for quorum weight. CP keeps authoritative health expiry and
effective publication; no operator health timer/active-state cache is added.

TCP `tcp` is common fallback for three classes,not a fourth state. At VS create/
full replacement resolve per-VS class → per-VS tcp → global class → global tcp
→60000ms. Global fields are in `l3b.policy.session_timeouts`,uint32 milliseconds;
absent/null inherits,explicit0 ends inheritance. Classes do not inherit each
other. Materialize defaults before candidate equality; keep existing deadlines.
Global-policy changes alone do not rewrite accepted VSes. Classifier,initial SYN
and udp/other rules remain as defined in the representation contract. Tests are
**NOT RUN**.

Automatic grow-only resizing is MVP scope: l3b operator observes VS tables and
initiates O14 through Gateway/CP with CAS/admission,no shrink,no growth while a
physical back exists. Each actual growth is at least ×2; initial default65536 is
configurable and each VS needs a finite configurable ceiling. Automatic growth
requests exactly ×2 and admits the peak with both tables present. The trigger,
thresholds, exact memory accounting and ceiling wire schema remain technical
work. O02 requires an explicit ceiling or deployment default. O03 requires the field.
This is not implicit dataplane growth or overflow-free service;
required-write failure remains a counted drop.

When a valid full `services.yaml` snapshot confirms VIP exclusion, block traffic
processing for that VIP and withdraw its route. The block covers ordinary traffic,
Echo replies and ICMP error delivery and fanout. Preserve other VIPs of the same
Service. A failed read or validation does not change the last decision. CP
publishes VIP admission covering every path, including external ICMP distribution.
Publish a planned block before
withdrawing the route. Emergency withdrawal does not wait for CP. Before activation, approve the maximum reader lag, record it in the verification
manifest together with its start event, and verify the cutoff on each affected path. Detection and propagation still need design.
Full historical BGP-agent-failure behavior is
not established here.

Follow the [operator overview](l3b-operator-overview.md) for reinstatement:
confirm local prerequisites before unblocking and confirm worker admission
before Ready and announcement.

In A → B → A, the two A intents have distinct generations, including across
restart. Snapshot formats, scope, generation
encoding and the recovery mechanism remain technical work. No age-only snapshot
TTL is selected. See the [overview and four scenarios](l3b-operator-overview.md).
These are target requirements, not evidence of delivered integration.

### WLC and counter arithmetic

Reuse `modules/l3b/internal/wlc/wlc.go` (#3125) for exact arithmetic after public
domain validation. At the implementation baseline Calculate maps both 0 and >100
to effective 10; it is not evidence of target F09 rejection. The public service and
CLI must reject >100 before it is used; direct helper callers need an explicit
precondition or checked wrapper decision. No product fix is included here.

The formula's max(1,ratio) is the historical MIN_RATIO=1.0 floor: before the
selector cap, adaptation never reduces the configured weight. At H the constant
100 is a selector/output cap, not a proved configured-input bound: configparser.cpp
accepts the supplied weight with a TODO maximum check, balancer.cpp sums full
effective/configured weights, and globalbase.cpp clamps selector state afterward.
l3b explicitly validates up to 16777215 and sums full eligible configured weights
before output capping. Restrict historical arithmetic comparisons to an explicitly
checked input domain (for example weights <=100); do not infer historical admission
from the cap or claim universal equivalence above it. Inputs >100 affect adaptive
scale and may change the C>=W branch. Do not cap inputs before summing W.

Sampling must establish complete required-worker participation, logical-session
authority/deduplication, observation times and coherent applicable input identity.
Physical ListSessions pages are not a WLC sample. #3320's sequential model is not a
production sampler or C ordering/lifetime proof. Specify construction/update/ties
and continuation with actual selected selector code before activation; equal output
needs active-selector provenance, not empty-patch success.

Observations follow the per-worker packet and byte counters in section 6 of
the main contract. Count a shared cell once.

### Deterministic selector and sampling construction (D02 proposal)

HASH encoding is specified independently of C struct padding/host endian. Start
raw reflected CRC32C with accumulator 0, polynomial 0x82f63b78, no final xor. Feed
one base IPv4 Protocol/IPv6 Next Header byte, source then destination address bytes
in network order (4+4 or 16+16), TCP/UDP source then destination port bytes unless
portless, then four little-endian bytes of validated metadata flowLabel. Echo is
handled by its separate packet path, not a scheduler input here. Use the resulting
unsigned 32-bit value modulo the nonempty logical selector length. This concretizes
the inspected historical `dataplane/metadata.cpp` calcHash plus
`worker.cpp:4059–4060` extension; it preserves the legacy little-endian metadata
convention without depending on host representation. HASH still emits contiguous
eligible weight runs in authored order; WRR retains its specified threshold builder.

At fresh packet ingress initialize flowLabel to 0, including recycled buffers.
Successful IPv6 decapsulation sets it to the removed outer header's low 20 bits;
IPv4 decapsulation preserves it, nested IPv6 decapsulation replaces it, and redirects/
clones preserve the lineage value. It is not overwritten merely by parsing the
current inner IPv6 header. Historical ordinary decap captures this label, but
`worker.cpp` early_decap at the historical pin removes IPv6 outer headers without
capturing it. Uniform capture in that early path is an explicit target difference,
not preserved historical placement; test ordinary and early decap separately.
baseline YANET2 `modules/decap/dataplane/dataplane.c:51–55` is one producer, not proof
that every ingress/clone initializes it. Audit every producer and reject unproved
metadata lineage before claiming compatibility. Golden vectors must independently
check byte stream and CRC for both families, extension headers, portless mixed
transport, nonzero removed-outer versus inner label, nested decap and recycled mbuf.

Use the historical [chash source](https://github.com/yanet-platform/chash/tree/187845fe9503d03822d9a8bf52a57e4c521682ed)
as the selected WLC algorithm reference, not a new quota/contiguous-run replacement.
The historical YANET1 gitlink pins this exact revision. Inspected `service.ipp`
calls initial Adjust from Make and never from Update; `config.hpp` sets L=1600*N,
100 side rings, 16 heads per weight and MT19937 seed 42. This is a required port
and adaptation, not a claim that current l3b implements it.

Make retains all configured bindings, including zero/ineligible members. Generate
100 MT19937 salts, build 8096-cell unweighted side rings, then generate L MT19937
cached values. Assign bit-reversed positions (ceil(log2(L)) bits, skipping >=L)
through successive side rings and rebalance after each 16*N assigned heads. Each
binding ends with 1600 head positions, of which initially 16*effective_weight
are enabled. Target deterministic map traversals use canonical full-key/incarnation
order instead of C++ unordered_map iteration; over/underfull lists use that order,
moving the last excess head to the first deficient binding. Canonical comparison
is unsigned lexicographic order of encoded identity bytes below. Incarnation bytes
are the protected real identifier, validated at 1..256 bytes before BE16 encoding,
not address-derived or process-local. Side-ring region ties
use that same identity order; equal-end regions retain its first identity. A sole
region ending at zero fills the side ring with its identity, never reads an empty
vector. This is an explicit safe boundary adaptation to unweighted.hpp.

Builder hash bytes are family byte 4/6, network-order address, port-presence byte,
BE16 port when present, BE16 incarnation length and incarnation bytes. Use chained
CRC32/IEEE (reflected 0xedb88320, initialize salt xor 0xffffffff, final xor
0xffffffff), not packet CRC32C. These canonical bytes and deterministic traversal
are target choices, not historical struct-memory or permanent cell-map compatibility.
Region end is hash modulo 8096; each interval up to its end uses that region's
identity and the final interval wraps to the identity of the first occupied
interval (a zero-ended region itself has no cells). Lookup uses the nearest
preceding enabled head with cyclic seam repair, as lookup.ipp.

Initial Adjust uses target=floor(requested_heads*L/total_requested_heads), low=
floor(9*target/10), high=floor(11*target/10), all exact widened arithmetic. In canonical
order perform one complete enable pass, then a separate complete disable pass,
not per-binding enable+disable. Enable next head while cells<low, disable last
enabled while >high, stopping at bounds and updating statistics at each step.
Update clones committed heads/enabled/requested/lookup/statistics. Skip a binding
whose requested count equals 16*new_weight even if Adjust changed enabled count;
reorder must not undo Adjust. Only changed requests generate a difference from
previous enabled prefix to new requested prefix. On order is authored binding
order then stored head-vector order. Apply on patches,
repair seam, then sorted off patches split around first on position, or the first
canonically ordered enabled head if only off changes exist. Do not call Adjust.
Preserve the full L-position/head continuation when all weights are zero, with
invalid lookup cells and public live length zero. All-zero Make initializes invalid
statistics to L; final-disable Update uses DisablingUpdate, never searches for a
surviving head. Zero→zero preserves continuation. Empty→nonempty Update enables
existing heads and fills their intervals, never calls Make. Membership change uses
Make; authored reorder is Update with stable full-key/incarnation identities.
No active state is rollback scratch; commit heap continuation only after proven
publication. Cold start rebuilds capped base. No bit-identical historical
placement, exact shares, restoration or churn bound is promised.
Adapt the pinned Lookup::Init statistics defect by counting the trailing interval:
N1/weight100 requires Stats[A]=1600, not the source's1599. After each completed
operation nonnegative statistics equal the full lookup histogram and sum to L,
including invalid cells. Interval arithmetic uses checked subtraction/addition,
never unsigned underflow. Reference recomputation counts every lookup cell.

Compact expected vectors: N=0 has no heads/lookup; N=1, A positive has lookup A×1600
regardless of side-ring salts; Update A→0 keeps all 1600 heads with public length0;
Update 0→A restores A×1600 without Make/Adjust. Failed publication at either change
preserves the preceding committed continuation. Multi-real reference vectors must
compare complete heads, enabled prefixes, lookup and statistics against the pinned
algorithm with the specified deterministic adaptations; this remains a mandatory
implementation gate, not passing evidence from a weight histogram.

Two-real reference vector uses authored A=192.0.2.1:80 and B=192.0.2.2:80, both
incarnation ASCII `i1`. Encoded keys are `04c000020101005000026931` and
`04c000020201005000026931`; L=3200, canonical numeric test IDs A=0/B=1,
invalid=0xffffffff. SHA-256 below hashes every cell as BE32 in lookup order;
head hashes use each identity's stored 1600 head positions as BE32 in vector order.
A heads: `1ab7051b9d429e6ca0ceaf3a650e808cdddb3356071c043ebd5bc682c1968da0`;
B heads: `49bf4e7965d29ef430d8491699504ed6ddafa6a6da697ee43645878003287446`.
They remain unchanged through this same-membership sequence.

| Operation, in order | Requested/enabled heads A,B | Actual cells A,B,invalid | Complete lookup SHA-256 |
| --- | --- | --- | --- |
| Make weights[1,2], initial Adjust | [16,32]/[16,32] | 1056,2144,0 | `175902b0469e93db07c4b740ddc8ae3f2ed56bc4fbb42eb0f49d32d891d6e61d` |
| Update unchanged[1,2] | Same | Same | Same |
| Update[0,2] | [0,32]/[0,32] | 0,3200,0 | `526af2849bb38bbe8df3f99db88f0380713f8596133fdcd119b9b01ee9fdc4f3` |
| Update[0,0] | [0,0]/[0,0] | 0,0,3200 | `251941c68a174d6106ddc3799a65356749e7aea97645c2788b7dadff643c4f71` |
| Update[1,0] | [16,0]/[16,0] | 3200,0,0 | `59ec91dcb7dc65b5f928091cb0e25c26729a0a4453ebe7d8244fc1ceae7d9712` |
| Update[1,2] | [16,32]/[16,32] | 1056,2144,0 | `175902b0469e93db07c4b740ddc8ae3f2ed56bc4fbb42eb0f49d32d891d6e61d` |

Offline reference arithmetic produced these proposed vectors, not product tests.
Side-ring unit oracles: regions(A,0),(B,5) yield B×8096; equal-end(A,5),(B,5)
retain A and yield A×8096; sole(A,0) safely yields A×8096. Requested-equality oracle:
given requested[A]=16 and enabled[A]=17 after Adjust, unchanged weight1/reorder
preserves enabled17, not16. Failed publication of any row preserves the preceding
committed heads/prefixes/lookup/statistics; subsequent Update starts there.

Packet-hash golden bytes/CRC: IPv4 TCP 192.0.2.1:12345→198.51.100.2:443, metadata0:
`06c0000201c6336402303901bb00000000` → `9fa1ee17`. IPv6 UDP
2001:db8::1:12345→[2001:db8::2]:53, metadata0x12345:
`1120010db800000000000000000000000120010db80000000000000000000000023039003545230100`
→ `a958a3f6`. Independent documentation arithmetic checked these values; product
conformance, including complete multi-real builder vectors, is **NOT RUN**.

For sampling, provision one bounded request/reply slot for each required worker
incarnation in the captured serving roster, including idle workers. A sample identity
binds owner epoch, VS incarnation, input generation, chain identity, exact roster
and a non-reused attempt serial. Serialize attempts per VS; do not issue the next
until all old request/reply slots are completed or their writers fenced. Slots use
REQUESTED/RUNNING/COMPLETE/CANCELED with that serial; cancel stops admission, not a
running writer. Late replies cannot overwrite a different serial. Adjudicate each
attempt once; a lost completion never repeats streak charging/reset. An empty
required roster is an unavailable sample, not a zero-total valid sample or modulo0.
Every worker services its request from the worker control loop even without RX.
With one layer, worker i scans physical slots i, i+worker_count, ... . During
resize, worker 0 scans the back layer before the front; the other workers
acknowledge the same generation with empty shards. This orders the scan against
promotion: a live key copied after its back slot was visited is already counted;
if suppression was observed, its replacement is still ahead of the cursor.
Never revive a suppressed back copy, even if the front has expired.

Validate the slot sequence across the key and value read. Retry an unstable
slot at most three times without restarting the cursor. For S physical slots
across both layers, the whole roster performs at most 4S candidate reads.
Reserve one shared set per VS: S immutable key slots and a 2S-entry index.
Each worker writes only its physical slots and atomically publishes their
one-based indexes. Resolve collisions by comparing full keys. Only the first
observation of a live, unsuppressed key can contribute to a real's count;
check the stored real identity and eligibility at observation time.
An incomplete scan, exhausted retry budget or chain change invalidates the
attempt. Observations need not share one instant. Pin the chain through
adjudication and reuse scratch only after all writers have finished or been fenced.
Return per-real counts, observation interval, identities and complete/failure
status. No partial reply, omitted worker or missing real is interpreted as zero.
Use exact integer counts: shard counts are bounded by admitted physical slots and
use a proved sufficient width; if that width cannot represent the admitted geometry,
reject geometry at attach, not a mathematically valid sample later. Aggregate and
calculate using big.Int. At adjudication recheck owner/input/roster/chain and all
complete replies, charge an invalid attempt once to that input generation or expose
unavailability if attribution is uncertain. A slow complete current scan remains
valid; cadence targets are not timeouts. Equal output confirms only the exact active
result/continuation under the existing final guards; failed activation never becomes
confirmation. Provision/measure scan scratch, per-worker service and full duration;
none is established by the sequential model or calculator tests.

Workers own their packet and byte pairs. Read each distinct current cell
once. Two workers with 5 and 7 packets contribute 12; two links to the same
cell with 5 packets contribute 5. The cell budget limits sampled values,
not traversal of the published topology. Gauge and session counts come
from sampled state, not event-counter differences.

### Observation fencing proposal

This proposal addresses repeated configuration content, without treating F39 or
a content revision as fencing. It requires owner/publisher approval and actual
publication and reader-lifetime proof before #2776.

1. The authoritative receiver owns an assignment activation identity. Every
   activation, including A→B→A, remove/re-add or assignment transfer, issues a
   fresh identity even when content is byte-identical. It binds actual instance,
   VS/real incarnations, configured source assignment and checker configuration.
   Identity issuance is recoverable, never returned to a pool and never wraps;
   exhaustion rejects activation before mutation. A restarted receiver unable to
   recover/fence issuance stays unavailable instead of resetting it.
2. An authorized source initializes a receiver-approved stream for that activation.
   The receiver records the sole current stream identity before accepting its
   complete view. Replacing it fences the old stream. Every message carries exact
   activation and stream identities plus sequence and immutable configuration
   context. An authenticated source name alone grants neither activation nor epoch.
3. The receiver checks current assignment/activation/stream under the same ordering
   as observation acceptance. Different content at a used sequence conflicts;
   duplicates never refresh age. A gap closes delta admission until complete-view
   resynchronization in a fresh stream. Sequence exhaustion also requires a fresh
   stream; no modulo comparison or reset under the same identity.
4. Reconnect cannot manufacture probe success. Only complete trustworthy checker
   history with unchanged proven continuity can preserve streak/eligibility.
   Stream identity is not that history. Configuration activation changes require
   an explicit history-transfer decision consistent with retries hysteresis; absent
   proof initializes unknown/unhealthy and streak zero.
5. Keep stale exclusion in current activation/stream authority and acceptance order,
   separately from the bounded per-message outcome cache. Evicting an outcome does
   not lower sequence or reopen an old stream. Recovery with lost ordering evidence
   fences the stream and requires fresh initialization, never replay.
6. Apply observation acceptance once, then publish through the same descriptor
   owner. The outcome names actual publication provenance or “superseded before
   publication”, never an invented generation. Publishing failure preserves active
   state but does not turn accepted input into a pre-accept rejection.

For a delayed `(activation=a1,stream=s1,seq=k)` from the first A, the later A uses
`a3 != a1`, so it rejects regardless of repeated revision/content/sequence. Within
one activation a delayed old stream fails current-stream equality. Within one
stream a repeat is duplicate/conflict, never fresh evidence. This argument depends
on non-reused issuance, authoritative final checks and fencing of obsolete receivers;
packet fields, process-local counters and opaque metadata do not establish them.

Required counterexamples: owner crashes around activation issuance/installation;
an old admitted validator resumes after stream replacement; source restart resets sequence;
configuration A→B→A occurs while a batch is prepared; real address/slot reused;
cache exhaustion/eviction; both initialization and ACK are lost. Every case must
retain prior valid publication or report unavailable/unknown without stale enable.

Freshness requires separately approved age evidence and numerical budgets. A
source monotonic timestamp cannot be compared directly with the receiver clock.
The concrete clock-domain mapping, error interval and resynchronization proof remain
open; any scheme must expire using the oldest permissible observation time and
remaining receiver-monotonic lifetime. Receipt, reconnect and heartbeat grant no
new probe lifetime. The fencing proposal does not solve clock trust by itself.

### Actual-hop trust and routing

**Selected health-expiry guarantee (D08):** logical expiry at the control plane does
not by itself stop a worker using an old published descriptor. Publication may
fail and adoption may lag. An announcement lease also does not reject traffic
already arriving at l3b. The selected requirement is a hard worker-enforced
cutoff at observation expiry; its implementation has not been proved or run.

The selected design boundary is descriptor-carried health and stream validity deadlines
in a proved dataplane-comparable clock domain, checked on both selection and pin
validation even when no replacement can publish. The earliest applicable required
checker/stream deadline bounds eligibility; expired evidence follows existing
invalid-pin disposition, never merely the selector's retained enabled bit. The
clock mapping must be conservative under uncertainty/restart; unverifiable mapping
cannot establish eligibility. Immutable stale descriptors may under-admit after
recovery but must not extend a deadline. This requires explicit packet-path,
status/counter, clock-domain and publisher integration proof before adoption.

**Concrete clock/age proposal for review (not yet approved):** do not use the
existing wall-clock helper as a monotonic proof. At the pinned implementation,
`lib/dataplane/time/clock.c:8–26` anchors TSC to CLOCK_REALTIME;
`dataplane/worker.c:395–403` samples it once per round, and
`lib/controlplane/agent/agent.c:135–168` returns the maximum last-published worker
time, not a fresh sample from each worker. None establishes the selected cutoff.
`lib/dataplane/config/zone.h:79–86` also records that the existing TSC clock is
initialized once without adjustment, allowing cumulative drift. Re-anchoring it
to BOOTTIME would need a separate bounded-error/suspend proof; it is not the
direct-kernel-read proposal below.

For the first correct implementation, use Linux CLOCK_BOOTTIME in the receiver
and enforcing workers within the same identified boot/time namespace. Read it
at the final eligibility check rather than using a cached round timestamp.
Deployment must enforce this domain before launch. A reboot or namespace
change requires a cold start. A clock read failure or unrepresentable
conversion does not authorize forwarding. Suspend
counts toward expiry. This intentionally chooses correctness before an optimized
TSC mapping; the cost must be measured before qualification, not assumed negligible.
Absolute deadlines are not re-armed at descriptor installation or worker restart:
delayed adoption cannot add the transport/install delay to their lifetime. This
proposal applies only to the owner and workers on one host in the same verified
clock domain. Monalive runs on that node in the same time namespace.
Remote probe sources are outside the MVP.

Monalive captures a fresh BOOTTIME anchor immediately before each probe and
binds it to the result, checker configuration and activation. Unchanged
successes need fresh evidence too. A heartbeat, later status poll or wall-clock
timestamp cannot replace the probe anchor. The owner checks the configured
assignment, activation and evidence before accepting observations.
The deployment must ensure the shared clock domain; RPC cannot prove it.

Represent deadlines in uint64 milliseconds with checked addition. Round the probe
anchor down and the enforcing current time up; account for clock-read/quantization
uncertainty conservatively. This may expire early but never grants an extra
millisecond by rounding. Exhaustion rejects before issuance; replay exclusion
survives outcome-cache eviction through activation/stream sequence authority.
An older descriptor retains its own earlier deadline and cannot be renewed by
new evidence without a new publication. Loss of clock/activation authority closes
admission until reinitialization; restoring wall-clock bytes does not restore it.

Capacity and age/stream budgets remain
deployment inputs. Also prove the eligibility check's packet commit boundary:
already-transferred packets are not recalled, while a preempted worker may not
reuse an old check for a later forwarding decision. A clock optimization must
preserve that boundary and an explicit conservative error bound.
Single-threaded execution does not itself exclude OS preemption. Round caching,
preemption and decision-to-TX batching must be treated separately; neither a
packet-check timestamp nor this proposal proves a wall-time wire-transmission
cutoff. Any residual forwarding window needs an explicit definition and approved
budget before a bounded TX claim can be made.

The control-plane-only alternative allowing stale forwarding until publication/
adoption is rejected. This selection does not promise instantaneous global adoption
of every administrative or health update: it specifically bounds evidence expiry.
Required vector: health expires while publication fails and an old worker keeps
processing pinned and new traffic; assert the approved cutoff semantics at the
worker, not just an unknown status or route withdrawal.

The Gateway applies platform RBAC to each RPC. A health RPC permission
covers every configured assignment, including assignments introduced later.
The receiver validates the assignment, activation and stream. It does not
authenticate the caller again or trust a forwarded identity header.
PrepareCreate covers every object kind. Grant Service and ACL mutations
separately. With no RBAC policy the Gateway allows all methods.

Run one control plane at a time. Stop its callers and drain all in-flight
work before releasing the mapping and starting a replacement. A dataplane
must be alive to process publication and worker handoff. Cancellation can
stop a caller waiting for a lock; a timeout alone does not release a
proposal already handed to the dataplane.

Bounded protocol state is provisioned per assigned checker, current activation and
current stream. Reserve initial-view validation space, one accepted-history slot,
one pending-disable coverage record and bounded result-cache slots before
acceptance; batch admission reserves the entire batch first. Retire obsolete stream
payloads only after admitted validators end, while current-identity/high-watermark
state continues fencing them. No per-historical-stream tombstone list is needed:
exact equality with the sole non-reused current identity rejects all older streams.
Eviction removes only reply detail, not acceptance/disable state. Capacity exhaustion
rejects without partial acceptance, sequence advance or lease renewal. Missing
recovery evidence fences the stream and initializes unknown; pending-disable records
remain attached to the surviving target until their exact publication settles.

Conditional BOOTTIME qualification has explicit pass predicates: the deployment
verifies the same boot and time namespace for owner, operator and workers
and rejects a mismatch before startup; read errors and checked-add overflow
fail closed; suspend/resume consumes age;
wall-clock jumps do not renew it; delayed descriptor adoption and worker restart
preserve absolute deadlines; every new-selection, pin-hit, OPS and reverse-delivery
path checks required deadlines at its forwarding decision. Packet preparation and
session reclassification precede the final fresh clock check; a preempted attempt
must repeat validation before a new decision. Define the decision as that completed
validation, not eventual NIC transmission: preemption after the decision does not
constitute a new decision or prove a TX bound. No wall-time decision-to-wire bound
is promised. Measure direct-read cost and full packet-path cost under the D06 target
matrix, with publication failing and idle/lagging workers, before admission. These
are required experiments, **NOT RUN**. They validate a conditional engineering
proposal only; they do not approve BOOTTIME as the selected clock source.

Health combines only trusted, current required checkers with administrative state;
required checkers aggregate AND. A real with an empty required-checker set is
health-ineligible even when administratively enabled.
Normal withdrawal follows required disabled publication; emergency withdrawal
and permit expiry do not await CP availability or successful disable publication.
The disable obligation remains. Recovery announcement follows
publication and scoped serving readiness. Independent announcement lease cannot
outlive health eligibility. An accepted intermediate health disable must reach a
successful disabled-state publication before recovery-enable publication for that
real/activation; a newer success cannot coalesce away the disable. This orders
publication, not all-worker adoption, and does not promise every worker observes
the intermediate state. Failed publication retains the obligation; the bounded
admission/recovery proof must preserve it without requiring unbounded history.

The selected removal rule is publish-before-removal: O03 removing an affected
real incarnation and O04 deleting its VS cannot accept until every accepted
disable obligation on those identities has a proven successful disabled-state
publication. Pending is FailedPrecondition after CAS/target checks; uncertain
authoritative obligation/settlement state is Unavailable. Reject the whole
operation without implicit waiting, queueing, destructive retry or partial removal.
The final structural check is serialized with observation acceptance/settlement;
obsolete validators cannot accept a disable after its target has been removed.
Structural removal, expiry and recreation are not terminal-discharge shortcuts.
After successful disabled publication, no all-worker adoption wait is added;
retained old-worker forwarding remains governed by the existing expiry/invalid-pin
rules. Failed publication may prevent removal indefinitely. The exact bounded
record/provenance, authority enrollment, crash recovery and retained-reader proof
remain engineering work, not solved merely by selecting this ordering.

### Required emergency VIP withdrawal

Health and publication/serving readiness are joint gates; successful RPC or old
Ready is insufficient.

On shared director failure, hang or restart, revoke permission for every
node prefix independently of the director. Confirm BIRD removal and export
before replacing all YANET pods. Block replacement writes to old storage.
Pair fresh dataplane storage with an empty operator runtime directory. Replay
the current snapshot from source and require full node readiness before
announcing. An operator-only restart keeps the directory and checkpoint.
There is no in-instance control-plane takeover.

The manual MVP checks local BIRD route removal and export views with `birdc`.
Peer observation is a separate lab check, not a prerequisite for the command.
Local views do not prove that BIRD sent a withdrawal or that a peer applied it.

Production integration requires withdrawal on Monalive,l3b operator or announcer crash/hang/restart,
and no reannouncement before confirmed withdrawal and fresh final readiness.
The selected BIRD `protocol monalive` must periodically request prefix confirmation
and independently remove unconfirmed routes. The announcer sends according to operator
Ready covering current health and l3b. Include-only does not provide
this guarantee; no separate watchdog process is mandatory. Fast restart before
expiry still requires incarnation fencing and confirmed withdraw→reannounce.

All timing is configurable: per-VS session TTL,clock uncertainty,health freshness/
liveness,Ready timeout/staleness,polling,hysteresis,lease,BIRD scan/check and BGP
hold. Effective settings are observable,owned in their respective contexts,not
all moved to VS or Monalive. Defaults are allowed; hidden hardcoding is not.
End-to-end withdrawal bounds include detection,BIRD checks and cleanup,not lease
alone. No historical timing example becomes a target default or proved bound.

Failure-injection acceptance(**NOT RUN**):

| Stimulus | Required outcome | Timing and recovery evidence |
| --- | --- | --- |
| Monalive crash/hang | Old health cannot renew; withdraw every managed VIP | Configured health/stream freshness and total bound; new trusted evidence before recovery |
| Operator crash/hang or RPC serving stale Ready | Announcer stops all managed confirmations; withdraw every managed VIP | Ready timeout/staleness and total bound; current l3b/health result |
| Announcer crash/hang with BIRD alive | BIRD independently removes all managed VIPs and exports withdrawal | Configured scan/check and measured cleanup bound,not BGP hold time |
| Fast restart of any of the three before expiry | Confirm withdrawal of current VIPs before reannouncement; retired VIPs drain independently | Incarnation,fencing,removal confirmation; TTL alone is no proof |
| Lost protocol requests/confirmations | Unconfirmed routes expire; datagram is not application ACK | Include BIRD cadence/application; unproved outcome blocks recovery |
| Delayed,duplicate,reordered confirmations across restart | Old messages cannot renew/restore withdrawn routes | Fence already-sent messages,not only live senders |
| CP unavailable or disable publication fails | Emergency withdrawal/expiry proceeds; disable obligation persists | Independent BIRD cleanup; recovery waits for publication/serving |
| BIRD/BGP-peer loss with GR/LLGR | Peer removes within agreed budget without unaccounted stale retention | Check hold separately; disable GR/LLGR for VIPs or include retention in bound; no stale restoration |

Capture stimulus and route removal at BIRD and peer,configuration revisions,
effective timings,all managed VIPs and fresh recovery gates. For failures and
fast restarts of the three managed components, include an unrelated BIRD route
and verify the l3b withdrawal leaves it untouched. Announcer state
alone proves neither BIRD nor peer application. The online barrier is confirmed
removal from the managed BIRD table and export to every dependent peer,ordered
before reannounce. BGP has no per-withdraw application ACK; peer capture is
qualification evidence,not an invented synchronous RPC.

## Lab, stand and qualification

Reuse the Lab/functional framework and versioned report formats. A scenario report
identifies source/build/config revisions, topology, actual instance/worker cohort,
run authorization, stimulus/capture points, selected-real evidence, clock domains,
reset result and owned-resource cleanup. A packet reaching any backend is not proof
that it reached the intended eligible real under the intended generation.

Exercise management races/restart, active traffic during structural updates and
resize, expiry and health flaps, session authority, every inner/outer
family and tunnel pair, Echo and ICMP/fanout, WLC validity/publication failures,
readback/adoption/counters and installed clients. Include sanitizer/race/functional
lanes where applicable. A narrow smoke does not qualify the full lifecycle.

Exploratory baselines may inform a proposed workload, but the qualification manifest
must be approved and versioned before its run: hardware/NUMA/NIC/software matrix,
VS/real distributions, offered traffic/protocol/payload mix, sessions/churn/updates,
warmup, repetitions/duration, invalid samples, uncertainty, metric units/boundaries,
aggregation/percentiles and numerical memory/throughput/loss/latency/convergence/
soak limits. The historical 10000-VS/100000-real envelope is not the current
target. Qualifying 100000 VS with 1000 reals on average requires separate registry,
ABI and pool capacity evidence; it does not raise the current cap of 2097151.
Do not select passing limits after seeing qualification results.

Every claimed target has an accountable owner, run permission and retained evidence.
Missing evidence is unqualified, not a zero. Zero observed mixed-generation,
partial-publication or last-valid-state violations is necessary but does not prove
zero failure probability. Launch aggregates compatibility, safety, package,
functional, integration, resource and performance evidence; performance alone
cannot produce the verdict.

## Remaining decisions and completion record

| ID | Supplied specification and remaining acceptance boundary | Owner boundary |
| --- | --- | --- |
| D01 | Concrete authority/block-claim/history/catalogue/bootstrap/guard and session-journal/suppression/helpable-resize constructions supplied, with crash predicates and Service parent rights. Required new primitives and ABI/attach migration are explicit; approved wire schema, implementation and executable cross-process proof remain downstream, not established by these documents. | #2725/#2728/#2719/#2736 |
| D02 | HASH bytes/CRC/metadata, pinned-source WLC builder/ties/statistics repair, bounded all-worker sampler and producer-counter arithmetic supplied with reference vectors. Port implementation, independent vector reproduction and runtime/timing qualification remain unverified. | #2764/#2765/#3121 |
| D03 | Ordinary checksum/UDP-length semantics selected; verify S5 IPv4-header checking, structural bounds, preservation, counter attribution and measured cost. | #2742 and packet owner |
| D04 | Activation/stream/history acceptance, Gateway method authorization and bounded retention supplied. Protocol approval, deployment principals/grants and implementation proof remain outstanding; remote proxy metadata is not certified principal delivery. | #2735/#2775 |
| D05 | Empty checker set ineligible and disable-before-recovery/removal selected; serialized history/publication/structural decisions, exact coverage receipts, retention and crash recovery specified. Implement and qualify without terminal-discharge shortcuts or all-worker adoption barriers; failed publication can block removal indefinitely. | Health/publisher owners |
| D06 | Numerical observation, stream, route and recovery budgets. Resource limits, workload, target profile and SLOs. | Deployment and qualification contributors prepare the manifest. The MVP owner approves it and separately authorizes each run. Verification remains independent. |
| D07 | Pinned scheduler/session sources, stated RFC boundaries and all17H/14N fixture-tree assertions reconciled with retained/deviating/external dispositions and source discrepancies. Bilingual parity and candidate-specific independent review are separate receipts; source inspection/fixture counts do not qualify target execution or every unrelated RFC/NAT subsystem. | Contract and compatibility reviewers |
| D08 | Hard worker expiry selected; conservative age/deadline provenance, conditional direct-BOOTTIME and pin/selection/failed-publication/restart/preemption validation specified. Clock choice remains unapproved; runtime experiments and numerical budgets are NOT RUN/unset, never inferred from the proposal. | Health, packet and publisher owners |

The candidate is not implementation-ready while dependent D01–D08 remain open.
Engineering choices must be resolved with evidence and specific proposals, not
relabelled as deployment inputs. Conversely deployment budgets, grants and approval
authority must not be invented by the implementer. An approval of this work plan
does not approve each unresolved contract or authorize production execution.

## Path to MVP completion

Status: owner decisions recorded 2026-11-11; implementation and qualification
have not started and everything below remains **NOT RUN**. This section records
deployment-decision inputs and sequencing; it does not approve any contract,
authorize production execution, or select passing limits after seeing results.

### Recorded owner decisions (D06/D08 inputs)

1. Scale: orientation 100000 VS with 1000 reals each on average, about 100
   million aggregate bindings per instance. The current registry limit
   (2097151) cannot hold that, so the owner selected a registry width
   increase. That raise is separate shared-struct/ABI engineering work, not
   part of this documentation iteration. A 27-bit width bounds the stated
   orientation with roughly one third headroom; exact width and pool geometry
   are implementation decisions.
2. Qualification environment: the owner-designated deployment hardware/software;
   the historical autotest suite is the regression base with
   the per-fixture dispositions of the D07 reconciliation. The SLO orientation, in the owner's words, is
   "be better than the historical deployment" (better-than); numeric memory, throughput,
   loss, latency, convergence and soak limits and percentiles are informed by
   exploratory baseline runs, which are not qualification evidence. Freeze
   these thresholds in the approved versioned manifest before the first
   qualification run. Do not revise them in response to qualification results.
   WLC targets stay as specified: configurable cadence (default 20 ms), 10–20 ms
   start interval, full recalculation at most 20 ms aiming toward 10 ms.
3. Observation budgets(D04) are configurable,never hardcoded. Attempt timeout is
   a checker setting(default500ms,operational target100ms). Observation maximum
   age,stream liveness,clock uncertainty and pending-disable retention keep the
   health/ModuleConfig and activation contexts; health owners set defaults.
   Route lease and Ready timeout/staleness belong to operator/announcer;scan/check
   to BIRD and hold time to BGP,not one ModuleConfig. Effective values are
   observable and combinations validated before announcement.
   Retention is a resource bound only: exhaustion
   rejects or reports Unavailable while preserving the obligation, never an
   expiry that discharges it. The observation maximum age binds to the
   activation's checker configuration context; changing it mid-stream is a
   new activation, not a live deadline extension.
4. Resource limits are instance-attach configuration with startup validation.
   Defaults derive from the declared service/VS/real geometry, are explicit
   and inspectable through status and logs, and exhaustion follows the named
   dispositions of the specification without silent shrinkage. Historical
   constant orders are orientation, not qualified capacity.
5. Clock policy (D08): suspend-inclusive accounting stays in force — the
   specification's deadline language is unchanged. CLOCK_BOOTTIME remains the
   selected first implementation, with the owner approving the clock choice
   only after the specified cost experiments. If performance evidence later
   reopens the question, any alternative requires its own proof against the
   same predicates, including suspend accounting.

### Stages to an MVP

| Stage | Content | Exit criterion | Depends on |
| --- | --- | --- | --- |
| S1 | Wire schema and API derived from the F/O tables | Approved schema proposal | — |
| S2 | D01 typed-handle publisher,pools and recovery | Design signoff,implementation and independently executed applicable cross-process/crash/reader proof from the authority/recovery construction,not merely a plan,before dependent enabled-real traffic | S1 |
| S3 | D02 pinned-source selector port, sampler and counters | Implementation plus an independently built reference run reproducing the multi-real head/lookup vectors | S1 |
| S4 | D03 S5 endpoint-check verification and packet-path cost | Measured report on the qualification environment | Implementation, bench access |
| S5 | D04/D05 observation protocol and publish-before-removal | Approved protocol, principals and grants, then implementation | S2 |
| S7 | D08 exploratory clock-cost experiments, starting with BOOTTIME | Measurements for the selected implementation and owner clock approval, not a qualification pass | S5 |
| S6 | Qualification against the approved manifest | Pass every applicable approved limit and criterion on the pinned candidate under the approved clock policy | S2–S5 and S7 clock decision |

The order is `S5 → S7 → S6`. S7 requires an approved protocol and separate
run authorization; it produces no numerical qualification verdict.
If the selected clock implementation differs from the tested one, even in the
same clock domain, update the affected S5 implementation and repeat its proofs,
including suspend. Under separate exploratory authorization, repeat D08/S7
direct-read and full packet-path cost experiments for that implementation. Cover
the D06 matrix, publication failure, and both idle and lagging workers. In the
S4 qualification environment, repeat the affected D03 endpoint checks and
packet-path cost measurements. One report may satisfy both stages only if it
documents coverage of both sets of conditions. S7 still gives no qualification verdict.
Approve the clock and versioned threshold manifest with the applicable evidence,
then authorize S6 separately. A run exceeding an applicable limit does not
pass S6. Approval, run authorization and verdict are distinct.

### Recorded open engineering forks

- Registry width and pool geometry for the raised cap (shared-struct/ABI work).
- Formal SLO numbers, informed by exploratory baseline runs and fixed before qualification.
- The MVP owner approves S1/S5, run authorization and release. Implementation
  coordination and independent verification remain separate from acceptance.
