# Configuration snapshot and hardware-free replay

Two commands over the configuration a YANET gateway serves:

- `yanet-snapshot` captures the configuration of a running gateway over
  gRPC, replays a capture onto another gateway, and tells how a gateway
  differs from a capture.
- `yanet-replay` rebuilds a capture on the dataplane of this build, with
  no device, no hugepages and no privileges, serves it through the
  regular gateway, and sends a packet capture through it.

```bash
tools/yanet-snapshot.sh dump --endpoint grpc://[::1]:8080 --out ~/snapshots/fw3
tools/yanet-snapshot.sh restore --endpoint grpc://[::1]:8080 ~/snapshots/fw3
tools/yanet-snapshot.sh verify --endpoint grpc://[::1]:8080 ~/snapshots/fw3
tools/yanet-snapshot.sh show ~/snapshots/fw3

tools/yanet-replay.sh ~/snapshots/fw3 kni0-0.pcap --per-packet
tools/yanet-replay.sh ~/snapshots/fw3 kni0-0.pcap --bench -count 6
tools/yanet-replay.sh ~/snapshots/fw3 --serve 127.0.0.1:8080
```

## Build

Both wrapper scripts build their command and run it; the build cache of
Go keeps that short.

`yanet-snapshot` is plain Go. Run `make proto-go flatbuffers-go` once to
generate its Go bindings. It needs no dataplane build.

`yanet-replay` is a test of the tree: the dataplane runs on the harness
of the tests, in a helper process that only test code drives. The tree
has to be built once, and built again when its C layout changes:

```bash
meson setup build && make go-test-prepare
```

A benchmark measures the helper as it was built. One built without
optimizations, or with sanitizers, says nothing about a release build, and
the benchmark prints a warning beside its rows; measure on a tree
configured with `--buildtype=release`. `YANET_NATIVE_DATAPLANE` names
another helper binary in place of the one of the tree.

## Capture

The capture reads the instance description, which names every module,
config, function, pipeline, agent and device, and then reads every object
through the service of its type: module configurations, functions,
pipelines, devices, the frames and the rate of a traffic generator, fwstate
maps and rings.

```bash
tools/yanet-snapshot.sh dump --endpoint grpc://[::1]:8080 --out DIR [--compact] [--timeout 5m]
```

The endpoint takes `grpc://host:port`, `grpcs://host:port`, `unix:///path`
or a bare `host:port`, and is read from `YANET_ENDPOINT` when the flag is
left out. An authenticating gateway takes `--auth-token TOKEN` (or
`YANET_SNAPSHOT_TOKEN`) or `--auth-basic USER:PASSWORD`; TLS takes `--ca`,
`--cert` with `--key`, and `--server-name`.

A read that fails is recorded in the manifest in place of its file and the
capture goes on, so a config lost to a control plane restart does not cost
the rest; a listing that fails is recorded the same way. The command then
exits with 1 and `show` lists what is missing. `restore` and
`yanet-replay` list it too and refuse the snapshot when the miss is an
object of the configuration or a class of them, since the replay would
run another configuration than the captured one. The views of the devices
and the services are a record of the capture beside the instance
description: a missed one is listed and replayed past. The view of the
workers names the port a replay enters by, so a missed one counts.

Each module type uses the same contract for capture and replay. The
manifest records the source RPC and the path of each object. Protobuf
responses are saved as JSON after a round-trip check. For a FlatBuffers
module, the capture writes the verified response directly to a `.fb`
file. Loading verifies that file before replay starts. The `--compact`
option affects JSON only.

The full Inspect and Workers responses are stored as `instance.fb` and
`workers.fb`. Replay verifies each file on load. It uses the instance
registry, device bindings and memory limits, and reads the worker queue
assignments to select the ingress port. Recapture older snapshots that
contain `instance.json` or `workers.json`.

Function files store the complete binary read response. Replay checks
the name against the manifest and reuses the bytes for the update.
Recapture snapshots that contain JSON function files. Verification compares
chain order, weights and module references.

Replay verifies each pipeline Get response on load and sends it unchanged
as an Update request. Verification compares function references in order,
including duplicates. Recapture snapshots that contain `pipelines/*.json`.

