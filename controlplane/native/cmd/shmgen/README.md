# Shared-memory views from compiler DWARF

`shmgen` compiles ELF/DWARF layouts into Go views and layout checks.
C remains the default input language. `-language rust` selects the Rust
frontend at the command boundary.

## Compiler stages

```text
ELF / DWARF -> C frontend    -> storage type graph -> Go emitter -> views + checks
           -> Rust frontend ->
```

- `c.go` resolves C declarations and typedefs, reconciles compilation units,
  and applies pointer annotations, bit-fields, flexible arrays and external
  views before lowering.
- `rust.go` resolves qualified identities and generic arguments, reconciles
  definitions, and lowers SDK relative pointers, atomics and tagged enums.
- `types.go` defines the storage graph: scalar types, arrays, local and
  relative pointers, atomic integers, records, opaque storage, enumerations
  and tagged unions. Sizes, alignment, field offsets and variants belong to
  these types. The model has no DWARF dependency or source-language flag.
- `go.go` names declarations, lays out Go fields and padding, emits variant
  and flexible-array accessors, and generates layout assertions. It consumes
  only the type graph. It does not interpret DWARF or dispatch on C/Rust.

Source validation happens before lossy storage lowering. C typedef identity,
qualifiers and enum forward declarations still participate in cross-unit
checks even when their storage representation becomes a scalar. C atomic
qualifiers retain the existing plain-view API, while Rust atomics lower to
explicit atomic-integer nodes. The emitter handles that storage distinction
without consulting the source language.

## Rust layout target

A module owns a small executable that retains its configuration roots:

```rust
use core::{hint::black_box, ptr};
use my_module::{Mailbox, MyModule, NO_SLOT, Runtime};
use yanet_sdk::{Module, ModuleConfig, ShmLayout, layout::{ModuleBinding, module}};

#[derive(ShmLayout)]
#[repr(C)]
struct ShmRoots {
    config: ModuleConfig<<MyModule as Module>::Config>,
    runtime: Runtime,
    mailbox: Mailbox,
}

#[repr(C)]
pub struct Constants {
    module_type: ModuleBinding<MyModule>,
    no_slot: u32,
}

pub static CONSTANTS: Constants = Constants {
    module_type: module::<MyModule>(),
    no_slot: NO_SLOT,
};

fn main() {
    black_box((ptr::null::<ShmRoots>(), &CONSTANTS));
}
```

Keep the roots in **one structure**, retained by one `black_box` with the
constants. Separate identical generic functions can lose roots during
optimization. The roots that live in shared memory are the fields of one
`ShmLayout` structure: DWARF records no trait, so the derive is what
refuses a type that never lives in shared memory before it gets a view.
Generation fails if a requested root is absent; this must remain a build
check when the compiler changes.

Build the layout target with the plugin's Rust toolchain, target, profile,
features and cfg, with full debuginfo and no stripping for the layout
crate alone: its DWARF holds every type the roots reach, and its
dependencies stay the plugin's, so no other crate is rebuilt. For a Cargo
profile named `plugin`:

```sh
cargo rustc --locked --profile plugin --target aarch64-unknown-linux-gnu \
    -p module-layout --bin module-layout -- -C debuginfo=2 -C strip=none

shmgen -language rust \
    -binary target/aarch64-unknown-linux-gnu/plugin/module-layout \
    -package view -import example.com/module/controlplane/internal/view \
    -out controlplane/internal/view/layout_arm64.go \
    -test controlplane/internal/view/layout_arm64_test.go \
    -constants module_layout::CONSTANTS \
    -module module_type=MyModuleRoot,MyHandle \
    -extern 'github.com/yanet-platform/yanet2/controlplane/native/layout:yanet_shm::opaque::Opaque<yanet_sys::bindings::cp_module>=CpModule' \
    my_module::Runtime=Runtime \
    my_module::Mailbox=Mailbox
```

Repeat `-module FIELD=Root[,Handle]` or `-object FIELD=Root[,Handle]`
for each registration. `FIELD` selects a field of the retained constants
static, not a string or the body's type name. `Root` names the complete
allocation. `ModuleKey` or `ObjectKey` identifies the registration without
reading an instance. `ModuleHeader` or `ObjectHeader` returns the native
address. `ConfigBody` returns the in-place body. Pass `-tag TAG` to give
both generated files the same build tag.

For a producer, generate or implement `ReleaseResources` on the root to
release its children. The optional `,Handle` declares a local SDK owner alias and
requires this method. For a lookup-only package, omit the alias, for
example `-module module_type=MyModuleRoot`. No cleanup method is needed.

