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

### Transport conditions

Binary gRPC clients can set `transports` on IP rules in `ACLService.UpdateConfig`.
Leave `proto_ranges` empty when using `transports`. A packet satisfies the
transport condition if it matches any listed entry.

| Entries in `transports` | What they match |
| --- | --- |
| `udp {}` | Packets with a UDP header |
| `ip_protocol: 17` | UDP packets, including later fragments |
| `tcp { ack: true }`, `tcp { rst: true }` | TCP established (ACK or RST is set) |
| `any {}` as the only entry | Any IP protocol allowed by the other rule filters |

With both lists empty and default fragment handling, the rule matches any IP
protocol if ports are unrestricted. If either port is restricted, it matches no packets.

ICMP type filters match only ICMPv4 in IPv4 and ICMPv6 in IPv6. To deny
either protocol in the other IP family, match its protocol number without
a type filter.

`ShowConfig` returns equivalent `proto_ranges` so existing clients can edit and
save the rule. Use `proto_ranges` in HTTP JSON requests and in files imported
by the CLI or web editor.
Upgrade the ACL service before deploying clients that send `transports`.
Older services ignore the field.