The device and gateway registries are stored as `devices.fb` and `services.fb`
for inspection only. Replay uses `instance.fb` for registry order and
per-device files for configuration. Plain and VLAN devices store the
binary `ShowDevice` response. Replay combines the name from the manifest
with the captured pipeline bindings and, for VLAN devices, the VLAN ID.
For VXLAN the `GetDevice` response already contains the name, pipeline
bindings and tunnel settings. Replay checks the name against the manifest
and sends the verified bytes unchanged. Capture VXLAN devices before
restarting the control plane, which keeps tunnel settings in memory.
For Trafgen, capture both the `ShowConfig` and `ShowPackets` responses.
Replay reads the bindings from `instance.fb`, uploads the captured
frames in order and sets the rate last. Recapture snapshots containing
device or generator frame JSON files.

ACL, Blackhole, Forward, Mirror and UNRDUP store the binary `ShowConfig`
response. Replay checks the configuration name against the manifest and
sends the captured bytes unchanged to `UpdateConfig`. For UNRDUP, loading
also checks the source networks, peer addresses and endpoint ownership.
Verification compares the bytes exactly.
Recapture snapshots containing JSON files for these modules after
upgrading the gateway and tools together.

Decap, DSCP and NAT64 store binary `ShowConfig` responses. On load, replay
checks the prefix lengths, the DSCP marking mode and value, and the NAT64
mappings, prefix indices and MTUs. It builds one `UpdateConfig` request
per configuration using the name from the manifest. Repeated restores
reuse that request. Recapture snapshots containing `configs/decap/*.json`,
`configs/dscp/*.json` or `configs/nat64/*.json`.

For fwstate, replay checks the name, both map links, all timeouts, the
MTU and the sync destinations in each binary `ShowConfig` response.
It sends the captured bytes to `UpdateConfig` unchanged. An empty map
name explicitly removes any previous link for that family. Recapture
snapshots containing `configs/fwstate/*.json`.

Each fwstate map file stores the binary `GetMapStats` response. Replay
uses the name and kind from the manifest and the index size and extra
bucket count from the captured statistics. Live entries and NAT64 sessions
stay out of the snapshot. Recapture snapshots containing
`objects/fwstatemap/*.json` after upgrading the gateway and tools together.

Each ring file stores the binary `ShowRing` response. Replay checks the
name against the manifest and sends the capacity and publish batch to
`CreateRing` with `allow_existing` enabled. Captured packets and reader
positions stay out of the snapshot. Recapture snapshots containing
`objects/ring/*.json` with the upgraded gateway and tools.

For pdump, the binary `ShowConfig` response contains all capture settings.
Loading checks that every field is present and builds a single `SetConfig`
request using the name from the manifest. Restoring to a gateway applies
the ring binding, filter, mode, snapshot length and rate, including an
empty filter and a zero rate. Recapture snapshots containing
`configs/pdump/*.json`.

For route-mpls, the binary `ShowConfig` response is also a complete
`CreateConfig` request. Replay replaces the table, including an empty
one. Verification sorts by prefix and preserves the order of next hops
within each ECMP group. Recapture snapshots containing
`configs/route-mpls/*.json`.

For route, replay sends the full binary `ShowFIB` response as `UpdateFIB`.
The dump lists visible ranges in address order. As before, replay assigns
nexthop indices in order of first appearance. If this order differs from
the original update, ECMP members can change position and some flows can
move to another nexthop. Verification reports changes in range or ECMP
member order and compares direct hosts by address. A direct host that
shares a counter solely with a fully covered range loses that counter on
replay. Recapture snapshots containing
`configs/route/*.json`.

A snapshot has this layout:

```
instance.fb    devices.fb    services.fb  workers.fb  manifest.json
configs/acl/<name>.fb               configs/blackhole/<name>.fb
configs/decap/<name>.fb             configs/dscp/<name>.fb
configs/forward/<name>.fb           configs/fwstate/<name>.fb
configs/mirror/<name>.fb            configs/nat64/<name>.fb
configs/pdump/<name>.fb             configs/route-mpls/<name>.fb
configs/route/<name>.fb             configs/unrdup/<name>.fb
configs/<other module type>/<name>.json
functions/<name>.fb                 pipelines/<name>.fb
devices/plain/<name>.fb             devices/vlan/<name>.fb
devices/vxlan/<name>.fb             devices/trafgen/<name>.fb
frames/trafgen/<name>.fb
objects/fwstatemap/<name>.fb        objects/ring/<name>.fb
```

