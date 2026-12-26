# Mirror

## Configuration

Use `ync mirror update --name edge rules.yaml` to replace the entire list.
The CLI and generic operator accept the same YAML or JSON document.
The name may be omitted. If present, it must agree with the command.
Use `ync mirror show --name edge` to export the configuration.

```yaml
name: edge
rules:
  - action: {target: port1, mode: OUT, counter: copies}
    devices: [{name: port0}]
    vlan_ranges: [{from: 0, to: 4095}]
    sources4: [192.0.2.0/24]
    destinations4: [0.0.0.0/0]
```

Supply at least one rule. The first matching rule counts the packet and
chooses whether to send a copy to the target device's input (`IN`, 1),
output (`OUT`, 2) or neither (`NONE`, 0). The original packet continues
along the chain. An empty counter name stays empty.

For an IP rule, supply both sources and destinations of the same family.
Lists accept host addresses, CIDRs and address/mask strings. IPv4 masks
must be contiguous. Each half of an IPv6 mask must be contiguous.

The [Mirror API](controlplane/mirrorfb/v1/mirror.fbs) uses FlatBuffers.
See the [client migration guide](../../docs/arch.md#upgrading-mirror-clients)
before upgrading.

## Control plane

The control plane builds mirror configurations in shared memory without
cgo. `controlplane/mirrorshm` compiles a ruleset into what the dataplane
reads (`dataplane/config.h`): the module header, one target per rule with
its device, mode and counter, the device links, and the l2, IPv4 and IPv6
classifiers and filters packets are matched through. The service attaches
its agent natively, publishes and deletes configurations through the native
control plane and frees a replaced one once no generation holds it.

The service checks rule structure and names before allocating shared memory.

| Request | Status |
| --- | --- |
| No rules, or an unknown mode | InvalidArgument |
| A module, target, counter or device name its field cannot hold whole | InvalidArgument |
| Agent memory exhausted | ResourceExhausted |
