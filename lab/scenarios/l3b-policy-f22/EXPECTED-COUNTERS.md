# F22 policy scene — wiring verdict, first missing call, exact expected counters

Date: 2026-11-24 (v3: coordinator #185 — destinations4 fixed to 192.0.2.0/24;
PCAP↔YAML classification re-verified programmatically; junction lifetime
split into Go-reader and cross-process legs). Scene:
`lab/scenarios/l3b-policy-f22/`. Contract pin: `9625ea3dd:docs/l3b-contract.md`
sections 13–16; native grammar pin ea506c95 (Rule.counter is the per-rule
tag; `Action { ActionKind kind }` carries no tag — COUNT increments the
rule's counter, verified against the pinned aclpb schema). Separate delta on
top of frozen r13; r13 unchanged.

## Wiring verdict: ABSENT at every layer (confirmed by the contract itself)

| Layer | Evidence |
|---|---|
| API | `modules/l3b/controlplane/l3bpb/v1/l3b.proto` — no Service object, no F22 binding; `CreateServiceRequest` carries `VirtualService` directly (line 121). CLI document loads the same message (`modules/l3b/cli/src/main.rs:640`). |
| Controlplane | No `policy`/`acl` reference in `modules/l3b/controlplane/*.go`. |
| Shared memory | `struct virtual_service` (`objects/l3b/api/l3b_virtual_service_object.h:183-218`) has no policy root pointer; `struct module_config` (`modules/l3b/dataplane/config.h:45`) has none either. |
| Dataplane | `l3b_virtual_service_process` (`modules/l3b/dataplane/process.h:1094`) evaluates the builtin per-VS source filter only; no ACL/policy invocation. |
| Contract | Section 13, verbatim: "The concrete cross-root guard representation, compiler call boundary, enrollment ordering and recovery proof remain D01 work, **not a claim of an implemented shared-policy API**." Section 14 (explicit-empty adapter): "This is not a claim that such an embedded callable API exists today." |

The existing `SourceFilterRule` (`l3b.proto:62-66`, `l3b_source_filter_matches`)
is the per-VS builtin net/port filter, not the F22 Service policy.

## Junction orientation (per coordinator #180/#185): existing v2 Publisher/retained policy, no v1 API addition

The lifetime pattern to reuse has TWO legs, both already in the tree:

1. **Go readers**: `managedService` + `retainedHandle`
   (`modules/l3b/controlplane/backend.go:143-230`) — published generations
   are retained allocations with `Admit`/`Release` leases under the view
   lock; `Replace` swaps the generation while destruction waits for admitted
   readers.
2. **Cross-process (dataplane) readers**: the shared-memory object free is
   generation-gated — `l3b_module_config_free` refuses with
   `ffi.ErrStillReferenced` while a live C configuration generation
   references the object (`modules/l3b/bindings/go/cl3b/bindings.go:58-84`),
   and the backend's `deferred` queue retries reclamation once Go readers
   AND C generations drain (backend.go:334-340).

Per #185: leg 1 alone does NOT prove the root's lifetime for a dataplane
reader in another process — the proof obligation is leg 2 (plus the
acquire/release discipline at the DP call site). The F22 policy root must
ride both legs: retained handle alongside the VS handle, and a
generation-gated free of the compiled policy allocation. This is exactly
the contract's shape ("A packet safely acquires and protects one complete
immutable Service policy revision", section 13) — and the per-root
cross-process proof remains D01 work, as the contract itself states. No new
v1 RPC is added; the desired snapshot (`service-s-f22.yaml`) is what the
retained publication carries.

## The first missing call (working packet path)

In `l3b_virtual_service_process` (`modules/l3b/dataplane/process.h`),
between the echo bypass and the builtin source filter, the ordinary-traffic
path needs the policy evaluation invocation (the exact insertion is marked
in process.h; the consumer runner `l3b_policy_apply` over the ACL module's
own `struct acl_target` is implemented in
`modules/l3b/dataplane/policy.h`):

    // l3b_acl_policy_match = the missing producer junction (exact
    // signature and lifetime invariant in
    // yanet2-extra/reviews/l3b-f22-policy-junction-handoff-2026-11-24.md).
    const struct policy_record *policy =
        ADDR_OF(&virtual_service->policy_root);
    if (policy != NULL &&
        !l3b_policy_apply(l3b_acl_policy_match(policy, packet),
                          packet, counters))
        return -1; // deny / COUNT-only / no-match

Semantics (pinned): ordered first-match; COUNT before a terminal action
counts packets and bytes; COUNT-only drops without continuing; no match
drops; counter identity is VS-incarnation scoped plus the rule's native
counter tag, resolved against protected per-VS contexts (sections 13-14).

Pre-requisites (in order, all missing today): the retained policy record
(the Publisher direction's `struct policy_record`/`native_policy_arena`)
compiled from the binding, reachable from `struct virtual_service`, and
the protected per-VS counter contexts. D01/OQ-8 proof obligations
(invocation safety, compiler/counter ownership, activation order,
protected lifetime) apply before implementation.

## Scene inputs (ready)

`service-s-f22.yaml` — one Service, identity (lab/policy-a/r1), two native
rules, two member VSes:

- rule[0] `c_shared`: sources4 [198.51.100.0/24], destinations4
  [192.0.2.0/24], TCP (packed 1536..1791), dst_port [80,443] (one inclusive
  range covering both member ports), actions [COUNT, PASS]. ONE tag counted
  in whichever member VS context matched the packet.
- rule[1] `c_deny`: unconditional native L2 catch-all, actions [DENY]. Tag
  required by the grammar even without COUNT; never increments.
- vs_http TCP 192.0.2.1:80 → real 10.111.0.1; vs_https TCP 192.0.2.1:443 →
  real 10.111.0.2.

Probes (all 60-byte deterministic fixtures, generator
`lab/scenarios/fixtures/generate.go` → `f22PolicyProbes`):

| Probe | Flow | Rule outcome | Probe expectation |
|---|---|---|---|
| http-allowed.pcap | 198.51.100.7:40000 → 192.0.2.1:80 SYN | rule[0] COUNT+PASS (vs_http ctx) | egress (real encap) |
| https-allowed.pcap | 198.51.100.8:40001 → 192.0.2.1:443 SYN | rule[0] COUNT+PASS (vs_https ctx) | egress (real encap) |
| https-allowed-2.pcap | 198.51.100.9:40002 → 192.0.2.1:443 SYN | rule[0] COUNT+PASS (vs_https ctx) | egress (real encap) |
| http-outsider.pcap | 203.0.113.9:40003 → 192.0.2.1:80 SYN | rule[0] source fails → catch-all DENY | drop |

## Exact expected counters (one manifest run, fresh baseline)

Module l3b_lab, chain default — generic counters:

- `rx` +4 packets / +240 bytes (4 × 60-byte probes).
- `tx` +3 packets / +282 bytes (P1, P2, P4 egress; 94 bytes each =
  14-byte Ethernet + 20-byte IPIP outer + 60-byte inner). Byte-exact egress
  fixtures exist (`expected-*.pcap`) because each real carries a /32 source
  network, pinning the outer source to the real address (outer_src =
  real_addr ^ (inner_src & ~mask), process.h `l3b_real_server_process`).
  Byte identity tx+drop=rx does NOT hold across encap (packets identity
  holds: 3+1=4); the same-path byte identity held in r13 only because
  hop-adjusted egress preserves size.
- `drop` +1 / +60 bytes (P3).

Per-VS object counters:

- vs_http `counter_incoming` +2 (P1, P3 — the destination classifier routes
  by VIP/port regardless of source).
- vs_https `counter_incoming` +2 (P2, P4).
- vs_http real[0] throughput +1 / +60 (P1 only; P3 never reaches
  scheduling).
- vs_https real[0] throughput +2 / +120 (P2, P4).

ACL rule counters — the isolation proof (VS-incarnation scoped + tag,
separate readback per context):

- `c_shared` in the **vs_http** context: **+1 packet / +60 bytes** (P1).
- `c_shared` in the **vs_https** context: **+2 packets / +120 bytes** (P2,
  P4).
- Same authored tag, two VS contexts, different nonzero deltas, read back
  separately — that is the coordinator's isolation requirement (#180).
- `c_deny` carries no COUNT action: never increments in either context.

Caveats pinned as owner questions, not spec blockers: head-only vs
full-frame byte accounting for ACL rule counters (same open question as the
r13 ledger).

## Executability

Blocked solely by the missing wiring above. The manifest's `create-service-s`
step is written in the O18/O19 desired-snapshot shape for the retained
publication and runs verbatim once the binding exists. Heavy QEMU run goes
to c4b/VPS per the routing directive; nothing local was executed beyond
fixture generation (deterministic, regenerated twice byte-identical).
