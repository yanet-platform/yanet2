# fwstate

## Sharing state with ACL

Enable `fwstate` in the control plane and size its `memory_requirements`
for the state tables. Create each map before publishing configs that use it:

```bash
yanet-cli-fwstatemap create --name fw4 --kind v4
yanet-cli-fwstatemap create --name fw6 --kind v6
```

Use the same names in fwstate (`map_name_v4`, `map_name_v6`) and ACL
(`fwtable_name_v4`, `fwtable_name_v6`). Include the map names in every ACL
replacement: omitting a name drops that family's link and state lookups miss.
Unlink a map from all published configs before deleting it.

A fwstate update inherits omitted links only from a config the running
control plane holds. After a control-plane restart, send the full fwstate
config, including the map names, on the first update even if the dataplane
still runs the previous config.

## Configuration updates

The [configuration service](controlplane/fwstatefb/v1/fwstate.fbs)
uses FlatBuffers. For a generic operator entry, set `method` to
`/modules.fwstate.controlplane.fwstatefb.v1.FWStateService/UpdateConfig`.
The operator supplies the configuration name. The following file links
both maps and sends sync packets to a multicast group.

```yaml
map_name_v4: fw4
map_name_v6: fw6
sync_config:
  endpoints:
    - {src_addr: "2001:db8::1", dst_addr: "ff02::1", port: 9999}
  tcp_syn_ack: 120000000000
  tcp_syn: 120000000000
  tcp_fin: 120000000000
  tcp: 120000000000
  udp: 30000000000
  default: 16000000000
  sync_suppress_timeout: 0
  sync_mtu: 1500
```

Use a separate operator entry for the receiver on the same group.

```yaml
receive: true
map_name_v4: fw4
map_name_v6: fw6
sync_config:
  listeners:
    - {dst_addr: "ff02::1", port: 9999}
```

Omit a map name to keep the current link or send `""` to unlink that
family. Omitting `sync_config` keeps all synchronization settings.
Supplying it replaces the selected module's list. A missing or empty list clears
its previous entries. Individual timeouts and the MTU keep their values
when omitted. Timeouts use nanoseconds, including an explicit zero.
An MTU of zero selects 1500 bytes.

Go callers can use `fwstatefb.NewUpdateConfigRequest` for a local writer or
`fwstatefb.Receiver.NewUpdateConfigRequest` for a receiver to preserve the
difference between a nil map name and a pointer to an empty string.
The generated Go object API omits empty strings when packing.

## Synchronization pipeline placement

ACL writes a sync record for every allowed packet that creates or refreshes
state into a per-worker stash of the linked fwstate map. Each round, a
fwstate config on the same map must run after that ACL, anywhere later in the
chain:

```text
acl:<producer> -> ... -> fwstate:<consumer> -> ...
```

Records a round leaves unprocessed are dropped. The first fwstate config to
reach a record inserts or suppresses it; every fwstate config on the map then
sends the applied records to its own destinations once per round, packed up
to `sync_mtu`. A downstream fwstate passes these packets through.

Place `route` downstream of fwstate to resolve the Ethernet addresses of
outgoing sync packets. For multicast, add a covering route with the group's
destination MAC, e.g. `33:33:00:00:00:01` for `ff02::1`.

## Receiving sync packets

Place `fwstate-receive` on trusted sync ingress. It consumes matching
VLAN-tagged IPv6/UDP sync packets and updates the linked maps. Other packets,
including locally emitted sync, pass through. It never reads the ACL stash.

Both modules use the same control-plane service. Use `--receive` for receiver
updates, show, list and delete operations (FlatBuffers field `receive: true`).
The two modules have independent names, settings and counters. Use matching
timeouts and suppression windows for writers sharing a map.

```bash
yanet-cli-fwstate --receive update --name peer --map-name-v4 fw4 --map-name-v6 fw6 --listen-endpoint ff02::1:9999
yanet-cli-fwstate update --name local --map-name-v4 fw4 --map-name-v6 fw6 --sync-endpoint fd00::1@ff02::1:9999
```

```text
fwstate-receive:peer -> acl:producer -> fwstate:local -> route:default
```

**Migration** — Upgrade the dataplane, control plane and clients together.
Move each old listener list to a receiver with the same map links and timeout
policy. Insert that receiver where incoming sync must be consumed. Keep the
local writer after ACL even when there are no emission destinations. A CLI
update replaces the selected module's endpoint list, including clearing it
when omitted. A combined listener and emission update is rejected.

The stash size is set when the map is created: 0 selects room for 64 records,
at most 1 MiB. Records past it are dropped and counted in
`acl_sync_overflow`; the packet verdict does not change.

## Control plane

The control plane builds its configurations and the fwstate maps natively,
without cgo, in the layout the dataplane reads: `controlplane/fwstateshm`
builds a configuration and `objects/fwstate/controlplane/fwstatemapshm` a
map, whose layers `controlplane/native/statemap` builds as `lib/statemap`
does. A map's layers draw their hash seeds from the system's entropy.
