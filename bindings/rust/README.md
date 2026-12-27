# Rust module SDK

A cargo workspace, separate from the CLI workspace at the repository root,
with its own `Cargo.lock` and `rust-version = "1.100"`, for writing
dataplane modules in Rust: the boundary crate both sides of the SDK
share, the C bindings with the dataplane runtime, the derive, the
module-crate facade and the packet header views. The control plane that
builds, publishes and reads the configurations is the native Go one
(`controlplane/native`), over the Go views generated from the layouts.

| Crate | Environment | Role |
|-------|-------------|------|
| `yanet-shm` | `no_std`, no `alloc` | the provenance root, relative-pointer field types, `Opaque`, `Mutex` with guard-bound access to plain shared state, the slots of an exact-match index and the `HashIndexRef` lookup, `ShmLayout` leaves (the fixed-width integers and their atomics, `isize`, and the IPv4 and IPv6 addresses of `core::net`, whose layout the build checks) |
| `yanet-sys` | `no_std`, no `alloc` | the C bindings of the SDK, modules mirroring the C tree, one bindgen output (generated into `OUT_DIR`, only here) and one module per C library: `common` (the LPM type, whose pages a prepare step resolves to the `LpmRef` a handler looks keys up through, by an array, a `core::net` address of the key's length or a key type of a module, and the exact-match `HashIndex`, whose slots a memory context of its own holds), `counters` (the counter value address), `dp` (bindings of `lib/dataplane`, the `Module` trait, `Cx`/`CommitCx`/`ObjectCommitCx`, the `Refusal` a prepare step returns to refuse the generation with an errno, `Batch`/`Packet` with the packet operations (allocation, copy, freeing, resizing, parsing, tunnels), counters, devices and object links (`ObjectLink`, resolved through `ModuleCx`), slices of linked objects (`ObjectSlice`, which a prepare step makes over configuration entries naming their link through `AsObjectLink` and a call opens to `ObjectsMut`, each object's configuration and opened value by index, in turn or in two parts), an object's own counters (`ObjectCounter`, resolved by the object's prepare step through `ObjectCommitCx`), counter layouts, which declare whether a counter counts or holds a level (`u64` and `Traffic` counts, a `Gauge` level and `[T; N]` values under one name), and the `BoundCounter` view a call opens to read and add, which also takes from a gauge, picks a value of `[T; N]` by a constant index and binds to a caller's cells through `BoundCounter::new`, per-worker state (`PerWorker<T>` slots and `PerWorker<[T]>` regions, one block per worker, and `PerWorker<R>` of a record, one whole record per worker, whose `VSlice<T>` descriptor, the dataplane's `shm_vmap_desc`, names a run of values in one block or in several extents the dataplane maps into one range, at the address the mount of the item writes into the descriptor, which a prepare step reads and refuses with `EINVAL` when it is null or the extents do not hold the values; state is reached only through a handle a prepare step makes with `PrepareCx`, a `WorkerSlot`, `WorkerSlice` or a component's prepared value, which the handler opens with `Cx::split`, a run to a plain `&mut [T]`, whose claims are its blocks' linear ranges; a configuration's `VSlice<T>` resolves to `&[T]`; the `Storage` trait, which names the record of a field type, `RecordOf`, which spells it, and the `Record` trait, which the wrappers prepare a record by; `Open`, what a call opens a prepared value to, with the commit hook's refusal of the generation with `EINVAL`, which the publisher reports with the module or object and the worker, on a value two of whose handles lend one block, found with a fixed buffer of 512 claims on the stack, in one walk and `O(C log C)` for `C` claims up to it, and beyond in `⌈C / 512⌉` passes, each walking every claim; a module's prepare finds its worker through the dp shim's `yanet_sys_dp_module_worker_idx`, an object's reads its context's; no author API names a worker index or count), the `Object` trait, the handler runtime, `export_module!` and `export_object!`); the C shim of the dataplane |
| `yanet-sdk-derive` | proc macro | `#[derive(ShmLayout)]`: the layout contract check; `#[derive(Open)]`: the prepared twin of a call view; `#[derive(Storage)]`: the same twin plus the component's placement-free record and its preparation |
| `yanet-sdk` | `no_std`, `forbid(unsafe_code)` | the module-crate surface: `Module`, `Object`, contexts, batches, field types (`Mutex` and its `MutexGuard`, `HashIndex` with its `HashIndexRef`, `Counter`, `TaggedCounter`, `TaggedCounters` with its prepared `TaggedCountersRef` handle, `ObjectCounter`, `Device`, `PerWorker<T>`, `PerWorker<[T]>` and `PerWorker<VSlice<T>>` with their prepared `WorkerSlot` and `WorkerSlice` handles, the `Storage` trait of a component's fields with `RecordOf`, the `Record` trait and the `VSlice` descriptor of a record's or a configuration's slice, `ObjectRef`, `ObjectSlice` with its `ObjectsMut` view and `AsObjectLink`, `Open`, `BoundCounter`, also over a caller's cells, ...) and the derives `ShmLayout`, `Open` and `Storage` |
| `yanet-sdk-fixture-layout` | `std` | the layout target of the fixture modules: an executable that retains their roots, whose DWARF shmgen generates the Go views from |
| `yanet-sdk-plugin` | `no_std` | a dataplane plugin's runtime: the panic handler (C `abort`), `export_module!` and `export_object!`, so a plugin is a `#![no_std]` cdylib of one line (a module's line lists the object types its plugin carries; an object type that ships without a module is a plugin of its own), built under `--profile plugin` (`panic = "abort"`) |
| `yanet-sdk-testing` | `std`, dev-only | the block arena (one region, as one mapping) and resolving context of the tests that lay dataplane memory by hand, Miri included |
| `yanet-sdk-fixture` | library `no_std`, `forbid(unsafe_code)` | minimal modules, `Fixture` (a test program whose mode word selects what it does with a batch), `Tally` (a prepared value and counters, those of tagged registries included, by id among them), `Fib` (forwards by a route FIB of two C LPM tables), `Assign` (classify), `Hosts` (counts by an exact-match `HashIndex`), `Stash` (writes a linked `State`), `Sweep` (writes a slice of linked `State`s, past the claims the commit's check keeps at once), `Replica` (adds the cells of a configuration's `VSlice` table to each worker's own run of 152-byte cells, both spanning several extents) and `Peek` (compares packets with the cells of a linked `Shelf` and adds those that match to its sums), and the object types `State` (atomic slots and their prepared seed, and a counter of its own that `Stash` keeps as a gauge) and `Shelf` (cells and atomic sums in `VSlice`s spanning several extents, which its prepare step resolves), with no Rust tests: its Go tests are in `tests/dataplane`; their plugins `lib{fixture,tally,fib,assign,hosts,fixture_state,stash,sweep,replica,peek}_dp.so` and `libstash_state_plugin.so` (`Stash` with `State`, named outside the loader's pattern) are examples of one line over `yanet-sdk-plugin`, built on request (`--features plugin`, `--profile plugin`) |
| `yanet-packet` | `no_std` | packet header views, extractable to its own repository |

