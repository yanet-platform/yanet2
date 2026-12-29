# VXLAN module

Enable `modules.vxlan` in the control-plane bundle. Use the
[FlatBuffers service](controlplane/vxlanfb/v1/vxlan.fbs) to publish one named
configuration per direction. The module type in a chain is `vxlan`.

Use `ync vxlan update -n NAME FILE` with a YAML document containing the
settings below. Use `ync vxlan show -n NAME` to read them back.

For termination, set `encapsulate` to false, supply a 24-bit `vni` and a
nonzero `dst_port`, and leave the address fields empty. Direct only tunnel
traffic to this chain. The module drops malformed frames, fragments and
port or VNI mismatches. Subsequent stages see the inner Ethernet frame and
its parsed headers and hash.

For encapsulation, set `encapsulate` to true and supply the same tunnel
fields plus `src_mac`, `dst_mac`, `src_ip` and `dst_ip`. Both IP addresses
must be IPv4. The outer UDP source port derives from the inner flow hash.
Place the module before the forwarding stage that sends the outer packet.

## Select pipelines by inner flow

For a single pipeline, put termination first and process the inner frame
in the same chain. To split traffic by inner flow across several pipelines,
give the ingress port a single input pipeline with VXLAN termination
followed by [forward](../forward/README.md). For example, on a dedicated
tunnel port use this forwarding rule after termination.

```yaml
rules:
  - action: {target: tenant0, mode: IN}
    devices: [{name: port0}]
    vlan_ranges: [{from: 0, to: 4095}]
```

Create `tenant0` as a logical plain device with the weighted input
pipelines. Termination parses the inner frame and updates its hash.
The redirect consumes one hop of the packet's recirculation budget.
The target selects a pipeline using that hash. Match `tenant0` in
downstream device filters and direct egress to a backed output port.