JSON documents use the field names declared in the proto, text for
addresses and networks, and names for enums. Default values are omitted.
You can edit these documents to create replay scenarios. Unknown members
fail the read.

A name with a byte a file name does not take, such as a slash, becomes an
underscore and carries a digest of itself; a name that already reads that
way carries one too, so no two objects share a file.

## Replay onto a gateway

```bash
tools/yanet-snapshot.sh restore [--endpoint ...] DIR [--skip maps,rings] [--only acl,forward] [--keep-going]
```

The passes run in the order the objects depend on each other: maps and
rings, then configs, functions, pipelines and devices. Every write brings
its object to the captured state, so a replay onto a gateway that already
serves the configuration changes nothing; an object the target holds and
the snapshot does not is left alone. A map or a ring the target holds
under a captured name is kept when it is the captured one and refused
when it differs, since configs link it. A ring an earlier control plane
left published is replaced instead, since the ring service manages only
the rings it created. A traffic generator takes its pipelines, then its
frames, then its rate; a generator the target loaded with frames where
the capture holds none is refused before anything of it is written, since
nothing empties it short of deleting its device.

With `--keep-going` a write that fails does not stop the replay: every
object is attempted and every failure is reported.

An object nothing in the tool writes is listed as not replayed, and the
command exits with 1: the gateway then holds another configuration than
the snapshot.

`verify` captures the gateway again and reports every difference, by
whole messages: a device, the frames and the rate of a generator, the
kind and the sizing of a map. An object a capture names, by the
registries or by the listing of its maps and rings, takes part whether
its read succeeded or not, and the prefixes of a config of multipoint
labels are compared whatever their order, the nexthops of each in theirs.
It exits with 1 when there is one.

## Replay without hardware

`yanet-replay` runs the dataplane on the shared harness of the tests
(`dataplane_ut`): the real modules, the real pipeline round, one worker.
Its control plane is the real gateway with the real module services of
this build, served in memory, so the snapshot is replayed the way a live
one is and every config compiles through the production code. Routes the
capture holds with no counter name on a nexthop are served with the
counters of nexthops turned off, as the captured gateway served them.

What stays out is the port itself. The replay follows the dataplane:

- A packet enters on a port, as a batch a worker polled does, and lands
  on the plain device of the port's name. `-ingress PORT` names the port;
  `auto`, the default, takes the port the captured workers poll.
- Any other device, a VLAN or a VXLAN one, is reached through a forward
  rule from a port and hands its traffic to a port the same way. A device
  that no port backs drops what its pipelines finish.
- An entry with no pipeline drops every packet it is handed.
- A device may not bind one pipeline as its input and as its output.

The ports of the harness are the plain devices of the capture; `-devices`
adds ports, for a capture of fewer ports than a scenario needs. An added
port binds no pipeline and is left out of the comparison with the
snapshot.

Without a snapshot the tool starts an empty dataplane of the module and
device types asked for and serves it until interrupted:

```bash
tools/yanet-replay.sh --serve 127.0.0.1:8080 -devices port0 -modules acl,forward,route -adapters plain,vlan
```

The regular clients and the Rust CLIs then configure it as they configure
a live one. No packet flows there: a pipeline round runs only when one of
the two passes below asks for it, so a served dataplane is for configuring
and for reading a configuration back. `-serve` serves a snapshot the same
way, beside the two passes. The address is bound before the tool creates
anything, and one that another server holds stops the tool: the tool
makes its own calls to the address it serves. It says it serves only once
every service of the gateway has registered, so a client that connects
after that meets a whole gateway.

### A capture in capture order

```bash
tools/yanet-replay.sh SNAPSHOT PCAP [--ingress PORT] [--per-packet] [--limit N] [--burst 32] [-out DIR] [-verify]
```

The capture is read from pcap and pcapng, Ethernet link type. The
sequential pass sends the packets in capture order, in rounds of the
frames of one port that lie within a millisecond of the capture and of
at most `-burst` packets, and moves the clock of the dataplane along the
capture timestamps, so a stateful module times its state out as it did
while the traffic was live. The report of the pass sorts the packets into
forwarded, dropped and retained ones with `-per-packet`, where every
packet is a round of its own; without it a round cannot tell which of its
packets a frame it put out came from, and it counts the frames it put out
and dropped. It writes into `-out`, the directory of the capture by
default:

- `<capture>.verdicts`: one character per packet with `-per-packet`,
  `P` forwarded, `D` dropped, `K` retained by a module beyond the round,
  `?` refused by the parser.
- `<capture>.counters`: the counters of every module after the pass.
- `<capture>.rulehits`: every counter the access control rules expanded,
  a counter and its packets per line, sorted by the counter, the form the
  rule hits of a replay are diffed in.

A traffic generator of the capture is stopped before the pass and the
report says so for each: the capture already holds what reached the port,
and a generator left running would send its frames beside those of the
capture.

`-verify` reads every replayed config back and compares it with the
snapshot by its whole message; without it the names and the device
bindings are compared. A difference fails the run. The configs the replay
could not serve are reported as not replayed and are not compared again.

### A benchmark over the capture

```bash
tools/yanet-replay.sh SNAPSHOT PCAP --bench [--batch 32] [--windows 64] [--reset auto|none|payload] \
    [-count 6] [-benchtime 1s]
```

The benchmark is a Go benchmark with one row per window of consecutive
packets; the windows spread evenly over the capture, so a window sees the
mix of flows, packet sizes and devices a worker saw at that moment. A row
holds the time of one pipeline round over the packets of its window and
the throughput of one worker that implies. The standard output holds the
rows alone and the report goes to the error output:

```bash
tools/yanet-replay.sh ~/snapshots/fw3 kni0-0.pcap --bench -count 6 > before.txt
# change the code and rebuild the tree
tools/yanet-replay.sh ~/snapshots/fw3 kni0-0.pcap --bench -count 6 > after.txt
benchstat before.txt after.txt
```

A packet the pipeline leaves changed has to be put back before the next
round, and that reset is part of the measured loop, so two measurements
compare only under the same reset. Whether the bytes of a frame are
restored is read off the configuration, unless `-reset` says otherwise; a
header boundary that a tag or an encapsulation moves is restored either
way. The row is named after the reset, so runs under different resets
are never laid side by side.

The rounds repeat the packets of their window, so a stateful module meets
the flows it has already seen: the number is of the steady state. The
loop of the harness has an overhead of its own, largest at small batches.
The traffic generators of the capture are stopped before the benchmark as
well, and the report says so.

### What a replay leaves out

- The module types pdump and l3b have no control plane in the replay:
  their configs are reported as not replayed and left out of the
  comparison. A pipeline that runs such a config fails the replay, since
  the dataplane refuses to bind a device to it: what the config does to
  the traffic cannot be reproduced. The rings the configs of the packet
  dump link are replayed on their own.
- One worker, and no receive or transmit of a real port: the numbers are
  of the pipeline round, not of a box.
- A fwstate map is created with the size the capture read; its worker
  count and stash size are the choices of the dataplane. The entries of
  the state tables have a read of their own and are not captured: they
  are what the traffic left, not the configuration.
- The control plane zone takes the size the capture implies; `-cp-memory`
  sets it. Its storage is anonymous and sparse, so a zone larger than the
  memory of the machine costs what the pages it uses hold.

## Tests

```bash
go test ./tools/yanetsnap/ ./tools/yanet-snapshot/
go test ./tools/yanet-replay/
```

The last needs the helper of the harness, as every dataplane test does.
The replay tests seed a stateful firewall of two VLANs through the
gateway, capture it, replay it onto a second dataplane and check that the
same capture meets the same verdicts and the same rule hits.

`Test_Replay_CaptureOrder` and `Benchmark_Replay_Windows` are the two
passes of the tool. They skip under the test run of the tree and take the
flags of the replay behind `go test` after `-args`:

```bash
go test ./tools/yanet-replay -run '^Test_Replay_CaptureOrder$' -v -args -snapshot ~/snapshots/fw3 -pcap kni0-0.pcap
go test ./tools/yanet-replay -run '^$' -bench '^Benchmark_Replay_Windows$' -args -snapshot ~/snapshots/fw3 -pcap kni0-0.pcap
```