## Building modules and linked objects

In the [layout target](../../controlplane/native/cmd/shmgen/README.md#rust-layout-target),
retain `ModuleConfig<<MyModule as Module>::Config>` and declare a
`yanet_sdk::layout::ModuleBinding<MyModule>` constant field initialized
by `yanet_sdk::layout::module::<MyModule>()`. The module impl supplies
both the registered name and the configuration. The binding lives only
in the layout ELF. Generate the complete allocation, including any gap
between header and body, with `-module module_type=MyModuleRoot,MyHandle`.
For state, retain `ObjectConfig<<State as Object>::Config>` and use
`ObjectBinding<State>`, `object::<State>()` and
`-object state_type=StateObject,StateHandle`. A direct `state: ObjectLink<State>`
gives the module root a `LinkState(name)` method. It records a link to the
registered type by name, not a pointer to a particular allocation.
For `type Config = ObjectLink<State>` the method is `Link(name)`.
Initialize each link during fill; zero is a valid index, not an unset marker.
As with `cpconfig.LinkObject`, repeated names reuse their index. A different
name adds another dependency; assigning the index never removes the old one.

Use [`-release module_type`](../../controlplane/native/cmd/shmgen/README.md#generated-release)
to generate the complete `ReleaseResources()` method for standard storage.
For custom ownership, omit the flag and implement
`func (m *MyModuleRoot) ReleaseResources()` for the children of the body
and any control-plane suffix in the package containing the generated root.
Build in place with `sdk.BuildModule(owner, name, func(m *MyModuleRoot) error { ... })`.
The header is initialized and the body starts empty. Attach each resource
as soon as acquired: a failed fill calls the same `ReleaseResources` as normal
retirement. Do not copy relative pointers or free the header or root.

`sdk.BuildObject` has the same contract with its own `ReleaseResources`.
Once a build succeeds, even before publication, treat `Body()` as a
read-only loan. Only explicit synchronization protocols permit updates
to live state. Never change geometry, links or worker-owned data through
the loan. Go cannot revoke a pointer or enforce deep immutability.

Publish the two owners' `Header()` values independently with
`cpconfig.UpdateObjects` and `cpconfig.UpdateModules`. The object must
exist when publishing the module, not when constructing it. Replacing a
module does not retire the object. Keep each owner until `Free()` succeeds,
including when publication fails. A live generation prevents release;
retry after it drains. A successful free invalidates all loans, makes
both accessors return nil and makes further frees harmless.
Keep the mapping and agent valid throughout. Neither the owner nor its
loans protect the arena against another attachment under the same name.

To read a published pair, pin a generation once and pass it to
`sdk.LookupModule[MyModuleRoot](gen, name)` and
`sdk.LookupObject[StateObject](gen, stateName)`. Either returns nil if the
name is absent or invalid. Both borrow the original allocation, including
any [control-plane suffix](../../controlplane/native/cmd/shmgen/README.md).
Use only matching layouts. Keep the pin through the last read or guarded
publication. Never run construction or cleanup through a borrowed root.
Reattaching does not recover the previous publisher's release rights.

## Objects

An object type (`Object`, `export_object!`) is state the control plane builds,
publishes by name and releases. A module configuration links it by type and
name in an `ObjectLink` field, which the handler and the prepare step resolve
to the object's configuration in the running generation. The module's prepare
step reads the object's prepared value and makes an `ObjectRef` of it, which
the handler's call opens; a slice of configuration entries that each link an
object is one `ObjectSlice`, which the call opens to `ObjectsMut`, the
objects' configurations and opened values by index: `Object::prepare` makes
the value per worker context, run by the object type's commit hook, which `export_object!`
registers only for a non-zero-sized value. An object's counters of its own are
`ObjectCounter` fields, which readers find by the object's type and name and C
carries over to an object of the same type and name that replaces it; only the
object's prepare step resolves one, into a `CounterRef` its prepared value
keeps for the handlers of the modules linking it. An object type ships in the
plugin of a module that lists it,
`export_module!(name = .., module = .., objects = [<type> = <path>])`, as a C
module's plugin carries its object types, or in a plugin of its own through
`export_object!`: every plugin exports one `yanet_module_abi_version`.

The [state builder](../../controlplane/native/sdk/sdkfixture/state.go) fills
a generated `StateObject` in place and returns a `*StateHandle`. Use
`sdk.BuildObject` rather than allocating a Go value: the body offset comes
from Rust and the shared-memory allocator satisfies alignments above eight
bytes. Never infer the body address from the size of `layout.CpObject`.

Choose the shape of one worker's state in Rust. `PerWorker<[T; N]>` is a
single fixed-size slot, `PerWorker<[T]>` is a runtime-length slice and
`PerWorker<R>` of a component's record holds one whole record per worker,
whose `VSlice<T>` runs may span several blocks. Regenerate views with the
matching `shmgen`.

### Worker components

When a component's borrows supply every input, declare the algorithm once:

```rust
use yanet_sdk::{AddressFree, Storage};

#[derive(Storage)]
pub struct Pool<'a, T> {
    used: &'a mut u64,
    entries: &'a mut [T],
    limit: u64,
}

#[derive(Storage)]
#[open(bound(T: Copy + AddressFree))]
pub struct Pair<'a, T> {
    left: Pool<'a, T>,
    right: Pool<'a, T>,
}
```

The derive generates `PoolStorage<T>`, a record of what each field borrows,
without placement: `used: u64`, `entries: VSlice<T>`, a descriptor of the
values' extents, and `limit: u64`. A nested component stores its own record,
so `PairStorage<T>` holds two `PoolStorage<T>`. The values of a `VSlice<T>`
lie in one block, or in several that the dataplane maps into one contiguous
range, so the handler indexes a plain slice either way. A configuration or
object field may be a `VSlice<T>` too, which a prepare step resolves to
`&'p [T]`, one slice that every worker shares. Its values are `AddressFree`:
they hold no relative pointer, so they work in the mapped range as in their
blocks. They may hold atomics and `Mutex`es, which the workers change
together. `#[derive(ShmLayout)]` implements the trait for a type whose fields
all have it, and a type with a hand-written `ShmLayout` states it by hand.

A parent chooses the placement: a configuration's
`pairs: PerWorker<PairStorage<u64>>` holds one whole record per worker.

Fields that do not use the loan, such as `limit`, live in the record and are
copied at preparation, which requires `Copy + ShmLayout`. Each `cx.split()`
gets a fresh copy, even within the same handler. Changing that copy does not
update the record.

In a module or object prepare step, `config.pairs.handle(cx)?` returns
`PairPrepared<'p, u64>`, made at the addresses of the worker's record. It reads
only descriptors and copied values, never the values a worker writes. It
refuses the generation with `EINVAL` when a descriptor's extents do not hold
its values or it has no address, as when no item on the dataplane lists it.
A call
opens it as `Pair<'_, u64>`. A record placed without a wrapper has no safe
handle. The algorithm can also borrow ordinary local memory, even for types
that cannot be published. Put no bounds on a component's declaration: give
those of the generated impls in `#[open(bound(..))]`. Use `#[derive(Open)]`
alone on a surrounding view that adds counters, links or call parameters. Do
not put both derives on one type.

### Building worker state

For a Rust `PerWorker<T>`, call `sdk.BuildSlots(ctx, &body.Workers, workers, seed)`
from `controlplane/native/sdk` on the fresh field in its final location. Use
the instance's worker count and a valid initial value of the matching Go type.
Each worker gets a private copy. The payload must be plain `Copy + ShmLayout + Send`
data without pointers, relative links or owned storage, and a seed holding a
non-null relative pointer, which every worker would copy, is refused with
`sdk.ErrInvalidArgument` before anything is allocated. A zero-sized payload
uses no block: Rust opens it at the field's own address. With workers present,
place that field at an address aligned for the **Rust payload**, not just the
Go view.

If all-zero bytes are a valid initial state and the whole block must start
clear, use `sdk.BuildZeroedSlots(ctx, &body.Workers, workers)` instead.
It also clears padding within and between slots, which assigning a typed
zero does not guarantee. For either builder, on rollback or after the last
reader releases the owner, call `sdk.FreeSlots(ctx, &body.Workers)` with
the same memory context.

Import `PerWorker` and `VSlice` from `yanet_sdk` or its prelude. Low-level
callers use `yanet_sys::dp`, not `yanet_sys::dp::fields`. Rebuild the layout
target and plugins together before generating views.

For a Rust `PerWorker<[T]>`, use the instance's actual worker count
and a fresh field in its final location. Each worker gets `count` contiguous
copies of `seed` in one block. Propagate a build failure before publication:

```go
if err := sdk.BuildRegions(ctx, &body.Regions, workers, count, seed); err != nil {
    return err
}
```

The same payload rules apply as for slots, but a nonempty slice needs a
nonzero-sized element. The offset table and each worker's block must fit
individually. Only the whole block rounds up to 128 bytes. With zero workers
or zero elements the field holds no storage. Keep the field and table fixed
until `sdk.FreeRegions(ctx, &body.Regions)` on rollback or after the last
reader releases the owner.

A body's `ShmBox<[T]>` is a `shm.Slice[T]`, one block that holds at most
64 MiB. Build it from the owner's build context and write the zeroed elements
it returns:

```go
weights, err := sdk.ForEntity(&config.Header.Entity).BuildZeroedSlice(&body.Weights, count)
if err != nil {
	return err
}
```

Later, `body.Weights.Elements()` returns the same elements in place. They are
valid until the slice is freed.

An element may hold relative pointers, set in place, and own storage. Free
what the elements own first, then the slice with
`sdk.FreeSlice(ctx, &body.Weights)`. `shmgen -release` refuses elements that
own storage, so write that release by hand. A count past one block is refused
as `cpconfig.ErrInvalidInput`.

A record's `VSlice<T>` is the dataplane's `struct shm_vmap_desc`: an extent
table of its own, whose first entry counts the extents, the number of values,
its links on the owner's list and the address of the values in the dataplane.
The dataplane writes that address when it mounts the owner and clears it when
it releases the owner. Its Go view is `shm.VSlice[T]`, whose `AbsView` the
control plane never follows.
For a Rust `PerWorker<R>` of a component's record, `sdk.BuildPerWorker`
installs the zeroed slots and calls a build function for each worker with
that worker's record in place, so each worker's descriptors name storage of
their own. The worker index lets it draw keys apart:

```go
ctx := &config.Header.Entity.MemoryContext
build := sdk.ForEntity(&config.Header.Entity)
release := func(ctx *layout.MemoryContext, record *view.FlowStorage) {
	sdk.FreeVSlice(ctx, &record.Keys)
	sdk.FreeVSlice(ctx, &record.Order)
}
err := sdk.BuildPerWorker(ctx, &body.Flows, workers, func(worker uint64, record *view.FlowStorage) error {
	if err := build.BuildZeroedVSlice(&record.Order, capacity); err != nil {
		return err
	}
	return build.BuildZeroedVSlice(&record.Keys, count)
})
if err != nil {
	sdk.FreePerWorker(ctx, &body.Flows, release)
	return err
}
```

`build.BuildZeroedVSlice` builds a zeroed descriptor, all or nothing: a
failure frees what it took and leaves the descriptor empty. A run that
fits a backing page, or that page-aligned extents would serve with no
fewer pages, takes one block. Any other run splits into power-of-two
extents of whole pages, which the dataplane maps into one range. Every
non-empty descriptor links onto the list of the module, object or device that
`sdk.ForEntity` made the build context from, because the dataplane gives an
address only to the slices on that list. Build them before the owner is
published. `build.InitChild(context, name)`
initializes a memory context under the build context's own, which
`yanet-cli inspect --memory` lists by that name, and returns a build context
of the same owner that allocates from it. A slice is freed with the memory
context it was built from, and the caller finalises the child after freeing
its slices.
`sdk.MapVSlice` opens a Go slice over the same values to fill or read
them. `sdk.BuildPerWorker` never frees. On rollback or after the last
reader releases the owner, `sdk.FreePerWorker(ctx, &body.Flows, release)`
calls `release` on each worker's record, complete, partial or still zero,
then frees the slots. A release frees a record's descriptors with
`sdk.FreeVSlice`, which cannot fail and does nothing for empty ones, and
[`shmgen -release`](../../controlplane/native/cmd/shmgen/README.md#generated-release)
generates it.

To size a build before running it, `sdk.ChargeVSlice[T](count, pageSize)`
returns the bytes a descriptor's build takes from the allocator's free
lists, which is what `shmalloc.FreeSize` drops by, under the dataplane's
`VmapPageSize`, and `sdk.ChargePerWorker[R](workers, record)` adds the slot
block to `workers` records that charge `record` bytes each. They refuse
what the builders refuse, and an overflow. `shmalloc.Charge` gives the
block one request takes, and `sdk.LineBytes[T](count)` the whole 128-byte
lines that `count` values take in a slot or a block.

Use a nonzero-sized element for which zero bytes are valid empty state, and a
plain one everywhere but in a `ShmBox<[T]>`.
The allocator must support its Rust alignment. Host tests of a component
borrow plain slices of the host.

## Build

The build script of `yanet-sys` reads the C flags of the dataplane
(compiler, include directories, defines) from the `compile_commands.json`
that `meson setup build` writes at the repository root; `YANET_BUILD_DIR`
names another build directory, and `.cargo/config.toml` of this directory
defaults it to `build`. It also needs a clang
and a libclang of one LLVM major (`CLANG_PATH`, `LIBCLANG_PATH`); CI uses 23.
The same build script compiles the dataplane C shim, with the packet
parsing and encapsulation sources of `lib/dataplane/packet` it calls, with hidden
visibility and the warning options of the C build, `-Werror` included. A
plugin imports the packet allocator, copy and free (`worker_packet_alloc`,
`worker_clone_packet`, `worker_packet_free`) from the dataplane executable,
which exports them. The tests of `yanet-shm` need neither the compilation
database nor a C compiler.

```sh
meson setup build
cd bindings/rust
export CLANG_PATH=/usr/bin/clang-23 LIBCLANG_PATH=/usr/lib/llvm-23/lib
cargo test --workspace                      # native suites
MIRIFLAGS="-Zmiri-strict-provenance" cargo +nightly-2026-10-22 miri nextest run --workspace --exclude yanet-packet   # Miri (cargo-nextest); add -Zmiri-tree-borrows for Tree Borrows; yanet-packet forbids unsafe code
cargo bench -p yanet-sys --bench dp --no-run                                        # dataplane hot path, built on every core
taskset -c 2 cargo bench -p yanet-sys --bench dp -- --save-baseline main            # run pinned to one core, -- --baseline main on the change
cargo bench -p yanet-sys --bench dp --profile plugin --no-run                       # adds the plugins' thin LTO, keeps unwinding
taskset -c 2 cargo bench -p yanet-sys --bench dp --profile plugin -- --save-baseline main-plugin   # a baseline of its own, -- --baseline main-plugin on the change
```

The `dp` handler benchmarks time calls on 32 packets, excluding allocation
and input-list setup. Record fresh baselines for both builds before comparing
with a change: older figures included linking the packets.

The `lookup` benchmark times classifier lookups, one key and a burst at a
time, over trees the native Go builder of the `assign` fixture lays out in
one block: a Go test writes the block, with the keys and the first rule each
matches by a first-match scan of the rules, to the file
`YANET_CLASSIFY_LOOKUP_TREES` names, and the benchmark prepares the trees
through a module's commit and checks its lookups against those rules before
it times them. It needs a `build/` configured with the fixtures (see below);
CI runs the checks alone, without timing, through `make test-classify-bench`:

```sh
make bench-classify                                   # from the repository root: the Go step, then cargo bench
make bench-classify BENCH_ARGS='--save-baseline main' # criterion's arguments, --baseline main on the change
make test-classify-bench                              # the checks only, unoptimised and optimised, as CI runs them
```

## Classifier table checks

Debug builds check every index into a packet classifier's value line, value
table and rule table. An invalid index panics with the index and its bound
before the read.

Optimized builds check only that a cell of a value table lies within the
table's slice, and a cell of a rule table within its class map or its rows,
not within its row. A cell past them reads as all ones: no rule in a rule
table, and in a value table a class the next stage looks up. Reads of a value
line in a packet classifier are unchecked.

The checks rely on the dimensions the control plane writes. A prepare step
refuses a generation whose table has a slice of another length than its
dimensions give. Nothing validates arbitrary corrupted storage, and the
checks do not change LPM reads.

The lookups against first-match rulesets are covered from Go, through the
`assign` fixture (see below).

### Device classification

During module preparation, `DeviceAttr::class` returns the class of the
device whose pipeline runs the module. An unlinked device or one beyond
the match table uses the first entry, not necessarily class zero, in both
debug and optimized builds.

Store the class or the row it selects in the prepared value. A zero-sized
prepared value skips preparation. Propagate the refusal with `?` to reject
an empty table or a null values pointer with `EINVAL`.

Compile device rules in Go with the indices from `cpconfig.LinkDevice`,
not registry IDs. Map `yanet_sys::dp::cx::device::DeviceAttr` to
`ClassifyAttrDevice` with shmgen's `-extern` and call `classify.FreeDevice`
from the root's handwritten `ReleaseResources` method.

## Tests against the C dataplane

The behaviour of the runtime against the real C dataplane is tested from Go,
not from Rust. The tests are the package in `yanet-sdk-fixture/tests/dataplane`
(cargo ignores a `tests/` subdirectory without `main.rs`), behind the build tag
`sdk_rust_fixtures`: they start the `nativetest` dataplane helper, load
the fixture plugins, and build, publish and read the configurations through the
native Go control plane: the fixture builders of
`controlplane/native/sdk/sdkfixture` over the Go views of the fixture modules'
layouts, and agent attach, publication, counters and memory accounting of
`controlplane/native`. The harness only runs the dataplane.

Meson builds what they need, through cargo, only when its option is on: the
directory of the plugins `lib{fixture,tally,fib,assign,hosts,fixture_state,stash,sweep,replica,peek}_dp.so`,
which holds nothing else the loader picks up: `libstash_state_plugin.so`, the
stash module with the state type in one plugin, is named outside its pattern,
and a test links it into a directory of its own; and, with `make native-layout`,
the Go views. `cargo test` and Miri never build the plugins: a `no_std` cdylib
cannot be built with unwinding, so they have a profile of their own.

```sh
meson setup -Dsdk_rust_fixtures=enabled build  # or `meson configure` in place
make native-layout
make test
```

`make test` adds the tag when the configured build has the fixtures. When
`GO_TEST_PACKAGES` is set, `make test-only` and `make test-asan-only` run just
those Go packages and skip the meson tests; CI sets it to the test package and
`./controlplane/native/sdk/...`.

An ASan C build needs the Rust code instrumented too. That takes a nightly
toolchain:

```sh
RUSTUP_TOOLCHAIN=nightly-2026-10-22 make test-asan
```

Miri stays the layer for the language rules of the unsafe code; these tests
add bounds, use after free and the C behaviour, on real memory. CI runs them
natively in `.github/workflows/rust-sdk-ut.yml` and under ASan in
`.github/workflows/rust-sdk-ut-asan.yml`.

## Go views of the layouts

The native Go control plane reads a configuration through Go views that
`controlplane/native/cmd/shmgen` generates from the DWARF rustc emits for the
module's types, as it does for the C structures: sizes, field offsets
(private fields included), alignment and generic instances come from the
compiler, and nothing in the SDK describes a layout.

A module keeps a layout target: a small executable that retains its roots
(`yanet-sdk-fixture-layout` for the fixtures). The roots that live in shared
memory are the fields of one `#[derive(ShmLayout)]` struct, so a root that
does not live there fails to compile; the module's constants are the fields
of one `static`, retained with the roots. The build compiles it with the
plugins' toolchain, profile, target and features, with full debug info for
the target's own crate alone, and runs shmgen on it:

- each view is named by the last segment of its type's path and the names of
  its generic arguments (`JoinNet4AttrNet4Attr`, `Lpm4`);
  more of the path, then a hash, is added only where two types would take one
  name;
- `RelPtr<T>` becomes `shm.Ptr[T]`, and `ShmBox<T>`, `ShmBox<[T]>`,
  `PerWorker<T>`, `PerWorker<[T]>` and `VSlice<T>` the `shm` package's
  `Box[T]`, `Slice[T]`, `PerWorker[T]`, `PerWorkerSlice[T]` and
  `VSlice[T]`, so a control plane's
  helpers over them are generic; atomics of 32 and 64 bits become
  `sync/atomic` values; the other SDK field types are plain views of their
  members;
- the Rust types that mirror C structures (`Lpm<4>` and `Lpm<16>`, the
  classifier attributes and tables, `Opaque<cp_object>`) take the C views of
  `controlplane/native/layout` through `-extern`, each pinned to Rust's size
  at compile time;
- a generic component record named by its path through `-extern`, whose direct
  members include `VSlice<T>` or `ShmBox<[T]>` descriptors,
  takes the generic Go view its package declares, `pkg.View[E1, ..]` with
  one type argument per descriptor's element, and each instance's size,
  members and elements are checked against that view at compile time;
- the fields of the static named through `-constants` become Go constants of
  their names, integers and `&'static str` alike, which is how a module
  exposes its type names and constants;
- a type no view can hold (a narrower atomic, a niche-encoded enum, an
  unsized array) and a root the binary lacks fail generation.

`make native-layout` runs it when the fixtures are on (see the `sdkfixture`
package for what it writes). Views for arm64 come from `make native-layout`
in a build directory configured on arm64.

For generic structs and enums, `#[derive(ShmLayout)]` requires the complete
type to be `'static` and each struct or variant field to implement
`ShmLayout`. The bounds apply to the implementation, not the declaration.
If a field stores `T::Value`, that associated type needs a shared layout,
not necessarily `T`.

For example, `Index<K: ?Sized>` can identify a `str` key without storing
it. A `PhantomData<K>` field requires `K: 'static` for layout and inherits
the key's `Send` and `Sync` restrictions. If the key is only a type label,
`PhantomData<fn() -> K>` does not inherit those restrictions. Neither
marker stores a key or needs drop. Both have alignment one. The Go
generator omits zero-sized fields, so a trailing marker adds neither
padding in Go nor a field for the control plane to initialize.

`#[derive(ShmLayout)]` accepts type-generic enums with `repr(C)` or `repr(C, u8)` and the other supported integer tag representations. A fieldless enum may also take the integer alone, as `repr(u8)`, which makes it one byte, while `repr(C)` alone gives it the size of a C `int`. The enum must have no destructor and must include a variant with tag zero. Variants remain named-field or unit variants. Lifetime and const parameters are not supported for enums.

## Worker counter cells

Counter layouts use typed worker-local `Cell<u64>` storage: one cell for
`u64` and `Gauge`, packet then byte cells for `Traffic`, and recursive arrays
in row-major order. Adds and gauge subtraction wrap. Prepared handles retain
mapping-provenance pointers and only become shared cell views when a worker
call opens them. Copies and overlapping direct or bound views observe the same
worker values. Bound views live no longer than the `Cx::split` borrow that
opened them, or than the caller's cells `BoundCounter::new` binds them to
for host tests and benchmarks. They are neither `Send` nor `Sync`, and
preserve both unwind-safety markers. Multi-value updates are not
transactional.
Zero-length arrays retain word alignment without accessing storage. C counter
registration rejects zero values, so zero-sized cell-view support does not make
zero-value counters registerable.

This changes the sealed, hidden layout API: `CounterLayout::Storage: 'static`
and safe `add(&Storage, Value)` replace unsafe `add_to(Value, *mut u64)`, and
`read` now takes `&Storage` rather than a raw pointer. `BoundCounter`, its
`Copy`/`Clone` impls, and `CounterRef`'s `Open` require `T: CounterLayout`.
Other configuration and prepared-handle generic domains are unchanged.

## Graph resolution

`ShmBox<T>` owns a single block. `ShmBox<[T; N]>` resolves to `&[T; N]`
and stores only a relative pointer. `ShmBox<[T]>` also stores a runtime
count and resolves to `&[T]`. Index the borrowed slice as usual:
`config.entries.resolve(cx).get(i)`. `ObjectLink<O>::resolve(cx)` borrows
`O::Config` from the module's generation, without owning the object.
Use `prepared` or `handle` for its worker state.

`Resolve<'g>` is a safe delegation trait returning an invariant `Graph<'g>`
token. Existing module code taking `&impl Resolve<'g>` is unchanged. A custom
context implements `graph()` by copying a token from a legitimate context of
the same brand, rather than implementing an unsafe trait. `Graph` is `Copy`,
neither `Send` nor `Sync`, and exported beside `Resolve` by `yanet-sdk`.

`Graph::new` is unsafe. Its issuer guarantees mapping-wide raw provenance and
that every accessible graph stays published and frozen for the token's
lifetime, except for opaque bytes, atomics and guarded mutex payloads.
Worker-local slots and regions retain their call-borrowed access discipline.
Compatible sibling graphs in the same mapping remain resolvable.

`ShmRoot::from_mapping` is now safe because it only stores a base for raw
pointer computation. It does not validate a mapping or prove liveness,
publication or aliasing. Those obligations belong to `Graph::new` and actual
dereferences. Constructing a raw root alone never
authorizes graph resolution.

External implementations replace `unsafe impl Resolve` and its hidden
`shm_root()` method with an ordinary implementation returning `Graph` from
`graph()`. Remove obsolete unsafe blocks around `ShmRoot::from_mapping`.

## Dataplane attachment

The callback boundary captures the incoming raw mapping provenance before
borrowing individual structures. Its type-bound attachments give contexts
shared references to frozen module/object execution-context bytes and give
the batch exclusive ownership of its packet front. Module and object APIs
are unchanged.

The worker remains an opaque, call-branded pointer because C can change
unrelated fields. Safe TCB accessors read only its stable index and round
time on demand. Modules that do not use them perform no eager snapshot work.

Prepared output is a separate allocation and stays raw until the prepare
callback returns its initialized value. C must not reassign a context while
a callback is live, even when reassignment would write identical values.
Redirect temporarily reborrows the exclusive front and changes pointed-to
scheduling state, not the referenced execution-context or target-table bytes.
Arming the executing device entry likewise lowers only the pointed-to entry
and generation deadlines, through a shared context.
The runtime never borrows the whole generation or mutable scheduling entries
as shared references.

Counter and link projections keep the graph brand and registered type.
Empty tagged fields and missing registries do not reference their storage
table. A zero-sized prepared value does not read a missing prepared buffer.
The `dp` benchmark's harness group also covers whole-front passing and reads
of stable worker fields.
