# Upgrade notes

Manual steps required when upgrading an existing deployment. The packaging
does not perform these automatically.

## The dataplane can refuse a generation

The module ABI version goes from 67 to 68 and `DP_CONFIG_READY_LAYOUT` goes
from `0x0014` to `0x0015`. `struct cp_config` gains the `proposal` slot and
`struct cp_config_gen` the `verdict` record. A publisher proposes each
generation to the dataplane, which prepares it once on its assigner thread
and accepts or refuses it before any worker sees it. A refused generation
reaches no worker and leaves the published one active, with the refused
generation's contexts released. Upgrade and restart the dataplane, control
plane, and plugins together, stopping old processes and recreating shared
memory before starting the new versions.

The execution-context commit handler of a module or object type,
`module_commit_ectx_handler` and `object_commit_ectx_handler`, now returns
`int`: zero to accept, or a negative errno that refuses the generation. C
modules add `return 0;` to their handler. A handler runs once per worker
context of a generation and does not run again when the dataplane
reassigns the same generation. The configuration commit handlers of
modules and devices, `module_commit_handler` and `device_commit_handler`,
stay infallible. They run in the commit pass of a proposed generation,
before it is published, and run again for an item when the dataplane
refused the generation that first carried it.

A Rust `Module::prepare` or `Object::prepare` returns
`Result<Self::Prepared<'p>, Refusal>`: wrap the prepared value in `Ok`, or
return `Err(Refusal::new(errno))` to refuse the generation. A prepared value
two of whose handles lend one block refuses the generation with `EINVAL`
instead of aborting the dataplane.

The C publisher returns an error naming the generation, the refusing module
or object type with its name, the worker and the errno. The Go publisher
returns a `*cpconfig.PrepareError` with the same fields, which wraps the
errno and `cpconfig.ErrPrecondition`.

`dp_config_commit_gen` is replaced by `dp_config_prepare_gen`, which returns
zero or a negative errno, and by `dp_config_propose_gen` and
`dp_config_deliver_gen`. A `cpconfig.Deliver` function of a harness returns
an error, and `nativetest.Dataplane.ProbePrepare` takes a
`nativetest.PrepareProbe` that can also refuse on a chosen worker.

## Rust SDK components store placement-free records

The module ABI version goes from 66 to 67, so the dataplane, the control
plane and the plugins are upgraded and restarted together, as the section
on the ready magic below describes. The layout counter stays at `0x0014`.

`#[derive(Storage)]` generates a record of what each field borrows, without
placement, and components nest. A configuration places the record, as
`PerWorker<PoolStorage<T>>` places one whole record per worker, and a prepare
step makes its handles with `config.pool.handle(cx)` in place of
`config.pool.prepare(cx)`. A record stores a borrowed value as it is, a
borrowed slice as a `Slice<T>` and chunks as a `Chunks<T>` descriptor. The
derive refuses bounds on a component's declaration, outlives bounds
included: move them to impls, and those of the generated impls to
`#[open(bound(..))]`.

`PerWorker<Chunks<T>>` holds one `Chunks<T>` descriptor per worker, each
naming a table of its own, in place of one table of every worker's chunks.
Its Go view becomes `shm.PerWorker[shm.Chunks[T]]` in place of
`shm.PerWorkerChunks[T]`, which is gone, and `shmgen` refuses the old
SDK's `worker::ChunkTable` as obsolete. Build it with `sdk.BuildPerWorker`,
giving each worker's descriptor its chunks with `sdk.BuildChunks` in place
of `sdk.BuildZeroedChunks`, and release it with `sdk.FreePerWorker` and the
`sdk.FreeChunks` of one descriptor in place of that of the table. The field
no longer reports `len`, `is_empty`, `chunk_count` or `chunk_len`: a handler
reads `len` and `is_empty` from the opened `ChunksMut`, and a module that
needs the chunk geometry keeps it in its configuration.

Go builds a `PerWorker` of a record that holds a `Chunks<T>` or `Slice<T>`
descriptor with `sdk.BuildPerWorker`, which installs zeroed slots and calls
a build function for each worker. It gives the worker's descriptors storage
of their own with `sdk.BuildChunks` and `sdk.BuildZeroedSlice`, which are all
or nothing. `sdk.BuildPerWorker` never frees: on rollback or after the last
reader releases the owner, `sdk.FreePerWorker` releases each worker's record,
complete, partial or still zero, through a function that frees its
descriptors with `sdk.FreeChunks` and `sdk.FreeSlice`, then the slots.
`sdk.ChargePerWorker`, `sdk.ChargeChunks` and `sdk.ChargeSlice` return the
bytes the builds take from the allocator's free lists, `shmalloc.Charge`
that of one request and `sdk.LineBytes` the whole 128-byte lines of a slot
or a block, in place of copies of their rounding. `sdk.BuildSlots` refuses a
seed holding a non-null relative pointer with `sdk.ErrInvalidArgument`,
since every worker would get the same descriptors. `sdk.BuildZeroedChunks`
and the `sdk.FreeChunks` of a per-worker chunk table are gone. `shmgen
-release` generates that release: it frees a `PerWorker` of a record that
owns descriptors through `sdk.FreePerWorker`, each worker's chunks with
`sdk.FreeChunks`, its slices with `sdk.FreeSlice` and its bound views with
their binders.

A component's record named by its path through `shmgen -extern`, whose
direct members include `Chunks<T>`, `Slice<T>` or `ShmBox<[T]>`
descriptors, now takes a generic view, `pkg.View[E1, ..]` with one type
argument per descriptor's element in member order, in place of one
non-generic view with a size pin. Declare the view generic, with each
descriptor as `shm.Chunks[E]` or `shm.Slice[E]` of a type parameter: the
generated views check each instance's size, members and elements at
compile time. A `-bind` of the record's path covers every instance through
a generic binder. Any record named by its path, generic or not, that holds
a descriptor below its direct members fails generation.

Rebuild Rust layout targets, regenerate views with the matching `shmgen` and
rebuild the plugins and control planes of such modules together. Their
configurations and objects change layout, and a new binary cannot read an
old one: stop the old processes and recreate shared memory before starting
the new versions.

## Debug symbols ship with services and libraries

New Debian packages include debug information in the installed services and
libraries. The CLI stays stripped. Stop requesting separate `-dbgsym`
packages when deploying a new version.

Older `-dbgsym` packages require the exact matching runtime version. Allow
the package manager to remove them during the upgrade, or remove them first
if the deployment forbids removals. The retired `yanet2-uprobe` package
also depends on `yanet2-controlplane-dbgsym`.

## A chain of one module and a pipeline of one function keep it in their context

The module ABI version goes from 65 to 66, so the dataplane, the control
plane and the plugins are upgraded and restarted together, as the section
on the ready magic below describes. The layout counter stays at `0x0014`.

The worker reads such a chain within one cache line and such a pipeline
within two. The same pipelines run as before, and the names and the values
of the counters do not change, so nothing in a configuration, a query or
a dashboard has to move.

