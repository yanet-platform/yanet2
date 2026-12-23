# ACL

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

A refused update reports its status; the first two refusals come before
anything is allocated:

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

The `modules.acl.classifier` setting selects both IP families at module
startup. The default `rfc` uses the existing join tables. To enable LPM,
set the field in the ACL module configuration and restart the control plane.

```yaml
modules:
  acl:
    instance_id: 0
    classifier: lpm
```

For each family the compiler orders fields by class count and packs the
class numbers into a key of at most 64 bits. A single-class field needs
no bits. The compiler builds byte-wide prefix pages directly from the
rule projections. Equal suffixes share pages. A prefix can terminate
early when every suffix selects the same rule.

The worker processes a batch one byte at a time. At publication the
module binds the selected handler to each execution context. Both modes
keep the earliest matching rule across the IP and L2 classifiers.

A key wider than 64 bits or a build exceeding the 1 GiB per-family
payload budget rejects the update. Go container overhead is additional.
The previous configuration remains active. To switch back, set
`classifier: rfc` and restart the control plane.

This change updates the private ACL shared-memory layout. On upgrade,
deploy matching binaries and restart the control plane and dataplane
together with fresh shared memory.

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