Use `-suffix module_type=metadata` to append a package-local Go type as
`Root.Suffix` after the complete Rust layout, including trailing padding.
The same option applies to object registrations. Declare the suffix type
outside the generated file, using a name distinct from its declarations
and imports. For extended roots, `RootPrefixSize` is the Rust extent and
`RootSize` is the full allocation as a `uintptr` constant from
`unsafe.Sizeof`. Do not copy relative pointers.
Run the required generated tests to catch process-local fields, including
those nested in arrays and structs. They cannot validate integer contents
or relative targets. All readers must agree on the complete layout before
attaching, even when only the suffix changes.

For an object, retain `ObjectConfig<<State as Object>::Config>` and add
`state_type: ObjectBinding<State>` initialized by `object::<State>()`.
Use `-object state_type=StateObject,StateHandle` and map
`yanet_shm::opaque::Opaque<yanet_sys::bindings::cp_object>` to `CpObject`
in the native layout package. A direct `state: ObjectLink<State>` in a
bound module body gets a `LinkState(name)` method on the root. The
generator matches `State` by the Rust type argument, not its payload.
Collections still use the producer's batch linking logic.

Distinct registrations with the same body get distinct Go types. Missing
targets, duplicate registrations and unsupported formats fail generation
before either output changes. Ordinary strings still generate constants.

The generator runs on the build host and does not execute the target ELF.
The shipping plugin needs no new exports, runtime calls or debuginfo.
The layout target imports the real types, including their private fields;
it reproduces none of their member lists.

## Generated release

Add `-release FIELD` for each registration that uses standard ownership.
For example:

```sh
-object state_type=StateObject,StateHandle \
-release state_type \
-suffix state_type=Capacity,plain
```

The generated method releases children in reverse layout order, then the
Go extension. The SDK owner still controls retirement, header and root
storage. Keep the builder handwritten. Install each descriptor as soon
as it owns storage and leave unbuilt fields zeroed. Never store ownership
in an ordinary integer.

Inline records and fixed arrays can contain worker slots, regions,
virtual slices and `ShmBox<[T]>` with flat elements. The slice element
size must be nonzero. These allocations must use the root's memory
context and the exact stored geometry, and a multi-extent virtual slice
the root's entity. Elements must own nothing,
including in inactive enum variants. A slice of object links owns the
array, not the linked objects. Use manual cleanup for single boxes,
nested allocations, raw pointers and custom allocation order.

The one element that may own storage is a worker's record: a
`PerWorker<R>` whose `R` is or holds virtual slices, bound external views
or records of them. The release walks each worker's record through
`sdk.FreePerWorker`, last worker first, then frees the slots. For
`Flows shm.PerWorker[FlowStorage]`:

```go
sdk.FreePerWorker(ctx, &m.Body.Flows, func(ctx *layout.MemoryContext, record *FlowStorage) {
	{
		var release func(*layout.MemoryContext, *layout.CpEntity) = slab.Bind(&record.Peers).Release
		release(ctx, entity)
	}
	_ = sdk.FreeVSlice(ctx, entity, &record.Keys)
	_ = sdk.FreeVSlice(ctx, entity, &record.Order)
})
```

A release that frees a virtual slice or calls a binder declares
`entity := &m.Header.Entity` beside `ctx`, and a worker's release closes
over it. `sdk.FreeVSlice`
refuses only a multi-extent slice that entity does not link, which the
release leaves to the slice's other owner.

A `PerWorker` of a record that owns nothing frees its slots with
`sdk.FreeSlots` alone.

An external view does not imply a release policy. To delegate an entire
external descriptor, pair its view with an exact Rust type and a Go binder:

```sh
-extern github.com/yanet-platform/yanet2/controlplane/native/layout:yanet_sys::classify::Joint=ValueTable \
-bind github.com/yanet-platform/yanet2/controlplane/native/classify:yanet_sys::classify::Joint=BindJoint
```

The binder takes the address of the field and returns a value with
`Release(*layout.MemoryContext, *layout.CpEntity)` and no results. The
entity is the root's own, which a multi-extent `shm.VSlice` the
descriptor holds needs for `sdk.FreeVSlice`. It must handle both an
empty descriptor and a partial build. Its fields are not traversed.
Unmatched or duplicate bindings are errors.

