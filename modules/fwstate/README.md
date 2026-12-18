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

Listeners require VLAN-tagged IPv6/UDP sync packets. Configure reception
separately: each `yanet-cli-fwstate update` replaces the entire
`--sync-endpoint SRC@DST:PORT` and `--listen-endpoint DST:PORT` lists.
Omitting either list clears it.

The stash size is set when the map is created: 0 selects room for 64 records,
at most 1 MiB. Records past it are dropped and counted in
`acl_sync_overflow`; the packet verdict does not change.

## Control plane

The control plane builds its configurations and the fwstate maps natively,
without cgo, in the layout the dataplane reads: `controlplane/fwstateshm`
builds a configuration and `objects/fwstate/controlplane/fwstatemapshm` a
map, whose layers `controlplane/native/statemap` builds as `lib/statemap`
does. A map's layers draw their hash seeds from the system's entropy.
