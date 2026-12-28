# Forward

## Configuration

The CLI and generic operator accept the same rule document. Use
`ync forward update --name edge rules.yaml` to replace the entire list.
The file can omit the name. If present, it must agree with the command.
The output of `ync forward show --name edge` can be loaded again.

```yaml
name: edge
rules:
  - action: {target: port1, mode: OUT}
    devices: [{name: port0}]
    vlan_ranges: [{from: 0, to: 4095}]
    sources4: [192.0.2.0/24]
    destinations4: [0.0.0.0/0]
```

Modes are `NONE` (0), `IN` (1) and `OUT` (2). An empty counter becomes
`to_` followed by the target. Each network list accepts host addresses,
CIDRs and address/mask strings. IPv4 masks must be contiguous. Each
64-bit half of an IPv6 mask must be contiguous independently.

The [Forward API](controlplane/forwardfb/v1/forward.fbs) uses FlatBuffers.
See the [client migration guide](../../docs/arch.md#upgrading-forward-clients)
before upgrading.

## Control plane

The control plane builds forward configurations in shared memory without
cgo. `controlplane/forwardshm` compiles a ruleset into what the dataplane
reads (`dataplane/config.h`): the module header, one target per rule with
its device, mode and counter, the device links, the core device and VLAN
classifier, and the l2, IPv4 and IPv6 filters packets are matched through.
The builder selects a packet path for each device class. Workers on the
same class share that decision, even when another device using the same
rules needs different lookups. A rule update rebuilds the choices.
First-match priority and per-rule accounting apply on every path.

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