## A device entry reaches its counters from one handle

The module ABI version goes from 64 to 65, so the dataplane, the control
plane and the plugins are upgraded and restarted together, as the section
on the ready magic below describes. The layout counter stays at `0x0014`.

The six counters of a device entry stand in a row on one page of the
counter storage of the device, and the worker reaches them from the
address of the first. The names and the values of the counters do not
change. The control plane refuses a device whose counters stand apart in
the registry it continues, naming the entry and the device. That happens
when the device it replaces registered one of the six under another name:
delete that device and publish it again, and its counters start over in
a row.

## Pipeline contexts change shape and the pending counters become `reschedule`

The module ABI version goes from 61 to 64 and the layout counter of the
ready magic from `0x0012` to `0x0014`, so the dataplane, the control plane
and the plugins are upgraded and restarted together, as the section on the
ready magic below describes.

The counters `pending_input` and `pending_output` of a module, a chain, a
function and a pipeline are gone. One counter, `reschedule`, counts every
packet a stage routes to the schedule of a device entry and its bytes,
whichever entry it is bound for and also when the recirculation budget of
the packet refuses the route. The input entry of a device counts
`input_reschedule` and its output entry `output_reschedule`, in place of
`input_pending_input`, `input_pending_output`, `output_pending_input` and
`output_pending_output`. A query by one of the old names matches no
counter: a dashboard, an alert or a script on one of them has to move to
the new name.

The Prometheus exporter of ACL publishes `acl_reschedule_packets` and
`acl_reschedule_bytes` in place of `acl_pending_input_packets`,
`acl_pending_input_bytes`, `acl_pending_output_packets` and
`acl_pending_output_bytes`. The exporter of fwstate does the same with the
prefix `fwstate_`.

## Rust SDK configuration fields use `resolve`

Replace `ShmSlice<T>` with `ShmBox<[T]>`. Change `as_slice(cx)` on these
fields and `get(cx)` on single boxes and object links to `resolve(cx)`.
Keep `get(i)` on the resulting Rust slice. A fixed array in `ShmBox<[T; N]>`
is still a single value.

Rebuild Rust layout targets and regenerate views with the matching `shmgen`.
The Go fields remain `shm.Box[T]` and `shm.Slice[T]`. This API change does
not change the shared-memory representation.

Rust code still imports `yanet_shm::rel::ShmBox`. In `shmgen` roots and
`-extern` rules, use the defining DWARF path `yanet_shm::rel::owned::ShmBox`,
including inside generic arguments. For example, the generator's test
fixture uses the root `'yanet_shm::Group<yanet_shm::rel::owned::ShmBox<[u64]>>'`.

Remove the old `ShmSlice` mapping. For custom Go views, use full type
names to distinguish the 8-byte and 16-byte descriptors, for example
`-extern 'example.org/views:yanet_shm::rel::owned::ShmBox<u64>=Box,yanet_shm::rel::owned::ShmBox<[u64]>=Slice'`.
For the standard Go views, remove both overrides.

## route-mpls no longer applies incremental changes

The route-mpls `UpdateConfig` RPC is deprecated and answers `Unimplemented`.
`CreateConfig`, which replaces the whole rule set, is the only way to change
rules: a client that sent `UpdateConfig` sends the whole rule set instead.

- `yanet-cli-route-mpls` loses its `update` and `withdraw` commands.
- `yanet-cli-route-mpls create` takes a YAML file in the shape `show`
  prints and refuses to run without one.

## Worker chunk storage requires a coordinated restart

Module ABI 60 changes the meaning of the two length words in the Rust SDK's
worker chunk descriptor without changing its size. Regenerate Go views and
rebuild the dataplane, plugins and all processes that attach to shared memory.
Stop the old processes together and recreate shared memory before starting the
new versions. Do not reuse existing worker tables or mix old and new binaries.

For capacity per worker, replace Go's `Chunks * Len` with `Len` and Rust's
`chunk_count() * chunk_len()` with `len()`. Multiplying block count by width
would expose nine slots in a row of `3 + 3 + 2`. For block count alone use
`ChunkCount()` in Go. The old Go `Len` (block width) is now `ChunkLen`.

Release SDK-built rows with `sdk.FreeChunks`. A custom allocator must size
block `i` for `min(ChunkLen, Len - i*ChunkLen)` elements on both allocation
and release. Freeing a short tail as a full block can return it to the wrong
size class.

## Ring records are read through the ring service

A ring's records are streamed by the ring's own service, by ring name:
`RingService.ReadRecords` returns what `PdumpService.ReadDump` returned,
without the two device aliases that were already deprecated. The pdump
module service no longer reads a ring for its clients.

`PdumpService.ReadDump` is removed, with its record messages, and so is
`yanet-cli-pdump read`. A client built before this change gets
`Unimplemented` from a control plane of this version: read through
`RingService.ReadRecords` instead, as `yanet-cli-ring read --name <ring>`
does. That command needs a control plane of this version. The pdump web
page comes from the control plane it talks to and needs no step.

A stream of records holds no lease now. Deleting the ring it reads ends the
stream with `NotFound` instead of being refused, so a control plane of this
version deletes a ring that anything is reading. A reader that wants to go
on reads the ring registered under the name after that.

## Go code builds without cgo

The dataplane test helper is a C program, and no Go code of the repository
imports C, sanitized builds included. Source builds only:

- Remove the files the old cgo build generated into the source tree, which
  git no longer ignores and Go would build: `find . -name 'zz_yanet_c*' -delete`.
- Drop `-Dgo_cgo_flags` from `meson setup` commands; the option is gone, and
  so is `build/yanet_cgo_cppflags`.
- `make test-asan` runs the Go tests without `-asan`: the dataplane helper
  they start is the sanitized part.

## The route operator publishes the MPLS tables

The route operator takes VPN routes, those with a route distinguisher, on
`FeedRIB` with the L3 routes. It puts them in an MPLS RIB of the same name
instead of the L3 RIB, selects the best paths, and replaces the route-mpls
config of that name with the whole table through `CreateConfig` on every
gateway. The MPLS tables have a reconcile loop of their own, apart from the
FIBs: a flush after VPN routes publishes them and a flush after L3 routes
does not, and every reconcile pass publishes them again.

- Set the tunnel source addresses in the route operator config:

  ```yaml
  mpls:
    source_v4: 192.0.2.254
    source_v6: "2001:db8::fe"
  ```

  Without them the operator publishes no MPLS table, and the route-mpls
  configs keep what they ran.
- With the sources set, the route operator reports the MPLS tables of each
  gateway in a readiness scope of their own, `mpls:<gateway>`. A failed
  MPLS push leaves the `fib:<gateway>:<module>` scope and the FIBs as they
  are, and the MPLS loop retries it with the reconcile backoff.
- With the sources set, every gateway the route operator manages needs
  `route-mpls` among the `modules` of its control plane config. Without it
  every MPLS push to the gateway fails. Its `mpls:<gateway>` scope still
  turns ready while no feed has sent VPN routes, because there is no table
  to push yet. The scope degrades once the first VPN routes arrive and
  stays degraded until `route-mpls` is added.
