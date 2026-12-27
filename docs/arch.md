# YANET architecture

The Go control plane publishes configuration through shared memory. The C
dataplane forwards packets on DPDK workers without calling the control plane.
If the control plane stops, workers keep using the last published configuration.

```mermaid
flowchart LR
    cli[CLI and operators] -->|gRPC| gw[Gateway]
    web[Web UI] -->|HTTP| gw
    gw --> services[Control plane services]
    services --> memory[(Shared memory)]
    memory -.-> workers[DPDK workers]
    rx[RX queues] --> workers --> tx[TX queues]
```

The gateway applies the access policy and dispatches RPCs. It serves
built-in APIs for functions, pipelines and counters, and routes calls to
module and device services. [External services](../controlplane/ynfb/v1/gateway.fbs)
renew their registration periodically. In-process services register once.
External services and gRPC clients must use `application/grpc+flatbuffers`.
The gateway forwards RPC payloads unchanged,
although compression may change between hops. The service receiving a call
verifies and decodes its FlatBuffer. HTTP clients continue to use
`application/flatbuffers`.

## Upgrading the gateway registry

Upgrade the gateway, operators, CLI and snapshot tools together. Replace
`controlplane.ynpb.v1.Gateway` with `controlplane.ynfb.v1.Gateway` in
custom clients and permission rules, including the `Register/UnsafeEndpoint`
grant for Unix sockets. Both `Register` and `ListServices` require
`application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP. The old service name is no longer registered.

Run `ync gateway list` to check registrations. Heartbeats update the last
seen time of external services. A changed endpoint replaces the old one.
`ync ready` and `ync metrics` use the same registry for discovery.

## Upgrading authentication clients

Upgrade the gateway and `ync auth whoami` together. In clients and access
policies, change the service name from `controlplane.ynpb.v1.AuthService`
to `controlplane.ynfb.v1.AuthService`. The old path is no longer served.

[`IntrospectToken`](../controlplane/ynfb/v1/auth.fbs) requires
`application/grpc+flatbuffers` over gRPC and `application/flatbuffers` over
HTTP. An empty token asks the gateway to identify the caller from the
request metadata or client certificate.

## Upgrading logging clients

Upgrade the control plane and `ync common logging` together. Replace
`controlplane.ynpb.v1.Logging` with `controlplane.ynfb.v1.Logging` in
custom clients and permission rules. The old service name is no longer
registered. Both [`UpdateLevel` and `GetLevel`](../controlplane/ynfb/v1/logging.fbs)
require `application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP.

Run `ync common logging show` to check the current level. The wire values
remain `DEBUG = -1`, `INFO = 0`, `WARN = 3` and `ERROR = 4`. Omitting the
level in an update selects `INFO`.

## Upgrading inspection clients

Upgrade the control plane, CLI, web UI and snapshot tools together.
In access policies and external clients, replace
`controlplane.ynpb.v1.InspectService` with `controlplane.ynfb.v1.InspectService`.
The [Inspect RPC](../controlplane/ynfb/v1/inspect.fbs) requires
`application/grpc+flatbuffers` over gRPC and `application/flatbuffers` over HTTP.
Use `ync inspect --memory` to check the configuration and allocator statistics.

Capture a new [snapshot](../tools/README.md) before replay. The updated
tools read the full binary response from `instance.fb`. For rollback, keep
the previous snapshots with their matching tools.

## Upgrading memory clients

Upgrade the control plane and `ync common memory` together. In custom clients
and access policies, replace `controlplane.ynpb.v1.MemoryService` with
`controlplane.ynfb.v1.MemoryService`. The old service name is no longer
registered. Both [`ListArenas` and `ExtendAgent`](../controlplane/ynfb/v1/memory.fbs)
require `application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP.

Run `ync common memory list` to check the live limit before retrying a timed-out
extension. Each successful call adds the requested bytes, rounded up to a
multiple of eight.

## Upgrading counter clients

Upgrade the control plane, CLI, web UI and snapshot tools together. Replace
`controlplane.ynpb.v1.CountersService` with `controlplane.ynfb.v1.CountersService`
in external clients and access policies. The old service name is no longer
registered. [ByTags, Workers and Ports](../controlplane/ynfb/v1/counters.fbs)
require `application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP.

Run `ync counters`, `ync counters workers` and `ync counters ports` to check
the three reads. Recapture [snapshots](../tools/README.md) that contain
`workers.json` before replay. Keep the old snapshots and tools for rollback.

## Upgrading function clients

