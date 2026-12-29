# Traffic generator module

Enable `modules.trafgen` in the control-plane bundle. Use the
[FlatBuffers service](controlplane/trafgenfb/v1/trafgen.fbs) to publish a
named `trafgen` configuration. Place it first in a plain device's input
chain and follow it with the processing and forwarding stages for the
generated packets. Incoming packets also pass through unchanged.

Each update replaces the full replay configuration. Concatenate raw Ethernet
frames in capture order in `data` and provide one byte count per frame in
`lengths`. Exclude PCAP file and record headers. The sum of lengths must
equal the data size. Each length must fit in 16 bits. Frames that fail to
parse or fit in a packet buffer are skipped.

The first scheduled invocation starts the clock. Each worker cycles through
the frames independently and receives an equal share of `rate_pps`. Set
the rate to zero to pause. Replacement restarts the cursors. Use a separate
named configuration per independent stream because placements of the same
configuration share a worker's cursor and budget.

To distribute generated frames among input pipelines, put the generator
in its own [pipeline before selection](../../devices/plain/README.md).
Otherwise generated frames continue in the current chain. Keep the device
when you need its PCAP upload RPCs.