- The tunnel weight community is no longer hardcoded as `13238:1`. Without
  `weight_community` every tunnel weighs 1. To keep the weights:

  ```yaml
  mpls:
    weight_community:
      asn: 13238
      function: 1
  ```
- As with the FIBs, an empty MPLS table is never published: its route-mpls
  config keeps the tunnels and `mpls:<gateway>` degrades.
- The route operator sends no MPLS counter names, so every nexthop counts
  into one shared counter with an empty name. One name per route would
  outgrow the counter registry, which holds at most 262,144 names.
- The route operator merges the best routes of several RDs that reach the
  same tunnel, the same destination and label within one prefix, into one
  rule with the weight of the route with the lowest RD.

## fwstate-map objects gain a nat64 kind for NAT64 sessions

A stateful NAT64 instance records its sessions in two tables, the lan one
keyed by the original IPv6 flow and the wan one keyed by the translated
IPv4 flow. The two live together in one `fwstate-map` object of the
`nat64` kind:

```bash
yanet-cli-fwstatemap create --name sessions --kind nat64
```

The kind exists ahead of the module that links such a map: no bundled
module config references one yet. `list` names the kind, `stats` prints
both tables, `insert-layer` prepends a layer to both at once, and `entries`
is refused — the entries are sessions, not firewall state. A map of the
default sizing takes about 240 MiB of its agent's zone: size the `fwstate`
module's `memory_requirements` for the maps it will hold.

## ACL ICMP type checks

ACL checks ICMP types only for ICMPv4 in IPv4 and ICMPv6 in IPv6.
Replace type-specific DENY rules for other pairings with protocol-wide
DENY rules to keep blocking that traffic.

Republish affected ACL configurations after updating the control plane
and dataplane.

## File identities and permissions can refresh without a restart

File policies accept independent, opt-in polling intervals:

```yaml
gateway:
  auth:
    identity_providers:
      - type: file
        path: /etc/yanet2/auth/identities.yaml
        refresh_interval: 5s
    permissions_path: /etc/yanet2/auth/permissions.yaml
    permissions_refresh_interval: 5s
```

Omitting an interval or setting it to zero preserves startup-only loading.
A negative interval is rejected, including in audit and disabled modes.
Enabled mode requires valid initial policy files; audit and disabled modes do
not read them. Each enabled source refreshes independently. A failed read,
parse or permission glob compilation keeps its last valid data and is retried
on the next tick.
Logs identify the source on failure and recovery; successful polls are silent.

New admissions see account additions, group changes, disabled accounts and
permission grants or revocations without reconnecting. The caller still needs
a credential accepted by the configured authenticator. Authenticator refresh
behavior is unchanged. Already-running RPCs and streams are not interrupted.
An admission waiting to reach a server is authorized again against current
permissions when the server receives it.
Removing an account from the first provider allows lookup in later providers;
disabling it does not.

User and group permissions are published separately. An authorization may
observe different versions during a successful reload.

Write ordinary files through atomic rename. An empty valid document clears
that source; existing YAML parsing rules are unchanged. ConfigMap directory
mounts update asynchronously, while `subPath` mounts do not refresh. The poll
interval applies after delivery to the pod, not after updating the ConfigMap.
A failed reload can preserve old access indefinitely.

Deploy the new binary with the old configuration first, then enable polling.
Remove the new interval settings before rolling back to an older binary.

## The ready magic carries the module ABI version

The value a dataplane writes into its shared memory once an instance is ready
(`DP_CONFIG_READY_MAGIC`) keeps `0xDEAD10CC` in its high 32 bits, carries
`YANET_MODULE_ABI_VERSION` in bits 16–31 and a layout counter
(`DP_CONFIG_READY_LAYOUT`) in the low 16 bits, so every ABI bump changes it.
The value differs from every earlier one, so the dataplane and every process
that attaches to its shared memory must be deployed and restarted together:

- The cgo control plane, old or new, reports a dataplane of another version
  as one not yet initialised: `dataplane shared memory instance 0 is not yet
  initialised`, and the controlplane director gives up with `dataplane shared
  memory not ready` after its startup timeout.
- The native reader and the developer inspector `yanet-native` name both
  versions: `dataplane shared memory version differs: instance 0: dataplane
  module ABI version 0, this build reads <version>`, where `<version>` is the
  build's own module ABI version. Every dataplane from before the change reads
  as ABI version 0.

Every standalone binary that links the C control-plane library through cgo
(the controlplane, module control planes and operators that attach agents)
carries the value it expects and must be rebuilt from the new headers.
Dataplane plugins built against an older ABI version are rejected at load
and must be rebuilt too.

## The generic operator configures modules it does not link

A config entry of a generic operator instance may name the module's descriptor set in `descriptors`: a FileDescriptorSet as protoc writes it with `--descriptor_set_out`, installed by the module's package. The operator then resolves the method, its request and its reply from the set, so the stock binary configures a module built outside this tree. A file of the set resolves its imports in the set first, then among the files linked into the binary, so a set written without `--include_imports` serves too. An entry without `descriptors` works as before.

```yaml
configs:
  - name: example0
    method: modules.example.controlplane.examplepb.v1.ExampleService/UpdateConfig
    file: /etc/yanet2/example.d/default.yaml
    descriptors: /usr/share/yanet2/example.protoset
```

The module config file is written as for a linked module. A field whose linked type has a JSON form of its own, such as an address or a prefix, keeps that form, a key the descriptor lacks is ignored, and an enum takes its declared name or a number. A named set decides even for a module the binary links. Such an entry reads one thing the linked types do not: a oneof member, which the generated types ignore, is read by its field name. When a message of the set has a field that the binary's type with a JSON form of its own lacks, as the set of a newer module may, a value of that message is refused at load rather than published without the field: upgrade the operator.

Go callers of the framework pass the set as a new last argument of `operator.NewMethodRequest` and of the generic operator's `LoadRequest`, nil meaning the descriptors linked into the binary, and `operator.StaticTarget.Descriptors` names the set a target is resolved in.

## DSCP supports optional source prefixes

DSCP configs may add `source_prefixes4` and `source_prefixes6`. Destinations are
named `destination_prefixes4` and `destination_prefixes6`; the generic operator
retains `prefixes4` and `prefixes6` as YAML aliases. A config without sources
continues to match destinations only; no configuration migration is needed.
When both directions have prefixes, both must match. An empty config still
marks no packets. See [DSCP configuration](../modules/dscp/README.md).

An older generic operator with permissive YAML loading ignores source fields
and applies the legacy destination aliases and marking fields it understands.
Use those aliases for configs that older readers must consume. A config with
only source prefixes marks nothing on older code. Source filtering takes effect
when supporting code reapplies the configuration.

