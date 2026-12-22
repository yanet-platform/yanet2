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

### Rule kinds and empty sets

Every rule must declare its kind. The first matching rule wins across all
three kinds. A condition outside the declared layers rejects the update.

| Kind | Conditions |
| --- | --- |
| `RULE_KIND_L2` | Device and VLAN, including IP and non-IP packets |
| `RULE_KIND_L3` | L2 plus a complete IPv4 or IPv6 source and destination pair |
| `RULE_KIND_L4` | L3 plus protocol alternatives, their header conditions and the fragment selector |

An empty set matches nothing. Only an empty device list matches every
device. Use VLANs `0–4095` for all VLANs, `0.0.0.0/0` or `::/0` for every
address in one family, and ports `0–65535` for all ports. Families are
independent. An IPv4 source and an IPv6 destination alone match nothing.

This example accepts TCP traffic to port 443 from one IPv4 subnet.

```yaml
rules:
  - kind: RULE_KIND_L4
    actions: [{kind: ACTION_KIND_PASS}]
    vlan_ranges: [{from: 0, to: 4095}]
    sources4: [10.0.0.0/8]
    destinations4: [0.0.0.0/0]
    proto_ranges: [{from: 1536, to: 1791}]
    src_port_ranges: [{from: 0, to: 65535}]
    dst_port_ranges: [{from: 443, to: 443}]
```

Before upgrading, declare the kind of every ACL rule and replace intended
wildcards with explicit ranges. Forward and Mirror also require explicit
VLAN coverage. Rebuild the dataplane, modules and control plane together
and restart them with fresh shared memory for ABI 76.

### Transport conditions

Binary gRPC clients can set `transports` on L4 rules in `ACLService.UpdateConfig`.
Leave `proto_ranges` empty when using `transports`. If both lists are empty,
an L4 rule matches nothing. L3 rules have no protocol filter.

A packet must satisfy one protocol alternative. TCP and UDP require both
port sets. Empty ports exclude those alternatives without excluding GRE,
IPIP or ICMP. To restrict a port, select the intended protocol explicitly.
A full protocol range also includes protocols without ports.

A rule selecting non-initial fragments explicitly checks the IP protocol
but ignores unavailable ports, TCP flags and ICMP types. An omitted ICMP
type filter accepts all types. An explicitly empty type list accepts none.

| Entries in `transports` | What they match |
| --- | --- |
| `udp {}` | Packets with a UDP header |
| `ip_protocol: 17` | UDP packets, including later fragments |
| `tcp { ack: true }`, `tcp { rst: true }` | TCP established (ACK or RST is set) |
| `any {}` as the only entry | Any IP protocol allowed by the other rule filters |

ICMP type filters match only ICMPv4 in IPv4 and ICMPv6 in IPv6. To deny
either protocol in the other IP family, match its protocol number without
a type filter.

`ShowConfig` returns equivalent `proto_ranges` so existing clients can edit and
save the rule. Use `proto_ranges` in HTTP JSON requests and in files imported
by the CLI or web editor.
