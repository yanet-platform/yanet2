# VXLAN module

Enable `modules.vxlan` in the control-plane bundle. Use the
[FlatBuffers service](controlplane/vxlanfb/v1/vxlan.fbs) to publish one named
configuration per direction. The module type in a chain is `vxlan`.

For termination, set `encapsulate` to false, supply a 24-bit `vni` and a
nonzero `dst_port`, and leave the address fields empty. Direct only tunnel
traffic to this chain. The module drops malformed frames, fragments and
port or VNI mismatches. Subsequent stages see the inner Ethernet frame and
its parsed headers and hash.

For encapsulation, set `encapsulate` to true and supply the same tunnel
fields plus `src_mac`, `dst_mac`, `src_ip` and `dst_ip`. Both IP addresses
must be IPv4. The outer UDP source port derives from the inner flow hash.
Place the module before the forwarding stage that sends the outer packet.

To select among pipelines by the inner hash, bind a termination pipeline
[first on the plain device](../../devices/plain/README.md) with
`before_selection: true` and weight zero. Follow it with the weighted input
pipelines. An ordinary in-chain rewrite still runs after selection.