The protobuf destination fields are renamed with their existing field numbers;
regenerate API clients for the new names. The CLI uses `--source-prefix` and
`--destination-prefix`, retaining `--prefix` and `-p` as destination aliases.

The module's shared-memory layout changes. Upgrade and restart the dataplane
and control plane together; the shared-memory version prevents attaching
processes built against different layouts.

## Go and CLI configuration loaders tolerate additional keys

The generic operator's module YAML, the BIRD adapter, TLS key-pair and X.509
settings, and Rust CLI connection and module documents now ignore unknown
mapping keys. Known values still undergo type and domain validation. Existing
syntax, duplicate-key and document-count checks remain in place.

`xcfg.WithKnownFields()` and `xcfg.CheckKnownKeys()` remain available for
explicit validation, including checks of shipped configuration examples.
The L3B CLI's offline validation commands also retain their strict policy.
The native dataplane bootstrap parser is unchanged.

Upgrade the readers before deploying additional configuration fields.
Previously released readers retain their own behavior. Ignoring a field does
not implement it: it takes effect only after a supporting reader reapplies
the configuration. This does not make renamed fields or changed meanings
compatible.

## Weighted assignments change the shared worker layout

Worker assignments gain their rx service weight, which moves from the
dataplane's config parser through the shared worker records into the
counters API. The shared-memory config layout changes (`DP_CONFIG_READY_MAGIC`)
and the worker layout crosses the plugin boundary
(`YANET_MODULE_ABI_VERSION`), so the dataplane, the control plane and any
loaded plugins must be upgraded and restarted together: a control plane
from before the change refuses to attach to the new dataplane, and an
older plugin is rejected at load.

The workers counters response gains `weight` on each assignment; older
control planes serving new CLIs leave the field absent, which the
counters CLI renders as the default 1.

## FWState synchronization splits emission from reception

`SyncConfig` replaces its flat source, destination MAC and multicast/unicast
endpoint fields with two independent lists: a repeated `endpoints` list,
each entry carrying its own source and destination IPv6 address and a
destination port, drives emission, and a repeated `listeners` list, each
entry carrying a destination address and port, is the receive contract. An
carried update replaces both lists whole, an empty list clearing it, so
an update that keeps them carries them. Reception no longer derives from emission and
no longer requires a multicast Ethernet destination: a unicast listener
names the router's own address and receives point-to-point sync. A config
without listeners claims nothing. The shared-memory config layout changes,
so the dataplane and the control plane must be upgraded together.

The `dst_ether` field is gone: emitted sync packets leave their Ethernet
header zeroed, and the route module downstream of fwstate resolves and stamps
both MAC addresses. A fwstate config must sit in front of route in the
pipeline, and a multicast sync group needs a covering route whose next-hop
MAC is the derived multicast MAC (for example `33:33:00:00:00:01` for
`ff02::1`). The UDP source port of every emitted packet equals its
destination port, as before.

The CLI replaces `--src-addr`, `--dst-ether`, `--multicast` and `--unicast`
with a repeatable `--sync-endpoint SRC@DST:PORT` (for example
`fd00::1@ff02::1:9999`, the destination also accepts brackets) and a
repeatable `--listen-endpoint DST:PORT`; every update replaces both lists
whole, so one that names no endpoint or listener clears them. Where a
deployment previously relied on the multicast endpoint receiving, it must now
name the listener explicitly.
Mixed versions fail silently, not safely: protobuf keeps the unknown list
fields on each side, so a new client's endpoints and listeners are ignored by
an old service - a freshly created config then starts with synchronization
disabled - and an old client's flat slots are skipped by the new service,
whose empty-list update semantics then clear its lists. Upgrade `yanet2-cli`,
the control plane and the web UI together, with no mixed-version updates in
between.
## NAT64 configs are replaced as a whole

The NAT64 service now answers Unimplemented to `AddPrefix`, `RemovePrefix`,
`AddMapping`, `RemoveMapping`, `SetMTU` and `SetDropUnknown`; `UpdateConfig`
replaces the whole config instead. Those calls started from an empty config
for a name the control plane did not hold, so after a control-plane restart
the first of them replaced the full config the dataplane still ran with an
almost empty one. They also followed their own rules: a repeated prefix was
ignored, a repeated IPv4 address replaced its mapping, and removing a prefix
shifted the prefix indexes the mappings refer to.

- `yanet-cli-nat64 prefix`, `mapping`, `mtu` and `drop` are replaced by
  `yanet-cli-nat64 update --name <name> <file>`, whose file is the update
  request in YAML. A redirected `yanet-cli-nat64 show --name <name>` prints
  one to start from; keep it, since after a control-plane restart `show`
  knows nothing of the config the dataplane still runs:

  ```yaml
  config:
    prefixes:
      - 64:ff9b::/96
    mappings:
      - ipv4: 192.0.2.1
        ipv6: 2001:db8::1
        prefix_index: 0
    mtu:
      ipv4_mtu: 1450
      ipv6_mtu: 1280
    drop_unknown_prefix: false
    drop_unknown_mapping: true
  ```

  The file replaces the whole config: prefixes and mappings it leaves out
  are removed, an absent `mtu` takes the defaults shown, a value left out
  of a present `mtu` is 0, which turns that clamp off, and an absent flag
  is false. A prefix or an IPv4 address listed twice is rejected.
- Upgrade `yanet2-cli` together with the control plane: the old commands
  fail against the new control plane, and `update` against an older one.
- Scripts and clients of the retired calls send the whole config through
  `UpdateConfig`.

## dscp configs change only through a whole-config update

The dscp control plane now answers `AddPrefixes`, `RemovePrefixes` and
`SetDscpMarking` with Unimplemented; clients send the whole config with
`UpdateConfig` instead. Each of those calls started from an empty config
when the control plane did not hold the name, so after a control-plane
restart the first one replaced the full config the dataplane still ran.

`yanet-cli-dscp` replaces `prefix-add`, `prefix-remove` and `set-marking`
with `update`, which takes every prefix and the marking at once:

```bash
yanet-cli-dscp update --name dscp0 --prefix 10.0.0.0/24 --prefix 2001:db8::/32 --flag always --mark 46
```

- Upgrade `yanet2-cli` together with the control plane: an older CLI can
  no longer change a dscp config, and an older control plane does not
  serve `update`.
- Scripts that changed part of a config must keep the whole desired
  config and pass it to `update`: after a control-plane restart `show`
  knows nothing of the config the dataplane still runs.

## MPLS tunnels take the address family of their next hop

bird-adapter now picks the tunnel family and source address by the next
hop instead of the prefix: an IPv6 route with an IPv4 next hop (6VPE) gets
an IPv4 tunnel instead of an IPv6 one to the IPv4-mapped address, and an
IPv4 route with an IPv6 next hop gets the IPv6 source address. route-mpls
rejects a next hop whose source and destination belong to different
families.

- Restart the control plane after upgrading `yanet2-bird-adapter`. A
  running one keeps the tunnels the earlier adapter sent next to the new
  ones until then.
- `yanet-cli-route-mpls update` with `--src` and `--dst` of different
  families now fails.

