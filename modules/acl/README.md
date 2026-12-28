# ACL

## Upgrading the ACL service

The five configuration and rule counter RPCs now use
`modules.acl.controlplane.aclfb.v1.ACLService` and
[acl.fbs](controlplane/aclfb/v1/acl.fbs). Send `application/grpc+flatbuffers`
over gRPC or `application/flatbuffers` through the HTTP gateway.
The former protobuf RPCs and HTTP JSON requests are no longer accepted.
The two metrics RPCs now use `modules.acl.controlplane.aclfb.v1.MetricsService`
and [metrics.fbs](controlplane/aclfb/v1/metrics.fbs). Upgrade metrics collectors
with the service and switch both methods to the [shared FlatBuffers
contract](../../docs/metrics.md#upgrading-metrics-clients).

1. Save the desired rules with the current CLI before upgrading. Keep the
   old binaries and snapshots together for rollback.
2. Upgrade the control plane, gateway, CLI, web UI, generic operator,
   snapshot tools and external rule publishers together. Change any method
   names in access policies and operator targets from `aclpb` to `aclfb`.
   The generic operator bundles the new schema. Remove an old ACL descriptor
   set and use the schema's YAML spelling, for example
   `rules: [{kind: L2, actions: [{kind: Deny}]}]`.
3. Reapply the saved rules through the CLI. Its YAML and JSON document
   formats are unchanged. Check the rules and counters, then take a new
   [snapshot](../../tools/README.md). ACL snapshot files now end in `.fb`.
   To roll back, restore the previous set of binaries and its saved configuration.

## Control plane

The control plane builds ACL configurations in shared memory without cgo.
`controlplane/aclshm` compiles a ruleset into what the dataplane reads
(`dataplane/config.h`): the module header and its counters, one target per
rule with its actions and counter, the device links, the fwstate map links,
and the l2, IPv4 and IPv6 classifiers and filters packets are matched
through. The service attaches its agent natively, publishes and deletes
configurations through the native control plane and frees a replaced one
once no generation holds it.

A configuration links the fwstate maps by type (`fwstate_map_v4`,
`fwstate_map_v6`) and name only. Each publication resolves the links against
its generation, whichever agent published the maps, so a map the fwstate
service replaces under the same name takes over at the next publication.

The service validates rule limits and names before allocating shared memory.
A refused update leaves the last published configuration active.

| Request | Status |
| --- | --- |
| More than 8 actions in a rule, or an unknown action kind | InvalidArgument |
| A module, counter, device or map name its field cannot hold whole | InvalidArgument |
| A rule the classifier cannot take | InvalidArgument |
| Agent memory exhausted | ResourceExhausted |
| A linked map no generation publishes | FailedPrecondition |

Metrics and rule counters are read from one pinned generation per scrape.
`GetMetrics` exports the counters every configuration registers, as
`acl_<counter>_packets` and `acl_<counter>_bytes` (`acl_no_match`,
`acl_action_allow`, `acl_action_deny`, `acl_action_check_pass`,
`acl_action_check_miss`, `acl_action_create_state`, `acl_action_invalid`,
`acl_action_non_term`, `acl_sync_sent`), `acl_sync_overflow_records`, the
module's `rx`, `tx`, `drop` and `reschedule` totals, and
the compile time and rule counts of each configuration. `GetMetricsRules`
and `GetRulesCounters` serve the per-rule counters.

### Classifier

The control plane setting `modules.acl.classifier` selects one classifier
for all ACLs of the service and both IP families. It defaults to `rfc`.
Set it to `dag` for a paged decision graph or `fieldmark` for a graph
with packed destination transitions.

```yaml
modules:
  acl:
    instance_id: 0
    classifier: dag
```

All classifiers return the first matching rule. `rfc` materializes the
intermediate joins. `dag` compiles the answers into a graph for each IP
family. The dataplane binds the packet handler when it publishes the
configuration.

The graph has four logical steps. The device, protocol and source port
select a row of destination ports. Each port selects a row of destination
addresses. Each destination selects a row of source addresses. The source
address selects the original rule index or a miss.

One rule can contribute several alternatives. For example, an ICMP type
and a TCP port can lead to the same rule. At the destination port and
destination address steps, the compiler computes the wildcard answer
once per row. It combines that answer with each class-specific answer
by taking the earlier rule for every remaining combination of fields.
Identical pages are stored once.

Address classes use 32-bit indices. Each paged address lookup selects a page
with the upper bits and a slot with the low byte. Device, protocol and
port fields support up to 65,536 classes each.

`fieldmark` groups destination classes. Within a group, two port rows
receive the same rank exactly when they select the same source row for
every destination in the group. A destination tag selects a field of a
128-bit port mark. Adding that field's rank to the tag's column offset
selects the source row. A constant group needs no bits. Combining groups
can always reduce the number of fields to one, at the cost of more cells.

The graph header and action records changed. Restart the control plane
and dataplane together with a fresh shared memory zone when upgrading.

For IPv6, `fieldmark` compiles the address intervals into two sparse
byte trees. Each edge contributes an XOR difference. If the selected
slot belongs to another row, the accumulated value is the exact default
for this address. The destination tree yields its tag directly. A uniform
source row returns a rule or a miss immediately. Other rows use the
source tree and either shared pages of 64 rule indices or a sparse
table of exceptions.

The compiler groups source rows and gives two sources the same rank
within a group if they have the same winner in every row of that group.
Each source has room for 32 ranks of 16 bits each. A destination cell
selects a rank and supplies a default rule and a row offset. The worker
adds the rank to the offset and accepts the resulting slot only if its
tag matches the rank. Every row has a distinct offset, so a matching
slot belongs to that row. Both defaults and exceptions can be misses.

The compiler keeps pages if the ranks or tagged answers would overflow,
the packing search exceeds its budget or the result would take more
space. This choice applies to the whole IPv6 graph.

All three classifiers use the same eight-byte action record. It holds
the counter index and up to eight actions in execution order.

Neither IPv6 tree needs a table joining address halves. The control
plane still computes their joint partition. Independent prefixes in
each half can produce a quadratic number of runs during compilation.

Each family has a 4 GiB build budget for graph words, cache entries,
group indices, class set complements, candidate lists and workspace
proportional to the address class counts. Input rules and their class
sets, leaf classifiers, fixed-size scratch buffers and allocator overhead
use additional memory.

A failed graph build rejects the update and leaves the previous
generation active. There is no automatic switch to RFC.

### Rule kinds and empty sets

Every rule must declare its kind. The first matching rule wins across all
three kinds. A condition outside the declared layers rejects the update.

| Kind | Conditions |
| --- | --- |
| `RULE_KIND_L2` | Device, including IP and non-IP packets |
| `RULE_KIND_L3` | Device, IP address pair, IP protocol numbers and optional fragment offset |
| `RULE_KIND_L4` | Device, IP address pair and typed transport headers with ports for TCP and UDP |

An empty device list selects every device. For each IP family, specify both
sources and destinations. Use `0.0.0.0/0` or `::/0` for an unrestricted side.

### L3 protocol and fragment matching

`proto_ranges` contains inclusive IP protocol numbers from 0 through 255.
Use `[{from: 0, to: 255}]` for all IP protocols. An empty set matches nothing.
Omit `fragment` or use kind 0 for any offset. Kind 1 selects unfragmented
packets and first fragments. Kind 2 selects non-initial fragments.

This rule allows non-initial IPv4 fragments carrying protocol number 6.
It needs no TCP header.

```yaml
rules:
  - kind: RULE_KIND_L3
    sources4: [0.0.0.0/0]
    destinations4: [0.0.0.0/0]
    proto_ranges: [{from: 6, to: 6}]
    fragment: {kind: 2}
    actions: [{kind: ACTION_KIND_PASS}]
```

### L4 transport conditions

Each entry in `transports` selects one header. The compiler derives the IP
protocol from that header. Alternatives are combined with OR. An empty list
matches nothing. A matching packet must carry the header at offset zero,
even when both port sets cover every port.

```yaml
rules:
  - kind: RULE_KIND_L4
    sources4: [10.0.0.0/8]
    destinations4: [0.0.0.0/0]
    transports:
      - tcp: {syn: true, ack: false}
      - udp: {}
      - icmp: {types: {values: [8]}}
    src_port_ranges: [{from: 0, to: 65535}]
    dst_port_ranges: [{from: 443, to: 443}]
    actions: [{kind: ACTION_KIND_PASS}]
```

TCP and UDP share the two port sets. An empty side excludes both.
TCP flags set to `true` must be set, flags set to `false` must be clear,
and omitted flags are unrestricted. ICMP and ICMPv6 ignore ports.
Use `icmp: {}` or `icmpv6: {}` for all types. An explicit empty
`types.values` list matches none.

When migrating a packed protocol range, use L3 for a protocol number alone
and L4 for TCP flags, ports or ICMP types. Split alternatives across
adjacent rules if they need different layers. `ShowConfig` preserves
typed conditions for editing and resubmission.
