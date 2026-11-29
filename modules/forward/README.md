# Forward

## Control plane

The control plane builds forward configurations in shared memory without
cgo. `controlplane/forwardshm` compiles a ruleset into what the dataplane
reads (`dataplane/config.h`): the module header, one target per rule with
its device, mode and counter, the device links, the core device and VLAN
classifier, and the l2, IPv4 and IPv6 filters packets are matched through.
The service attaches its agent natively, publishes and deletes
configurations through the native control plane and frees a replaced one
once no generation holds it.

A refused update reports its status; the first two refusals come before
anything is allocated:

| Request | Status |
| --- | --- |
| No rules, or an unknown mode | InvalidArgument |
| A module, target, counter or device name its field cannot hold whole | InvalidArgument |
| Agent memory exhausted | ResourceExhausted |

`GetMetrics` reads the rule counters of a configuration from one pinned
generation per configuration, as `forward_rule_packets` and
`forward_rule_bytes`.