## route-mpls updates no longer create a config

route-mpls `UpdateConfig` now changes an existing config only and answers
NotFound for a name the control plane does not hold, instead of starting
from an empty config. After a control-plane restart that empty start
replaced the full table the dataplane still ran with the first change.

- Upgrade `yanet2-bird-adapter` before or together with the control plane.
  The new adapter answers NotFound by sending its whole MPLS table; an
  older one keeps failing its MPLS updates. The Debian packages enforce the
  order; container deployments must follow it by hand.
- Scripts that create a config with `yanet-cli-route-mpls update` must run
  `yanet-cli-route-mpls create --name <name>` first.

## Web UI compresses ACL saves to gateways on other origins

The web UI now gzips an ACL config save for a gateway on another origin
too, as it already did for its own origin, and such a gateway must allow
it: from this version on it lets its trusted origins send
`Content-Encoding`. Upgrade every gateway that a standalone UI or the UI's
Gateway drawer reaches before the UI itself, or the browser refuses every
ACL save to an older gateway at its CORS preflight. The UI then shows a
network error with no HTTP status.

## Gateway HTTP checks a call before reading its body

The gateway's HTTP surface now authenticates and authorizes a call from its
`X-Yanet-Authentication` header and its TLS connection before it reads the
request body, so it reads no body of a call it refuses. A refused call gets
its status code and a plain-text message, a server-streaming call too,
where a stream used to answer 200 and then send an `error` event. A
refusal over HTTP/1 closes its connection, since the gateway does not read
the rest of a body it refused.

In enabled mode an anonymous caller may send a body of at most 1 MiB and
gets 413 beyond it. Any other call may send up to 256 MiB of JSON, as many
bytes as the gRPC servers accept for one protobuf message, which encodes
the same request in fewer bytes; an upload near that bound may have to go
over gRPC. A token that is not valid text no longer gets 400 up front: it
is checked like any other token.

## Gateway backends no longer receive the caller's token

The gateway now drops the `x-yanet-authentication` metadata from every call
it proxies to a module, device or operator backend; the rest of the
caller's metadata still reaches the backend. The gateway authenticates a
call before proxying it, and a process registered under a service's name
would otherwise collect the token of every caller. A backend of your own
that reads the token has to stop relying on it; none in this repository
does.

## Gateway HTTP authenticates calls to every service

With authentication in audit or enabled mode, HTTP calls to module, device
and operator services now pass the gateway's authentication and
authorization, as their gRPC calls always did; before, the HTTP server
called them without either. In enabled mode a caller the permissions do
not cover is refused with 403, so a web UI or a script that relied on the
open HTTP surface stops working until its callers are covered.

A browser covers itself with a client certificate over HTTPS, see below. A
browser on a plaintext HTTP listener carries no certificate and calls as
the user `anonymous`, which gets only the permissions the permissions file
grants it; those permissions apply to anonymous gRPC callers as well. The
gateway warns at startup when a plaintext HTTP listener runs under an
active policy. A script authenticates with the `X-Yanet-Authentication`
header, the HTTP counterpart of the gRPC metadata of the same name.

## Gateway HTTPS asks browsers for a client certificate

With an x509 authenticator configured, the gateway's HTTPS listener now
asks every client for a certificate, as its gRPC TLS listener does, and
the gateway authenticates a browser call by it. A browser
holding a certificate from a trusted authority shows its certificate
picker on the first visit; a client without one is still served as an
anonymous caller. Without an x509 authenticator the listener asks for no
certificate, as before. An x509 authenticator may now run with
`server.http.tls` alone, without a gRPC TLS listener.

Two HTTPS clients that used to be served change with it, as on the gRPC
TLS listener: a client presenting a certificate from an authority outside
the pool fails the handshake, and in enabled mode a trusted certificate
whose name no identity provider knows is refused with 401 instead of being
served as anonymous. A browser keeps the certificate of its connection
until it reconnects; expiry and revocation still apply to every call.

The web UI now sends its API calls with the browser's credentials, and a
gateway on another origin must allow them: from this version on it answers
its trusted origins with `Access-Control-Allow-Credentials: true`. Upgrade
every gateway that a standalone UI or the UI's Gateway drawer reaches
before the UI itself, or the browser rejects the older gateway's
responses.

## Gateway HTTP rejects cross-origin browser calls from untrusted origins

The gateway's HTTP server no longer sends `Access-Control-Allow-Origin: *`.
A cross-origin browser POST is now rejected with 403 unless the page's
origin is listed in `server.http.trusted_origins`, and only a listed origin
gets CORS headers. Same-origin pages, the web dev proxy and clients that are
not browsers, such as curl and scripts, are unaffected.

A web UI served from another origin than the gateway, a standalone UI or a
gateway added to the UI's Gateway drawer, stops working until every such
gateway lists the UI's origin:

```yaml
gateway:
  server:
    http:
      endpoint: "[::1]:8081"
      trusted_origins:
        - "https://yanet-ui.example.net"
```

Each entry is a bare `scheme://host[:port]`; anything else fails the config
load. The deprecated `server.http_endpoint` has no place for origins, so a
gateway still on it moves to the `server.http` section to trust one.

## TLS key pairs move into `key_pairs` and rotate without a restart

Every certificate and private key is now given as a `key_pairs` list
instead of `cert_file` and `key_file`: in the gateway's `server.grpc.tls`,
`server.http.tls` and deprecated `server.tls`, and in every client `tls`
block (`gateways[].tls` of the operators, `route_operator_tls` of the BIRD
adapter). Each entry names a loader type and its settings, and `file` is
the only type. `ca_file` and `server_name` stay as they are. Rewrite

```yaml
tls:
  cert_file: /etc/yanet2/tls/server.pem
  key_file: /etc/yanet2/tls/server.key
```

into

```yaml
tls:
  key_pairs:
    - type: file
      config:
        cert_file: /etc/yanet2/tls/server.pem
        key_file: /etc/yanet2/tls/server.key
```

A gateway TLS listener needs at least one entry, so a gateway config left
with only the old keys fails to load and names the listener. A client may
give no entry and then presents no certificate, and an operator `tls`
block left with only `cert_file` and `key_file` dials without one, since
the old keys are ignored like any unknown key. Keep `cert_file` and
`key_file` next to `key_pairs` through the package upgrade, as the older
binaries ignore `key_pairs` and the newer ones the old keys, and drop the
old keys afterwards. BIRD adapter releases that reject unknown keys must
move `route_operator_tls` to `key_pairs` together with the package.
An unknown key-pair `type` still fails the config load; additional keys
under `config` are ignored. Environment overrides cannot reach the settings under
`config`, so key pair paths are YAML-only.

