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
for all ACLs of the service and both IP families. The default is `rfc`.
The dataplane binds the handler at publication. All three classifiers
preserve the first matching rule, its actions and counters.

```yaml
modules:
  acl:
    instance_id: 0
    classifier: lanes
```

- `rfc` materializes the intermediate joins.
- `dag` partitions candidates by device, protocol, ports and addresses.
  The graph shares identical pages and splits each address class into
  a page number and an eight-bit slot.
- `lanes` builds the same graph temporarily. It groups answer rows into
  up to 16 lanes. Two sources share a code in a lane exactly when every
  row in that lane gives them the same winning rule, including a miss.

For `lanes`, the device selects a service table at publication. The packet's
protocol and ports select a destination row. The destination selects an
answer row and a lane. The source code for that lane indexes the answer
row. The published configuration holds these four tables in one virtual
slice per family. Codes use 16 bits, or 32 bits if any lane in the family
distinguishes more than 65,536 sources.

Lanes packs the destination and answer tables independently when shared
runs save space. Each block of 32 entries records where the value changes
and points to the sequence of values. For example, `A A B` and `A B B`
share the sequence `A B`. The worker counts the changes up to the requested
entry to index that sequence. Offsets and rule numbers remain 32 bits.

Both graph modes use 32-bit address classes. Device, protocol and port
fields support up to 65,536 classes each. The dense service table can
grow with the product of distinct devices, protocol classes and port
classes. The control plane checks the combined uncompressed size against
the agent's available memory before allocating each table. Sharing runs
reduces the published size. The original tables must still fit at build
time.

Each family has a 1 GiB build budget for graph words, cache keys and
values, the initial rule indices, per-class lists of matching rules and
workspace proportional to the address class counts. Input rules and
their class sets, leaf classifiers, fixed-size scratch buffers, wildcard
lists and allocator overhead use additional memory.

A failed graph build rejects the update and leaves the previous
generation active. There is no automatic switch to RFC.

The shared ACL configuration layout has changed for all modes. Upgrade
and restart the control plane and dataplane together, then republish the
configuration.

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