Upgrade the control plane, generic and route operators, CLI, web UI and
snapshot tools together. Replace `controlplane.ynpb.v1.FunctionService`
with `controlplane.ynfb.v1.FunctionService` in clients and access policies.
[All four methods](../controlplane/ynfb/v1/function.fbs) require
`application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP. Existing operator YAML and CLI arguments stay the same.

Run `ync function list` and `ync function show --name <name>` to check the
chains and weights. Capture a new [snapshot](../tools/README.md) before
replay. Keep previous snapshots with their matching tools for rollback.

## Upgrading pipeline clients

Upgrade the control plane, pipeline operator, CLI, web UI and snapshot
tools together. In clients and access policies, replace
`controlplane.ynpb.v1.PipelineService` with `controlplane.ynfb.v1.PipelineService`.
[List, Get, Update and Delete](../controlplane/ynfb/v1/pipeline.fbs)
require `application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP. The operator now registers
`operators.pipeline.operatorfb.v1.PipelineOperatorService` in place of
`operators.pipeline.operatorpb.v1.PipelineOperatorService`. It still has
no RPC methods.

Check the upgrade with `ync pipeline list` and `ync pipeline show --name NAME`.
The operator YAML format is unchanged. Recapture [snapshots](../tools/README.md)
that contain `pipelines/*.json` before replay. Keep the old snapshots and tools
for rollback.

## Upgrading device registry clients

Upgrade the control plane, CLI, web UI and snapshot tools together.
In clients and access policies, replace `controlplane.ynpb.v1.DeviceService`
with `controlplane.ynfb.v1.DeviceService`.
[List and Delete](../controlplane/ynfb/v1/device.fbs) require
`application/grpc+flatbuffers` over gRPC and `application/flatbuffers` over HTTP.

Run `ync device list` to check the registry indices and names. New
[snapshots](../tools/README.md) store the listing in `devices.fb` for
inspection. Keep previous snapshots with their matching tools for rollback.

## Upgrading device clients

Upgrade the adapters, gateway, pipeline and generic operators, CLI,
web UI and snapshot tools together. Replace the service names in clients,
access policies and generic operator method paths.

| Adapter | Previous service | Current service |
| --- | --- | --- |
| [Plain](../devices/plain/controlplane/plainfb/v1/plain.fbs) | `devices.plain.controlplane.plainpb.v1.DevicePlainService` | `devices.plain.controlplane.plainfb.v1.DevicePlainService` |
| [VLAN](../devices/vlan/controlplane/vlanfb/v1/vlan.fbs) | `devices.vlan.controlplane.vlanpb.v1.DeviceVlanService` | `devices.vlan.controlplane.vlanfb.v1.DeviceVlanService` |
| [VXLAN](../devices/vxlan/controlplane/vxlanfb/v1/vxlan.fbs) | `devices.vxlan.controlplane.vxlanpb.v1.DeviceVxlanService` | `devices.vxlan.controlplane.vxlanfb.v1.DeviceVxlanService` |
| [Trafgen](../devices/trafgen/controlplane/trafgenfb/v1/trafgen.fbs) | `devices.trafgen.controlplane.trafgenpb.v1.TrafgenService` | `devices.trafgen.controlplane.trafgenfb.v1.TrafgenService` |

These adapters use `application/grpc+flatbuffers` over gRPC and
`application/flatbuffers` over HTTP. The web editor needs `ShowDevice`
permission to read the VLAN ID and `GetDevice` to read VXLAN settings.
The generic operator includes all four device schemas. For Trafgen,
allow `ShowConfig` and `ShowPackets` to inspect a capture. Grant
`UpdateDevice`, `UploadPcap` and `SetRate` independently to edit bindings,
replace frames and change the rate. HTTP uploads carry raw PCAP bytes
inside the FlatBuffer. In generic operator YAML supply `pcap` as a
sequence of bytes.

Check both directions with `ync device plain show NAME` and verify the
VLAN ID with `ync device vlan show NAME`. Read tunnel settings with
`ync device vxlan get NAME`. A restarted control plane returns `NotFound`
until the tunnel is configured again. Recapture [snapshots](../tools/README.md)
containing device or generator frame JSON files.
Keep the previous clients, gateway and snapshots together for rollback.

## Upgrading Blackhole clients