The files are reread without a restart. The gateway and every client
reload an entry on the first handshake an hour after its last try, the
gateway also on a metrics scrape, and on every handshake while its
certificate expires within the hour or already has. A loaded pair replaces
the current one only when it parses, its key matches and it is valid now.
A pair not yet valid waits and takes over at its start without another
read; anything else keeps the current pair, with a warning naming the
source once per content. Replace the files by rename or by swapping a
symlink: a key and certificate written one after the other may be read
half written, which keeps the old pair until both files match at a later
reload. Startup still fails on an unreadable or mismatched pair, and a
pair outside its validity period still loads, with a warning.

The gateway serves the first entry that is valid and that the client
supports, else the first entry. A client presents the first entry that is
valid and that the server's request accepts, else no certificate, so an
expired client certificate leaves its calls anonymous instead of failing
the handshake.

A gRPC connection keeps the client certificate of its handshake, while the
x509 authenticator checks that certificate on every call. Set
`server.grpc.tls.max_connection_age` to make every client reconnect:

```yaml
gateway:
  server:
    grpc:
      tls:
        endpoint: "[::1]:8443"
        max_connection_age: 1h
        key_pairs:
          - type: file
            config:
              cert_file: /etc/yanet2/tls/server.pem
              key_file: /etc/yanet2/tls/server.key
```

Once a connection reaches that age, varied by up to 10% either way, the
gateway sends GOAWAY: calls and streams in flight run to completion and the
client reconnects on its next call. That listener also refuses TLS session
resumption, which would carry an old client certificate over. The key is
off by default, and a gateway with an x509 authenticator warns at startup
while it is unset. Under `server.http.tls`, negative, or positive but under
a second, it fails startup.

Deploy a renewed client pair more than the reload interval plus 1.1 times
the connection age before the old one expires, 1h + 1.1 × 1h = 2h06m with
the example above: the first handshake an hour after the last reload picks
the pair up, and within 1.1 times the age every older connection has had
its GOAWAY, so new calls go out presenting the new pair. A stream already
running at the GOAWAY keeps its connection until it ends, since its
identity was checked when it started. Renewing a day ahead satisfies this
with room to spare. A server pair only needs the hour, since clients check
the server certificate at the handshake alone.

To move client certificates onto a new CA:

1. Add the new CA to the x509 authenticator's `ca_sources` on every
   gateway; the gateway reloads them by itself.
2. Replace the pair files of every client with a certificate from the new
   CA, as for a renewal, without a restart. A second `key_pairs` entry, a
   config change and so a restart, is needed only while a client talks to
   gateways that do not all trust the new CA yet. A client then presents
   the first entry whose issuer the gateway's request names, so the two
   CAs need distinct subject names.
3. Drop the old CA from `ca_sources` last.

To move the gateway's server certificate onto a new CA, add the new CA to
the `ca_file` of every client first, which a client reads only when it
starts, then replace the gateway's pair files.