A [generic view](#generic-views-of-component-records) is bound by its
path instead, which covers every instance. Its binder is a generic
function, and Go infers the type arguments from the field:

```sh
-extern example.com/slab:example_slab::SlabStorage=Storage \
-bind example.com/slab:example_slab::SlabStorage=Bind
```

```go
func Bind[T any](storage *Storage[T]) Binding[T]
```

The path binds no instance of a non-generic view, which needs the exact
type.

With `-release`, every `-suffix` needs a mode. Use `,plain` for local
records and arrays of plain values, or `,release` to supply
`func (*Metadata) Release(*layout.MemoryContext)`. Never use a value
receiver: a copy changes the base of every relative pointer. Run the
generated tests to check nested plain fields and receiver safety.
Without `-release`, omit the mode and handle any extension manually.

## Plugin-only features

When the module's production feature enables a `no_std` panic handler,
retain the roots in a separate `cdylib` layout target built with that same
feature and profile. A `std` executable cannot link that panic handler.
The layout plugin can use the normal module export macro and this anchor:

```rust
#[unsafe(no_mangle)]
pub extern "C" fn module_layout_roots() -> *const ShmRoots {
    core::hint::black_box(&CONSTANTS);
    core::hint::black_box(core::ptr::null())
}
```

This target is a build input, not a shipping plugin. Read its ELF directly
with `-binary`. No execution or C++ compiler is needed for generation.
SDK modules still need their normal C build for bindgen and the C shim.

The SDK's containers carry their element types into Go, so a root's
`PerWorker<[Bucket]>` gives `Bucket` a view even though the field
stores only a table of offsets. The roots structure can hold the module
allocation, the object allocations and any other type a control plane
writes as fields.

Rust types that mirror C structures (the SDK's `Lpm`, classifier attributes
and tables, `Opaque<cp_object>` headers) take the C views another package
declares, through `-extern PACKAGE:RUST_PATH=GoName,...`. A full type name
(`yanet_shm::opaque::Opaque<yanet_sys::bindings::cp_object>`) is matched
before a path without generic arguments, which stands for every instance.
The path of a type of no generic arguments (`yanet_sys::classify::Net4Attr`)
names its one instance, as its full name does, unless its own members are
descriptors: such a record takes a
[generic view](#generic-views-of-component-records). The SDK's `Lpm` keeps
its pages in a `VSlice`, so each instance takes its own name
(`yanet_sys::common::lpm::Lpm<4>`): by its path it would take a generic
view too. A Rust type takes no Go name from its path, so each needs one.
The views pin each external view's size to the DWARF size at compile time,
so a view of another size never builds; Rust asserts its mirrors against
bindgen on its side. Sizes and body offsets are generated for the complete
allocations.

For an external view of an owned block, use the full DWARF name, for
example `yanet_shm::rel::owned::ShmBox<[u64]>`. Rust code imports the
re-export `yanet_shm::rel::ShmBox`. A bare DWARF path covers both single
values and slices, whose descriptors have different sizes.

### Generic views of component records

A component record whose direct members include `VSlice<T>` or
`ShmBox<[T]>` descriptors takes a generic view when its path is
external, whether or not the record itself is generic: each instance is
`pkg.View[E1, ..]`, one type argument per descriptor in member order, the
descriptor's element as an ordinary generated view. The view mirrors the
record's members under the names generated views give fields, with each
descriptor as `shm.VSlice[E]` or `shm.Slice[E]` of a type parameter:

```go
type Storage[T any] struct {
	Header Header
	Slots  shm.VSlice[T]
}
```

So `PerWorker<SlabStorage<Flow>>` is `shm.PerWorker[slab.Storage[SlotFlow]]`
when `SlabStorage<T>` keeps `VSlice<Slot<T>>`. For each instance it uses,
the main generated file checks at compile time the record's size, each
member's offset and size, and that each descriptor member has the type
the record names. A mirror that moves, drops or resizes a member, or
names another element, does not build. A full type name keeps a
non-generic view with a size pin, except for a record of no generic
arguments whose own members are descriptors, whose full name is its path.

A record of no generic arguments, such as a component's record whose
element its crate fixes, is generic over its own descriptors alone: its
one instance spells their elements as the consumer's views of them.

A descriptor below the direct members of a record whose view is generic
has no type argument to take: generation fails, naming the member. A
record of no generic arguments that holds descriptors only below its
members has one instance, so its view is not generic, and the views pin
its size.

## Out-of-tree example

[testdata/out-of-tree](testdata/out-of-tree) is an independent Cargo
workspace. Its dependency on `yanet-shm` is a path into this repository;
an external module points that dependency at its own SDK checkout.
The example's types derive nothing from the SDK, so its layout target
retains its roots in a plain tuple, without the `ShmLayout` check.

shmgen's tests check it on the build host's architecture
(`Test_Rust_OutOfTreeExample`), which CI runs on amd64 and arm64. To check
both architectures from an amd64 host, from the repository root:

```sh
sh controlplane/native/cmd/shmgen/testdata/out-of-tree/check.sh amd64
sh controlplane/native/cmd/shmgen/testdata/out-of-tree/check.sh arm64
```

The scripts use Rust 1.100.0, optimization and thin LTO. The ARM check needs
the Rust arm64 target, `aarch64-linux-gnu-gcc`, `qemu-aarch64` and the sysroot
at `/usr/aarch64-linux-gnu`. Both runs compile the generated Go code, run
its DWARF size/offset checks, and build a graph with an atomic counter,
relative slice and tagged enum. They also compare independent Rust
`size_of`, `align_of` and `offset_of` results. Generated files are ignored.
The example's Go buffer illustrates construction; a real CP uses its
shared-memory allocator and publication protocol.

No external module registry is needed in the generator. Roots are fully
qualified DWARF names, with optional exported Go aliases after `=`.
Every other type is named by the last segment of its path and the names
of its generic arguments: `yanet_sys::classify::tree::Join<A, B>` is
`JoinAB`, `Lpm<4>` is `Lpm4`, `Counter<[Traffic; 2]>` is
`Counter2Traffic`. Types that would take one name take more segments of
their paths (`first::Same` and `second::Same` are `FirstSame` and
`SecondSame`), and a hash of their identity once their whole paths are
taken, so a name changes only when it, or the name of one of its
arguments, would be taken by another type.

## Rust storage rules

- Sizes, field offsets, array lengths, discriminants and allocation
  alignment come from DWARF. All definitions of a reached structure must
  agree, including alignment.
- Each emitted structure has `NameSize` and `NameAlign` constants. Go can
  align a view to at most eight bytes. Allocate using **`NameAlign`**, not
  `unsafe.Alignof`, and use the view in place. DWARF alignment can be 64 or
  128 bytes even though the Go type's alignment is eight.
- Private members are exported in the Go view. Zero-sized members,
  including phantom markers, have no Go field; their containing type's
  size and allocation alignment are retained.
- `UnsafeCell<T>` is transparent after checking its storage. Rust integer
  atomics of four or eight bytes, in the `core::sync::atomic::Atomic<T>`
  form the supported toolchains give them, become `sync/atomic` fields.
  Subword atomics fail generation because a larger Go atomic would overwrite
  neighboring storage, and so does any other `core::sync::atomic` type.
- SDK `yanet_shm::rel::RelPtr<T>` becomes `shm.Ptr[T]` after checking its
  representation and resolving its DWARF template argument. The SDK's
  containers become the `shm` package's generic containers of their
  element, each once its words are checked against the container's
  layout: `ShmBox<T>` is `shm.Box[T]`, `ShmBox<[T]>` `shm.Slice[T]`,
  `PerWorker<T>` `shm.PerWorker[T]` and `PerWorker<[T]>`
  `shm.PerWorkerSlice[T]`. A component's record keeps a `VSlice<T>`, which
  is `shm.VSlice[T]`, so `PerWorker<VSlice<T>>` is
  `shm.PerWorker[shm.VSlice[T]]`. The `shm` package declares the
  descriptor's link and extent table itself, so their targets get no view.
  The per-worker chunk table of earlier SDKs, `worker::ChunkTable`, and a
  record's `chunks::Chunks` and `fields::Slice` fail generation as
  obsolete, even under an external view: rebuild the SDK layout target. A
  fixed array is one value, so `ShmBox<[T; N]>` is `shm.Box[[N]T]`. The
  generator checks the box or worker field's single descriptor and uses
  its DWARF template argument for the element, not the logical shape.
  Other SDK types are ordinary concrete structures from DWARF. Raw Rust
  pointers become opaque `shm.Local` words; they are not inferred to be
  relative pointers.
- Fieldless enum roots emit typed Go constants. An enum can also be named
  through `-constants qualified::Enum=Name`; without a representation a
  one-value enum has no tag and fails generation, and an enum wider than
  eight bytes fails too, having no Go integer type.
- A module's constants come from one static of a `#[repr(C)]` structure in
  the layout target, named through `-constants qualified::STATIC`. Each
  field becomes a Go constant of its name: an integer of its width and
  signedness, a `&'static str` as a `string`, or the name of a module
  binding selected by `-module`. shmgen follows each string's relocation
  and refuses other field types. The static must be located by its address
  (`DW_OP_addr`, as DWARF 4 writes it); a DWARF 5 address index fails
  generation.
- Explicit tagged enums expose `Tag`, raw `Payload`, per-variant tag
  constants and `AsVariant` accessors. Set the tag before obtaining the
  payload view. Accessors return nil for an inactive variant. A variant's
  view spans the whole enum, its tag included, so write its fields: an
  assignment of a whole variant value also writes the tag's bytes. The
  caller owns synchronization and publication.
- Niche/default enum variants are rejected. Rust unions retain raw storage;
  interpreting their active member remains the caller's responsibility.
  Packed fields use the existing raw-byte representation.

The Rust SDK describes no layout of its own: its types are what the
compiler made of them, and the SDK fixture's views
(`bindings/rust/yanet-sdk-fixture-layout`) are generated this way. The
generated views are concrete, apart from the SDK's relative pointer and
containers, which the `shm` package mirrors. No source-language-independent
reader can infer a custom pointer or ownership protocol from offsets alone;
new SDK representations require an explicit, validated mapping.