Upgrade the control plane, gateway, generic operator, CLI and snapshot
tools together. In client code, access policies and generic operator
method paths, replace `modules.blackhole.controlplane.blackholepb.v1.BlackholeService`
with `modules.blackhole.controlplane.blackholefb.v1.BlackholeService`.
[All four methods](../modules/blackhole/controlplane/blackholefb/v1/blackhole.fbs)
require `application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP. The generic operator includes the schema.

Run `ync blackhole list` and `ync blackhole show --name <name>` to check
the published configurations. Recapture [snapshots](../tools/README.md)
that contain `configs/blackhole/*.json`. Keep the old snapshots with the
matching binaries for rollback.

## Upgrading Decap clients

Upgrade the control plane, gateway, generic operator, CLI, web UI and
snapshot tools together. Replace `modules.decap.controlplane.decappb.v1.DecapService`
with `modules.decap.controlplane.decapfb.v1.DecapService` in external clients,
access policies and generic operator method paths.
[All four methods](../modules/decap/controlplane/decapfb/v1/decap.fbs)
require `application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP. The generic operator includes the Decap schema. Keep CIDR strings
in the existing `prefixes4` and `prefixes6` YAML lists.

Run `ync decap list` and `ync decap show --name <name>` to check the published
networks. Recapture [snapshots](../tools/README.md) containing
`configs/decap/*.json`. Keep the previous clients, gateway, operator
configuration and snapshots together for rollback.

## Upgrading DSCP clients

Upgrade the control plane, gateway, generic operator, CLI and snapshot
tools together. In external clients, access policies and generic operator
method paths, replace `modules.dscp.controlplane.dscppb.v1.DscpService`
with `modules.dscp.controlplane.dscpfb.v1.DscpService`.
[All four methods](../modules/dscp/controlplane/dscpfb/v1/dscp.fbs)
require `application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP. Use the built-in schema or replace an external descriptor set
with the matching `dscp.bfbs`. The [YAML keys and CIDR lists](../modules/dscp/README.md)
stay the same.

The retired `AddPrefixes`, `RemovePrefixes` and `SetDscpMarking` calls
previously returned `Unimplemented`. Use `UpdateConfig` with the complete
source and destination sets and the desired marking. Omitted settings
revert to their defaults.

Check the result with `ync dscp list` and `ync dscp show --name <name>`.
Recapture [snapshots](../tools/README.md) containing `configs/dscp/*.json`.
For rollback, keep the old binaries, operator configuration and snapshots
together.

## Upgrading Forward clients

Upgrade the control plane, gateway, generic operator, CLI, web UI and
snapshot tools together. Replace `modules.forward.controlplane.forwardpb.v1.ForwardService`
with `modules.forward.controlplane.forwardfb.v1.ForwardService` in clients,
access policies and generic operator method paths.
[All four methods](../modules/forward/controlplane/forwardfb/v1/forward.fbs)
use `application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP. Use the built-in schema or replace an external descriptor set
with the matching `forward.bfbs`. The [rule documents](../modules/forward/README.md)
keep their YAML and JSON format.

Run `ync forward list` and `ync forward show --name <name>` to check the
published rules and counters. Recapture [snapshots](../tools/README.md)
containing `configs/forward/*.json`. Keep the old binaries, operator
configuration and snapshots together for rollback.

## Upgrading Mirror clients

Upgrade the control plane, gateway, generic operator, CLI and
snapshot tools together. Replace `modules.mirror.controlplane.mirrorpb.v1.MirrorService`
with `modules.mirror.controlplane.mirrorfb.v1.MirrorService` in clients,
access policies and generic operator method paths.
[All four methods](../modules/mirror/controlplane/mirrorfb/v1/mirror.fbs)
use `application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP. Use the built-in schema or replace an external descriptor set
with the matching `mirror.bfbs`. The [rule documents](../modules/mirror/README.md)
keep their YAML and JSON format.

Run `ync mirror list` and `ync mirror show --name <name>` to check the
published rules and their order. Recapture [snapshots](../tools/README.md)
containing `configs/mirror/*.json`. Keep the old binaries, operator
configuration and snapshots together for rollback.

## Upgrading NAT64 clients

Upgrade the control plane, gateway, generic operator, CLI and snapshot
tools together. In clients, access policies and generic operator method
paths, replace `modules.nat64.controlplane.nat64pb.v1.NAT64Service` with
`modules.nat64.controlplane.nat64fb.v1.NAT64Service`.
[All four methods](../modules/nat64/controlplane/nat64fb/v1/nat64.fbs)
use `application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP. Use the built-in schema or replace an external descriptor set
with the matching `nat64.bfbs`.

The retired `AddPrefix`, `RemovePrefix`, `AddMapping`, `RemoveMapping`,
`SetMTU` and `SetDropUnknown` calls previously returned `Unimplemented`.
Use `UpdateConfig` with the complete configuration. Existing YAML and JSON
documents keep the [same format](../lab/scenarios/nat64/nat64_lab.yaml).
Keep the /96 prefixes in order because each mapping selects one by its
zero-based `prefix_index`. Omit `mtu` to select 1450 for IPv4 and 1280 for
IPv6. An explicit `mtu: {}` sets both to zero.

Check the result with `ync nat64 list` and `ync nat64 show --name <name>`.
Recapture [snapshots](../tools/README.md) containing `configs/nat64/*.json`.
Keep the old binaries, operator configuration and snapshots together
for rollback.

## Upgrading UNRDUP clients

Upgrade the control plane, gateway, generic operator, CLI and snapshot
tools together. In clients, access policies and generic operator method
paths, replace `modules.unrdup.controlplane.unrduppb.v1.UnrdupService`
with `modules.unrdup.controlplane.unrdupfb.v1.UnrdupService`.
[All four methods](../modules/unrdup/controlplane/unrdupfb/v1/unrdup.fbs)
use `application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP. Use the built-in schema or replace an external descriptor set
with the matching `unrdup.bfbs`.

Keep the [CLI YAML format](../modules/unrdup/README.md#configuration)
and pass the configuration name separately with `--name`. Check the
published services with `ync unrdup list` and `ync unrdup show --name <name>`.
Recapture [snapshots](../tools/README.md) containing `configs/unrdup/*.json`.
Keep the old binaries, operator configuration and snapshots together
for rollback.

## Upgrading fwstate map clients

Upgrade the control plane, gateway, CLI, web UI and snapshot tools together.
In clients and access policies, replace
`objects.fwstate.controlplane.fwstatemappb.v1.FWStateMapService` with
`objects.fwstate.controlplane.fwstatemapfb.v1.FWStateMapService`.
[All six methods](../objects/fwstate/controlplane/fwstatemapfb/v1/fwstatemap.fbs)
use `application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP.

Check the maps with `yanet-cli-fwstatemap list`. In a `ListMaps` response,
check that `maps` and `kinds` have equal lengths before pairing them by
index. To read a firewall state table, start `ListEntries` at zero and pass
the signed 64-bit `index` back while `has_more` is true. A change in
`generation` means the layers changed during the walk.

Recapture [snapshots](../tools/README.md) containing
`objects/fwstatemap/*.json`. Keep the old binaries and snapshots together
for rollback.

## Upgrading fwstate configuration clients

Upgrade the control plane, gateway, generic operator, CLI, web UI and
snapshot tools together. In clients, access policies and generic operator
method paths, replace `modules.fwstate.controlplane.fwstatepb.v1.FWStateService`
with `modules.fwstate.controlplane.fwstatefb.v1.FWStateService`.
[All four methods](../modules/fwstate/controlplane/fwstatefb/v1/fwstate.fbs)
use `application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP. Use the built-in schema or replace an external descriptor set
with the matching `fwstate.bfbs`.

Send a [complete configuration](../modules/fwstate/README.md#configuration-updates)
after restart. Check the map links and synchronization settings with
`yanet-cli-fwstate list` and `yanet-cli-fwstate show --name <name>`.
Recapture [snapshots](../tools/README.md) containing `configs/fwstate/*.json`.
Keep the old binaries, operator configuration and snapshots together
for rollback.

## Upgrading ring clients

Upgrade the control plane, gateway, generic operator, CLI, web UI and
snapshot tools together. Replace `objects.ring.controlplane.ringpb.v1.RingService`
with `objects.ring.controlplane.ringfb.v1.RingService` in clients, access
policies and generic operator method paths. Use the built-in ring schema
or supply the matching `ring.bfbs`.

[All five methods](../objects/ring/controlplane/ringfb/v1/ring.fbs) require
`application/grpc+flatbuffers` over gRPC and `application/flatbuffers` for
HTTP requests. [ReadRecords](ring.md#reading-a-ring) returns a binary
`application/x-flatbuffers-stream` over HTTP. Decode each message as
`RecordBatch` and process its `records` vector in order. The old protobuf
and JSON clients cannot call the new service.

Reapply ring definitions before pdump configurations and check them with
`yanet-cli-ring list`. Recapture [snapshots](../tools/README.md) containing
`objects/ring/*.json`. Keep old binaries, operator configuration and
snapshots together for rollback.

## Upgrading pdump clients

Upgrade the control plane, gateway, generic operator, CLI, web UI and
snapshot tools together. Replace `modules.pdump.controlplane.pdumppb.v1.PdumpService`
with `modules.pdump.controlplane.pdumpfb.v1.PdumpService` in clients,
access policies and generic operator method paths. Use the built-in
schema or supply the matching `pdump.bfbs`.
[All four methods](../modules/pdump/controlplane/pdumpfb/v1/pdump.fbs)
use `application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP.

Recreate the [rings](ring.md#pdump-capture-status) before restoring
captures. Check the binding with `yanet-cli-pdump show --name <name>`.
An update keeps omitted settings. An empty filter clears the filter,
a zero rate disables limiting and an empty ring name is invalid.
Recapture [snapshots](../tools/README.md) containing `configs/pdump/*.json`.
Keep the old binaries, operator configuration and snapshots together
for rollback.

## Upgrading route-mpls clients

Upgrade the control plane, gateway, route and generic operators, CLI and
snapshot tools together. Replace
`modules.route_mpls.controlplane.routemplspb.v1.RouteMPLSService` with
`modules.route_mpls.controlplane.routemplsfb.v1.RouteMPLSService` in clients,
access policies and generic operator method paths. Use the built-in
schema or supply the matching `routempls.bfbs`.
[All four methods](../modules/route-mpls/controlplane/routemplsfb/v1/routempls.fbs)
use `application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP. The deprecated `UpdateConfig` method has been removed.

`CreateConfig` replaces the entire table. Save the unfiltered output of
`yanet-cli-route-mpls show --name <name>` and reapply it with
`yanet-cli-route-mpls create --name <name> <path>`. Using `-4` or `-6` when
saving drops the other family on replacement. YAML requires `rules` and
each next hop's `weight`, even when the weight is zero. An empty list
(`rules: []`) clears the table.

Recapture [snapshots](../tools/README.md) containing `configs/route-mpls/*.json`.
Keep the old binaries, operator configuration and snapshots together
for rollback.

## Upgrading route FIB clients

Upgrade the control plane, gateway, route and generic operators, CLI,
web UI and snapshot tools together. Replace
`modules.route.controlplane.routepb.v1.RouteService` with
`modules.route.controlplane.routefb.v1.RouteService` in clients, access
policies and generic operator method paths. Use the built-in schema or
supply the matching `route.bfbs`.
[All four methods](../modules/route/controlplane/routefb/v1/route.fbs)
use `application/grpc+flatbuffers` over gRPC and `application/flatbuffers`
over HTTP.

Keep the full YAML input for `yanet-cli-route fib update --name <name> <path>`.
Every update replaces the entire FIB and clears any omitted list.
Check both ranges and direct hosts with `yanet-cli-route fib show --name <name>`
and `yanet-cli-route fib show --name <name> --hosts`.
Recapture [snapshots](../tools/README.md) containing `configs/route/*.json`.
Keep the old binaries, operator configuration and snapshots together
for rollback.

## Upgrading neighbour clients

Upgrade the route operator, [neighbour sidecar](../operators/neighbour-sidecar/README.md),
gateway, CLI and web UI together. Replace
`operators.route.operatorpb.v1.NeighbourService` with
`operators.route.operatorfb.v1.NeighbourService` in clients and access policies.
[All eight methods](../operators/route/operatorfb/v1/neighbour.fbs) use
`application/grpc+flatbuffers` over gRPC and `application/flatbuffers` over HTTP.
Use `table_name` in place of `table` when selecting a neighbour table.

Check the merged view with `yanet-cli-operator-neighbour show` and individual
sources with `yanet-cli-operator-neighbour show --table <name>`. Omitting the
table on an incremental update or withdrawal selects `static`. The sidecar
recreates its named table after a restart and retries the full observation.
An empty observation clears only that table. Keep the previous binaries
and configurations together for rollback.

## Upgrading BIRD adapter clients

Upgrade the [BIRD adapter](../operators/bird-adapter/cmd/yanet-bird-adapter/README.md)
server and all its clients together. Replace
`operators.bird_adapter.adapterpb.v1.AdapterService` with
`operators.bird_adapter.adapterfb.v1.AdapterService` in clients and access
policies. Send [`SetupConfig` and `ListSessions`](../operators/bird-adapter/adapterfb/v1/bird_import.fbs)
to the adapter's `listen_addr` with `application/grpc+flatbuffers`. Omit the
obsolete MPLS source addresses. The route operator supplies them. The BIRD
export protocol is unchanged. For the `FeedRIB` stream, see
[Upgrading route RIB clients](#upgrading-route-rib-clients).

Keep the startup YAML and any runtime overrides. Reapply overrides with
`yanet-bird-adapter client` and check the active sockets and connection with
`yanet-bird-adapter list-sessions --server-config <path>`. During replacement,
the pending session lists the previous holder until it stops. For rollback,
restore the previous server and clients together and reapply the same imports.

## Upgrading route operator clients

Upgrade the route operator, gateway and any external clients together.
In clients and access policies, replace
`operators.route.operatorpb.v1.RouteOperatorService` with
`operators.route.operatorfb.v1.RouteOperatorService`.
[`Switch` and `Status`](../operators/route/operatorfb/v1/operator.fbs) accept
empty FlatBuffers tables with `application/grpc+flatbuffers` over gRPC and
`application/flatbuffers` over HTTP. Both methods still return
`Unimplemented`. For rollback, restore the previous binaries and policies
together.

## Upgrading route RIB clients

Upgrade the route operator, gateway, BIRD adapter, CLI and web UI together.
Replace `operators.route.operatorpb.v1.RouteService` with
`operators.route.operatorfb.v1.RouteService` in clients and access policies.
[All nine methods](../operators/route/operatorfb/v1/route.fbs) use
`application/grpc+flatbuffers` over gRPC. The eight unary methods also
accept `application/flatbuffers` over HTTP.

Rebuild all `FeedRIB` senders with the same schema as the route operator
and restart each import. The stream uses a vector of inline updates.
Encode IPv4 in the mapped range and specify the family of each address
independently. Concatenate large communities and MPLS label stacks in
update order, with the outermost label first in each stack. Each update
gives its two counts. If either total differs from its vector length, the
operator rejects the whole batch before updating either RIB.

An empty update batch flushes pending routes. A heartbeat only
refreshes the session. Check imported routes with
`yanet-cli-operator-route show --name <name>` and VPN route counts with
`yanet-cli-operator-route mpls count --name <name>`. For rollback, restore
the previous binaries and access policies together and restart the imports.

## Upgrading L3B v1 clients

Upgrade the control plane, gateway, CLI, generic operator and external
clients together. Replace `modules.l3b.controlplane.l3bpb.v1.L3bService` with
`modules.l3b.controlplane.l3bfb.v1.L3bService` in clients and access policies.
[All ten methods](../modules/l3b/controlplane/l3bfb/v1/l3b.fbs) use
`application/grpc+flatbuffers` over gRPC and `application/flatbuffers` over
HTTP. The module still registers only v1. The generic operator includes the
v1 schema. For external descriptors, use `l3b.bfbs` and update the method
path in the operator configuration.

Keep the original service and module YAML documents for replay. Service
inspection omits the source filters, and listing modules returns names
only. Apply the service documents before their referring module configs.
For rollback, restore the previous binaries and access policies together.

## Rebuilding Go clients

When rebuilding an existing checkout, remove the obsolete Go bindings
before regenerating the clients. Otherwise, a local build can still compile
code that imports the old client.

```sh
rm -f common/commonpb/v1/target.pb.go
rm -f controlplane/ynpb/v1/gateway.pb.go controlplane/ynpb/v1/gateway_grpc.pb.go
rm -f controlplane/ynpb/v1/auth.pb.go controlplane/ynpb/v1/auth_grpc.pb.go
rm -f controlplane/ynpb/v1/logging.pb.go controlplane/ynpb/v1/logging_grpc.pb.go
rm -f controlplane/ynpb/v1/inspect.pb.go controlplane/ynpb/v1/inspect_grpc.pb.go
rm -f controlplane/ynpb/v1/memory.pb.go controlplane/ynpb/v1/memory_grpc.pb.go
rm -f controlplane/ynpb/v1/counters.pb.go controlplane/ynpb/v1/counters_grpc.pb.go
rm -f controlplane/ynpb/v1/function.pb.go controlplane/ynpb/v1/function_grpc.pb.go
rm -f controlplane/ynpb/v1/pipeline.pb.go controlplane/ynpb/v1/pipeline_grpc.pb.go
rm -f controlplane/ynpb/v1/device.pb.go controlplane/ynpb/v1/device_grpc.pb.go
rm -f devices/plain/controlplane/plainpb/v1/plain.pb.go devices/plain/controlplane/plainpb/v1/plain_grpc.pb.go
rm -f devices/vlan/controlplane/vlanpb/v1/vlan.pb.go devices/vlan/controlplane/vlanpb/v1/vlan_grpc.pb.go
rm -f devices/vxlan/controlplane/vxlanpb/v1/vxlan.pb.go devices/vxlan/controlplane/vxlanpb/v1/vxlan_grpc.pb.go
rm -f devices/trafgen/controlplane/trafgenpb/v1/trafgen.pb.go devices/trafgen/controlplane/trafgenpb/v1/trafgen_grpc.pb.go
rm -f modules/blackhole/controlplane/blackholepb/v1/blackhole.pb.go modules/blackhole/controlplane/blackholepb/v1/blackhole_grpc.pb.go
rm -f modules/decap/controlplane/decappb/v1/decap.pb.go modules/decap/controlplane/decappb/v1/decap_grpc.pb.go
rm -f modules/dscp/controlplane/dscppb/v1/dscp.pb.go modules/dscp/controlplane/dscppb/v1/dscp_grpc.pb.go
rm -f modules/forward/controlplane/forwardpb/v1/forward.pb.go modules/forward/controlplane/forwardpb/v1/forward_grpc.pb.go
rm -f modules/mirror/controlplane/mirrorpb/v1/mirror.pb.go modules/mirror/controlplane/mirrorpb/v1/mirror_grpc.pb.go
rm -f modules/nat64/controlplane/nat64pb/v1/nat64.pb.go modules/nat64/controlplane/nat64pb/v1/nat64_grpc.pb.go
rm -f modules/unrdup/controlplane/unrduppb/v1/unrdup.pb.go modules/unrdup/controlplane/unrduppb/v1/unrdup_grpc.pb.go
rm -f modules/fwstate/controlplane/fwstatepb/v1/fwstate.pb.go modules/fwstate/controlplane/fwstatepb/v1/fwstate_grpc.pb.go
rm -f objects/fwstate/controlplane/fwstatemappb/v1/fwstatemap.pb.go objects/fwstate/controlplane/fwstatemappb/v1/fwstatemap_grpc.pb.go
rm -f modules/pdump/controlplane/pdumppb/v1/pdump.pb.go modules/pdump/controlplane/pdumppb/v1/pdump_grpc.pb.go
rm -f modules/route-mpls/controlplane/routemplspb/v1/routempls.pb.go modules/route-mpls/controlplane/routemplspb/v1/routempls_grpc.pb.go
rm -f modules/route/controlplane/routepb/v1/route.pb.go modules/route/controlplane/routepb/v1/route_grpc.pb.go
rm -f modules/l3b/controlplane/l3bpb/v1/l3b.pb.go modules/l3b/controlplane/l3bpb/v1/l3b_grpc.pb.go
rm -f objects/ring/controlplane/ringpb/v1/ring.pb.go objects/ring/controlplane/ringpb/v1/ring_grpc.pb.go
rm -f operators/pipeline/operatorpb/v1/operator.pb.go operators/pipeline/operatorpb/v1/operator_grpc.pb.go
rm -f operators/route/operatorpb/v1/neighbour.pb.go operators/route/operatorpb/v1/neighbour_grpc.pb.go
rm -f operators/bird-adapter/adapterpb/v1/bird_import.pb.go operators/bird-adapter/adapterpb/v1/bird_import_grpc.pb.go
rm -f operators/route/operatorpb/v1/operator.pb.go operators/route/operatorpb/v1/operator_grpc.pb.go
rm -f operators/route/operatorpb/v1/route.pb.go operators/route/operatorpb/v1/route_grpc.pb.go
make proto-go flatbuffers-go
```

## How a route update reaches workers

The [route operator](../operators/route/internal/operator/actuator_gateway.go)
combines routes and neighbours into a forwarding table (FIB). It sends the
whole table to the [route service](../modules/route/controlplane/service.go)
via `UpdateFIB`. The service builds a replacement in shared memory while
workers keep using the old table.

On rack routers, set `connected_hosts: true` in the route operator config
to publish directly connected hosts. Each gateway gets the usable neighbours
on its devices. A host takes precedence even over a /32 or /128 route.
The FIB snapshot lists hosts separately. Its ordinary ranges exclude
their addresses, so a fully covered route is absent from the snapshot.
Inspect the hosts with `yanet-cli-route fib show --name <config> --hosts`.
Setting `connected_hosts: false` (the default) removes them on the next
successful FIB update.

The unit of publication is a **generation**: the configuration of one
dataplane instance and a separate execution context for each worker.

1. The [publisher](../controlplane/native/cpconfig/update.go) copies the
   current configuration, applies the change and resolves references to
   build the worker contexts.
2. The [instance assigner](../lib/dataplane/config/zone.c) takes the
   submission. For each worker it prepares objects, then devices, then
   modules. Each execution context holds one dataplane reference to its
   configuration item, even if it has no private buffer. The first
   reference commits the item. On refusal the assigner unwinds successful
   acquisitions in reverse order and leaves the published generation intact.
3. The assigner publishes the candidate and assigns its contexts. Each
   worker adopts its context at the [start of a round](../lib/dataplane/worker/round.h).
   After every worker acknowledges, the assigner releases the old contexts
   in reverse order. The last reference releases the item. A harness
   serializes delivery with packet rounds under its round lock.
4. The assigner advances the instance completion counter after cleanup.
   Only then can the publisher drop the old generation's publication pin.
   Independent reader pins may still keep its shared memory alive.

The item hooks own resources across overlapping generations. A context
hook owns one worker placement. A failed hook cleans up its own partial
work. Hooks cannot take the control-plane configuration lock because the
publisher holds it while waiting. An unlinked object has no context, so
in-place deletion needs no extra dataplane handshake.

The first context mounts the item before the item commit hook runs. The mount
maps the item's multi-extent slices into one reservation and writes each
slice's address into its descriptor. The address of a slice of one block is
that of the block, which takes no mapping. Every worker of every generation
that shares the item reads the address from the descriptor. The last context
runs the item release hook, then the dataplane clears the addresses and unmaps
the reservation. If the commit hook refuses, the dataplane does the same
directly. An item with no execution contexts has no addresses and holds no
mapping.

An address is of the dataplane process, so the control plane never follows it.
The item commit hook checks that a slice holds the elements that its readers
index. An execution context then reads the address without another check.

An item keeps the list of its non-empty slices. The control plane builds
a slice from a build context, a Go value that pairs a memory context of the
item with that list. A slice's back link takes it off the list, so freeing it
names only the memory context.

This changes the plugin ABI from 77 to 78 and the shared-memory ready
layout from `0x001d` to `0x001e`. The host records in the route FIB object
advance the layout to `0x001f` even with directly connected hosts disabled.
The native code a pdump configuration keeps for its filter advances the
layout to `0x0020`. Rebuild plugins and both planes, stop old processes and
recreate shared memory before restarting them together.

**One RPC can publish several generations.** For example, `UpdateFIB` may
need to extend the route module's device table first. If publishing the
new FIB then fails, the old FIB still works with the extended device table.

## How a packet reaches a port

Each [RX queue](queues-and-workers.md) belongs to one worker. The worker
collects a batch in one round and processes it in the next, using that
round's generation. Received packets start at the device's **input entry**.
The device also has an **output entry**. Both run a device handler and
then [dispatch packets](../lib/dataplane/pipeline/pipeline.c):

- An entry selects a **pipeline** by packet hash and weight.
- A pipeline runs its **functions** in order.
- Each function selects a **chain** by packet hash and weight.
- A chain runs its **modules** in order. A module can pass a packet on,
  drop it or redirect it to another entry.

At either selection step, at least one choice must have positive weight or
the packet is dropped. An empty pipeline with positive weight passes packets
through.

**An input entry cannot transmit.** A packet that reaches its end is dropped.
To forward traffic, a module must redirect it. In the [forward-route lab](lab.md#operator-baseline),
the input pipeline includes `fn:route`. Its [route module](../modules/route/dataplane/dataplane.c)
looks up the destination in the FIB and redirects the packet to the egress
device's output entry. If the route or device is missing, the module drops
the packet. `packet_recirc_limit` bounds redirects across both directions.

A packet that finishes the output pipeline needs a backing port and a path
to a TX queue, either on this worker or through a connection to another.

### When an entry runs

Each worker runs entries from its own ready list. Every entry is due when
the worker adopts a generation, even without traffic. After that, entries
run on packets or deadlines. A redirect can queue an entry again in the
same round. Timers are checked once per round.

Any invocation clears the deadline **before** handlers run, even if a
packet arrived early. A handler that needs another wakeup must rearm the
current entry. The earliest requested deadline wins. See the
[traffic generator](../devices/trafgen/dataplane/dataplane.c) and
[scheduler tests](../lib/dataplane_ut/tests/entry_deadline_test.c).

## Control plane configuration

On Debian, prepare both files before starting either service:

- `yanet2-dataplane` reads `/etc/yanet2/dataplane.yaml`. Adapt the packaged
  [dataplane-default.yaml](../etc/yanet2/dataplane.yaml) to your ports and workers.
- `yanet2-controlplane@<name>` reads `/etc/yanet2/controlplane.d/<name>.yaml`.
  Only listed module and device services start. As in [default.yaml](../controlplane/etc/yanet2/controlplane.d/default.yaml),
  set `instance_id` on the gateway and each service, even for instance `0`.
  Point both top-level and per-service `memory_path` at `dataplane.storage`.

The packaged examples do not fit together unchanged. Increase each instance's
`cp_memory` or remove unused services. Budget for their combined
`memory_requirements`, allocator overhead and any old allocations still
in use when the control plane restarts.

Start the dataplane first. It recreates the shared-memory file, so stop all
[attached processes](releasing.md#upgrading-an-installation) before restarting it.
Once the dataplane is running, enable and start the default instance with
`systemctl enable --now yanet2-controlplane@default`.

The generic operator resolves each unary `configs[].method` against a
FlatBuffers schema at startup. When upgrading, update each method path
and replace any protobuf descriptor set in `configs[].descriptors` with
the module's `.bfbs` file. Omit the field to use a built-in schema.
An explicit file takes precedence over built-in schemas. Generate it with
`flatc -b --schema --bfbs-builtins` to preserve streaming attributes.

Use FlatBuffers field names in YAML, mappings for structs and tables,
and sequences for vectors. For a union, set the discriminator and payload
together, for example
`protocol_type: Tcp` and `protocol: {syn: true, ack: false}`.
The operator fills a missing top-level `name`, `module_name` or `config_name`
from the entry and rejects a conflicting name.

For table fields and vectors of `common.commonfb.v1.IPv4Prefix` or
`common.commonfb.v1.IPv6Prefix`, the operator requires CIDR strings. This
applies to linked and external schemas. A mapping such as `{}` is invalid.
IPv4-mapped addresses belong in the IPv6 list. Quote values beginning
with a colon in YAML flow sequences.

```yaml
prefixes4: [192.0.2.0/24]
prefixes6: ['2001:db8::/32', '::ffff:192.0.2.0/120']
```

With `poll_interval` enabled, a failed file reload preserves the entire
previous set of requests. Restart the operator to change schemas.

### Gateway access

With `gateway.auth.mode: enabled`, set `refresh_interval` per file identity
provider and `permissions_refresh_interval` for permissions. Each source
reloads independently. Zero or omitted means startup only. Replace files
by atomic rename. A valid empty policy clears that source. A failed reload
keeps the previous policy and can delay revocation indefinitely.

Changes apply to new calls, not running streams. Group and user permissions
update separately, so moving a grant between them can briefly deny access.
To block an account, disable it: deleting it can let a later provider
match the same name.

During CA rotation, keep the old CA trusted while adding the new one:

- **Client CA:** add it to the gateways' X.509 trust bundles. Wait for every
  gateway to reload before replacing client certificates. Confirm that all
  clients reconnect **with the new certificates** before retiring the old
  CA and any revocation lists signed only by it.
- **Server CA:** add it to client trust bundles (`ca_file` for Go operators,
  `ca` for the CLI) and restart operators before replacing the gateway
  certificate. See [gateway TLS metrics](metrics.md#gateway-tls-metrics).