Two gauges follow a rollout, see [gateway TLS metrics](metrics.md#gateway-tls-metrics):
`gateway_tls_certificate_not_after_seconds` for the certificates the
gateway serves and `auth_x509_client_certificate_not_after_seconds` for
those its clients present.

## Gateway listeners move into `grpc` and `http` sections

The gateway's `server` block now configures each protocol in a section of
its own, `grpc` and `http`. A section takes an optional plaintext `endpoint`
and an optional `tls` listener with its own `endpoint` and `key_pairs`, so
plaintext and TLS can run side by side while clients move to TLS one at a
time.

The old `endpoint`, `http_endpoint` and `tls` keys keep working as
deprecated aliases until #2983 removes them, and the director logs a
warning naming every one it finds. `endpoint` maps to `grpc.endpoint` and
`http_endpoint` to `http.endpoint`; with `tls` set, both turn into the TLS
listener of their section instead, as before. `[::1]:8080` stays the gRPC
default only while neither `endpoint` nor `grpc` is given. A section
replaces the old keys of its protocol, so old keys left beside it are
ignored and named in the warning.

The packaged `default.yaml` keeps the old keys until #2983, so it logs the
warning, and the new sections appear in it as a commented example. A site
config kept by dpkg keeps its old keys and keeps working; to move it,
rewrite for example

```yaml
gateway:
  server:
    endpoint: "[::1]:8080"
    http_endpoint: "[::1]:8081"
    tls:
      key_pairs:
        - type: file
          config:
            cert_file: /etc/yanet2/tls/server.pem
            key_file: /etc/yanet2/tls/server.key
```

into the same listeners:

```yaml
gateway:
  server:
    grpc:
      tls:
        endpoint: "[::1]:8080"
        key_pairs:
          - type: file
            config:
              cert_file: /etc/yanet2/tls/server.pem
              key_file: /etc/yanet2/tls/server.key
    http:
      tls:
        endpoint: "[::1]:8081"
        key_pairs:
          - type: file
            config:
              cert_file: /etc/yanet2/tls/server.pem
              key_file: /etc/yanet2/tls/server.key
```

Adding `grpc.endpoint` on another address then serves plaintext gRPC beside
TLS for the clients that have not moved yet. An x509 authenticator needs
a TLS listener to ask for client certificates, and plaintext callers stay
anonymous.

Environment overrides follow the keys: `YANET_GATEWAY_SERVER_GRPC_ENDPOINT`,
`YANET_GATEWAY_SERVER_GRPC_TLS_ENDPOINT`,
`YANET_GATEWAY_SERVER_GRPC_TLS_MAX_CONNECTION_AGE` and so on for the
sections, while key pair paths are YAML-only. Once a config uses a section,
overrides of that protocol's old keys are ignored like the keys themselves.
Until #2983, `YANET_GATEWAY_SERVER_HTTP_ENDPOINT` names both
`http_endpoint` and `http.endpoint`, and setting it fails startup.

## Route operator separates device exclusions from unresolved nexthops

`route_operator_fib_unresolved_nexthops` now counts route records whose
nexthops are absent from the full neighbour snapshot. Healthy routes on
foreign devices no longer inflate this metric. The new
`route_operator_fib_device_excluded_routes` gauge counts resolved route
records excluded by the gateway's device restriction, with `gateway` and
`module` labels.

Both metrics are latest-build gauges: subsequent builds replace their
values, including resetting them to zero. They are not counters or
confirmations of successful gateway programming. Missing neighbours have
unknown device ownership, so do not sum per-gateway unresolved series as
unique global losses. No configuration migration is needed.

## Pdump adds an optional capture rate limit

Pdump now supports an optional `rate_pps` setting with one best-effort
rate/burst budget per config shared across all workers. The accepted range
is 0..1,000,000 pps, inclusive. New configs default to zero (unlimited),
so existing configurations do not need a rate setting. Omitting the rate
on an update preserves its current value. Burst is automatic and global,
not per worker. See
[shared capture limit](ring.md#shared-capture-limit) for replacement,
recommit and `pdump_rate_skipped` counter semantics.

The private shared-memory pdump config layout changed. Rebuild the
dataplane, pdump plugin and CGO control-plane binaries from the same
revision, then stop the old dataplane and all processes attached to its
shared memory in a coordinated maintenance window. Remove stale
`/dev/hugepages/yanet*` mappings only after those processes have stopped,
then restart the rebuilt components and reapply configuration. Do not mix
old/new binaries or reuse pre-upgrade shared memory. For source builds,
run `meson compile -C build` to rebuild C archives and CGO dependency
fingerprints, then rebuild standalone CGO executables. The plugin interface
ABI does not version this private layout; there is no mixed-version
negotiation or rolling compatibility here.

## Pdump capture moved onto named ring objects

Pdump no longer sizes a private per-worker ring. A config captures into a
pre-existing ring object instead, created once and named.

The record layout and the shared-memory config it lives in changed
together, so upgrade the dataplane and the control plane in the same
maintenance window — a dataplane still running the old private-ring code
cannot read a config the new control plane writes, and vice versa. Clear
any stale `/dev/hugepages/yanet*` files from before the upgrade.

1. Create the ring before creating or updating any pdump config that
   captures into it:

   ```bash
   yanet-cli-ring create --name captures --capacity 1MiB
   ```

   The pdump web page can create a ring from its own UI as well. Pdump
   binds only to a ring of at least 128 KiB per worker, so every record
   fits whatever the snaplen; a smaller ring is refused
   (`InvalidArgument`).

2. Pass the ring's name instead of a size. `ring_size` and `--ring-size`
   are gone, along with the web ring-size input; `ring_name` /
   `--ring-name` (the web config dialog's ring field) replaces them. It
   is required when a config is created. An update that omits it keeps
   the config's currently bound ring; passing it explicitly empty is
   rejected.

   Rings allocate in the pdump module's own agent arena, not a separate
   reserve. A deployment that overrides pdump's `memory_requirements`
   (16 MiB by default before this change) must raise it to cover its
   rings; the packaged default is now 128 MiB.

Old automation that still passes `--ring-size`, or that creates a config
without naming a ring, now fails: an absent or empty ring name is
rejected (`InvalidArgument`), and a name that does not match a published
ring is rejected (`NotFound`). Nothing is created on either failure.

A ring linked by a published pdump config cannot be deleted — delete the
config first. As before, deleting a config ends its capture streams; open
readers do not keep the ring from being deleted. Deleting a config never
deletes the ring it captured into.

A capture stream no longer replays the records a ring already held
before the stream started — including a stream reopened after rebinding
a config to another ring. It starts at the ring's current position. A
same-object config update (filter, snaplen or mode, ring kept) still
carries its stream and cursor forward without a reset.

PCAP and PCAPNG files pdump's CLI writes always carry a 65535 header
snaplen now, independent of the configured capture snaplen.

Field 4 is removed and reserved, not renumbered: a new control plane
simply ignores an old CLI's `ring_size` as an unknown field, and since an
old CLI cannot send `ring_name`, its create fails with
`InvalidArgument`; an old CLI's `show` just lacks the ring. Upgrade
`yanet2-cli` together with the control plane.

## Balancer2 scaffold and CLI removed

The unused `modules/balancer2` scaffold, the
`modules.balancer2.controlplane.balancerpb.v1.Balancer` protobuf service,
`yanet-cli-balancer2`, and the unsupported root `balancer.yaml` example
have been removed. The generic operator no longer links those request
descriptors. Configurations targeting the removed service are rejected.

Remove references to the old CLI and service from automation before
upgrading. The existing `l3b` module and `yanet-cli-l3b` remain unchanged,
but are not wire- or YAML-compatible aliases for Balancer2. Translate only
operations supported by their actual API; renaming the binary or module
does not convert a configuration. This removal does not establish complete
feature parity between the two surfaces.

## FWState updates carry field presence

Upgrade the fwstate control plane and the web UI before using the new CLI.
`UpdateConfigRequest` no longer has `update_mask`, `clear_multicast` or
`clear_unicast`. The map names, sync ports and timeouts are `optional` fields
instead. A request changes only the fields it carries, zero and empty values
included, and an absent field keeps the stored value. The service merges the
carried fields under its mutation lock, so updates to different fields
preserve each other. A request naming only the config creates a missing one
with defaults.

An explicit zero port disables its endpoint and clears the endpoint address.
The CLI encodes `--no-multicast` and `--no-unicast` this way. A request that
carries an endpoint address together with a zero port for the same endpoint
is rejected. `ShowConfig` JSON now includes zero ports and timeouts.

Mixed versions misbehave. An older CLI talking to the new service loses
explicit zeros, so `--no-multicast`, `--no-unicast` and zero timeouts do
nothing. The new CLI talking to an older service gets the legacy merge, where
supplying one endpoint disables the other and a zero port keeps the stored
one.

## Controlplane systemd unit became a template

`yanet2-controlplane.service` is replaced by the template
`yanet2-controlplane@.service`. The instance name selects the config:
`yanet2-controlplane@<name>` runs `/etc/yanet2/controlplane.d/<name>.yaml`.

Upgrading does not stop or disable the old unit, so its process keeps holding
`[::1]:8080` and `/dev/hugepages/yanet`. Enabling an instance before removing
it gives you two control planes fighting over both. On each host:

1. Retire the old unit:

   ```bash
   systemctl disable --now yanet2-controlplane.service
   systemctl daemon-reload
   ```

2. Move the site config into place. The old unit read
   `/etc/yanet2/controlplane.yaml`, which nothing reads any more:

   ```bash
   mv /etc/yanet2/controlplane.yaml /etc/yanet2/controlplane.d/default.yaml
   ```

   The packaged example moves itself from
   `/etc/yanet2/controlplane-default.yaml` to
   `/etc/yanet2/controlplane.d/default.yaml` during the upgrade, so it is
   already there if you never wrote a site config. It logs at `debug` and
   binds `[::1]:8080` — review it before running it in production.

3. Enable the instance. No instance is enabled by the package:

   ```bash
   systemctl enable --now yanet2-controlplane@default
   ```

Instances are grouped under `yanet2-controlplane.target`, which the operators
order against, so `systemctl restart yanet2-controlplane.target` reaches every
running instance.

Running more than one instance needs per-instance listener endpoints
(`grpc` and `http`, or the deprecated `endpoint` and `http_endpoint`) and
`memory_path` values in each config, and the operators point at
`[::1]:8080` in their own configs.

## `instance_id` is now mandatory on the gateway and on every module and device

The gateway and every module or device block in the controlplane config now require an explicit `instance_id`, naming which dataplane instance that entry serves. `0` remains a perfectly valid value, it just has to be written down. A config that omits `instance_id` anywhere it applies fails to load, and the director refuses to start.

This is a dpkg conffile, so an upgrade preserves your site-modified copy of `/etc/yanet2/controlplane.d/<name>.yaml` unchanged. Since every config written before this change predates `instance_id`, the director will refuse to start right after the package upgrade until you edit it in.

The same change also makes the module and device list exhaustive: a module or device left out of the config is no longer started at all, and no longer attaches a shared-memory agent. Before this change every bundled module started regardless of whether the config mentioned it, defaulting to instance 0 — which is the production defect this fixes. Add an explicit block for every module and device you actually rely on; do not assume the old implicit set still starts.

1. Add `instance_id` to the `gateway:` block and to every `modules:`/`devices:` entry in your site config:

   ```yaml
   gateway:
     instance_id: 0
     server:
       endpoint: "[::1]:8080"
     ...
   modules:
     route:
       instance_id: 0
       ...
   devices:
     plain:
       instance_id: 0
       ...
   ```

2. Add a block for every module and device your deployment actually uses, even if it previously relied on the implicit default set. Use the packaged `/etc/yanet2/controlplane.d/default.yaml` as the worked example of the new shape — it lists every bundled module and the `plain`/`vlan` devices with `instance_id: 0`, but omits `trafgen`. If your deployment uses the trafgen device, add its `instance_id`-carrying block yourself; the packaged example does not do it for you.

## Firewall state moved to named fwstate-map objects

Stateful ACL setups no longer link an ACL config to a fwstate config through
the gateway. State tables are standalone `fwstate-map` objects created by
name, and both the ACL and fwstate module configs reference them by name.

1. Add the `fwstate` module to the controlplane config. It attaches its own
   agent and hosts the fwstate and fwstate-map services; the ACL agent no
   longer serves them. A stateful setup whose config does not list the
   `fwstate` module silently loses those services:

   ```yaml
   modules:
     fwstate:
       instance_id: 0
       memory_path: *memory_path
       memory_requirements: 8GB
   ```

   The fwstate-map objects linked by acl and fwstate configs allocate in
   this module's agent zone — size `memory_requirements` for the state
   tables.

2. Provision the maps with the new CLI, one per address family, and record
   the names:

   ```bash
   yanet-cli-fwstatemap create --name fw4 --kind v4
   yanet-cli-fwstatemap create --name fw6 --kind v6
   ```

   Map introspection (list, stats, entries, layer rotation) lives in
   `yanet-cli-fwstatemap`; the fwstate CLI keeps only its config commands,
   and the fwstate service no longer serves `GetStats`/`ListEntries`.

3. Reference the names from both modules — `map_name_v4`/`map_name_v6` on
   the fwstate config (both required), `fwtable_name_v4`/`fwtable_name_v6`
   on the ACL config (optional; an empty name means that family's
   CHECK_STATE finds no state). The old link workflow (the `LinkFWState`
   RPC, the CLI link subcommand, the web link tab) is gone.

An update naming a map that is not published is rejected, and a map cannot
be deleted while any published module config links it — update or delete
the linking module first. The proto field renumbering on the two rewritten
services means an old CLI against a new control plane misdecodes requests:
upgrade the `yanet2-cli` package together with the control plane.

## CLI flags follow one dictionary

The file a command consumes is its positional argument now. Five flags are
gone without an alias:

```bash
yanet-cli-acl update --name acl0 acl0.yaml                    # was --rules
yanet-cli-mirror update --name mirror0 mirror0.yaml           # was --rules
yanet-cli-route fib update --name route0 route0.yaml          # was --rules
yanet-cli-unrdup update --name unrdup0 unrdup0.yaml           # was --config
yanet-cli-device-trafgen upload --name gen0 replay.pcap       # was --pcap
```

`yanet-cli-counters` takes its name patterns as positional arguments
(`yanet-cli-counters 'rx_*' --device eth0`), `--name` is gone.
`yanet-cli-dscp set-marking --flag` takes `never`, `default` or `always`
instead of `0`, `1`, `2`.

Every short letter means one thing in every binary: `-n` name, `-d`
device, `-p` pipeline or prefix, `-f` function, `-c` chain, `-t` tag.
Check scripts that pass `yanet-cli-acl metrics-rules -c`: it selects a chain
now, and the config is `--name`. The other displaced letters (`-t` in
counters, `-f` and `-s` in pdump) and the spellings `--config` on `acl metrics-rules` and
`--prefixes` on `decap update` keep working as hidden aliases for one
release.

## Mirror rule files spell the wire request

`yanet-cli-mirror update` reads the shape the generic operator pushes and
`show` prints, exactly like forward: a rule carries an `action` object
(`target`, `mode`, `counter`) and its `devices` as named objects. The
previous flat rule form is refused, and `--format json` prints the wire
message.

## Counter name filters use glob syntax

`CountersService.ByTags.query`, the positional patterns of
`yanet-cli-counters`, and the C counter-query API now use whole-name globs
instead of Rust regular expressions. Update regex prefixes such as `rx.*`
to `rx*`, and `rx_.*` to `rx_*`. A dot is literal; regex anchors and grouping
have no special meaning.

The Go RPC and CLI follow `path.Match`: `*` matches a sequence of non-slash
characters, `?` matches one non-slash Unicode character, `[a-z]` matches a
range, `[^a]` negates a class, and backslash escapes the following character.
Dots, braces and commas are literal; `{rx,tx}` is not an alternation.
Multiple patterns are ORed without duplicate output; an empty query selects
every counter. Quote shell patterns, for example
`yanet-cli-counters 'rx*' 'tx*' --device eth0`.

RPC requests accept at most 64 patterns of at most 512 bytes each. Every pattern
is checked, including those following `*`; malformed patterns and NUL bytes
return `InvalidArgument`. Clients requesting literal names must backslash-escape
the glob metacharacters `*`, `?`, `[` and `]`, and backslashes themselves.

Duplicate tag keys and requests exceeding the tag-count limit now return
`InvalidArgument` instead of `Internal`, matching other invalid tag inputs.

The retained C API uses libc `fnmatch` with `FNM_PATHNAME` and leaves the
caller's locale unchanged. Character classes, ranges and multibyte matching
therefore follow that locale. It has no pattern-count limit; the 512-byte
bound still applies. The Rust regex library and its Cargo build dependency
have been removed.

The C and Go syntaxes intentionally differ. In C, `[!a]` negates a class,
`[[:digit:]]` is a POSIX character class, and bracket expressions cannot
match `/`. Go uses `[^a]`, has no POSIX named classes, and can match `/`
with `[/]`. C leaves malformed-pattern behavior to libc (for example, an
unclosed `[` is literal in glibc); Go rejects malformed patterns. No C
compatibility layer translates patterns into the Go dialect.

## L3B v1 session timeouts are in milliseconds

`session_timeouts` of an L3B v1 virtual service takes milliseconds and took
seconds before. Multiply every configured nonzero value by 1000: `udp: 300`
becomes `udp: 300000`. Each omitted or zero field uses 60000 ms. Update gRPC
clients that send seconds as well. The largest value is 4,294,967,295 ms, and
the deadlines the v1 API reports stay in nanoseconds.

The field keeps its size and place in the shared memory, and the module ABI
version does not change. A control plane and a dataplane of different builds
therefore attach to one shared memory and read one value in different units.
Update both and restart them together: a new control plane with an old
dataplane makes every timeout 1000 times longer, an old control plane with a
new dataplane makes every timeout 1000 times shorter. On rollback, restore
the values in seconds.
