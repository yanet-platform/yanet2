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
use my_module::{Config, Runtime, Mailbox};

type LayoutRoots = (Config, Runtime, Mailbox);

fn main() {
    black_box(ptr::null::<LayoutRoots>());
}
```

Keep the roots in **one tuple**. Separate identical generic functions can
lose roots during optimization. Generation fails if a requested root is
absent; this must remain a build check when the compiler changes.

Build the layout target with the plugin's Rust toolchain, target, profile,
features and cfg, enabling full debuginfo and disabling stripping. For a
Cargo profile named `plugin`, these overrides are:

```sh
CARGO_PROFILE_PLUGIN_DEBUG=2 CARGO_PROFILE_PLUGIN_STRIP=none \
    cargo build --locked --profile plugin --target aarch64-unknown-linux-gnu \
    --bin module-layout

shmgen -language rust \
    -binary target/aarch64-unknown-linux-gnu/plugin/module-layout \
    -package view -import example.com/module/controlplane/internal/view \
    -out controlplane/internal/view/layout_arm64.go \
    -test controlplane/internal/view/layout_arm64_test.go \
    my_module::Config=Config my_module::Runtime=Runtime my_module::Mailbox=Mailbox
```

The generator runs on the build host and does not execute the target ELF.
The shipping plugin needs no new exports, runtime calls or debuginfo.
The layout target imports the real types, including their private fields;
it does not call `ShmLayout` or reproduce their member lists.

## Plugin-only features

When the module's production feature enables a `no_std` panic handler,
retain the roots in a separate `cdylib` layout target built with that same
feature and profile. A `std` executable cannot link that panic handler.
The layout plugin can use the normal module export macro and this anchor:

```rust
#[unsafe(no_mangle)]
pub extern "C" fn module_layout_roots() -> *const LayoutRoots {
    core::hint::black_box(core::ptr::null())
}
```

This target is a build input, not a shipping plugin. Read its ELF directly
with `-binary`. No execution or C++ compiler is needed for generation.
SDK modules still need their normal C build for bindgen and the C shim.

List backing-storage types as roots when their descriptors erase the element
type. For example, `PerWorkerSlice<T>` stores a table of relative offsets and
mentions `T` only through a zero-sized marker. Listing the descriptor alone
does not request a view of `T`. An explicit root tuple can contain the module
allocation, object allocation, concrete slot enums and aligned bucket types.

The DWARF views preserve the SDK's opaque C headers as opaque storage.
They do not yet substitute the C-generated header types or expose the derive
generator's construction helpers. Sizes and body offsets are generated for
the complete allocations. Existing C-mode `-extern` support is preserved.

## Out-of-tree example

[testdata/out-of-tree](testdata/out-of-tree) is an independent Cargo
workspace. Its dependency on `yanet-shm` is a path into this repository;
an external module points that dependency at its own SDK checkout.
Neither the example's types nor its generator use a layout derive.

From the repository root on an amd64 build host:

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
Nested types get deterministic names; generic instances are concrete Go
types, with a hash suffix to distinguish their identities.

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
  atomics of four or eight bytes become `sync/atomic` fields. Subword
  atomics fail generation because a larger Go atomic would overwrite
  neighboring storage.
- SDK `yanet_shm::rel::RelPtr<T>` becomes `shm.Ptr[T]` after checking its
  representation and resolving its DWARF template argument. Other SDK
  containers are ordinary concrete structures from DWARF. Raw Rust
  pointers become opaque `shm.Local` words; they are not inferred to be
  relative pointers.
- Fieldless enum roots emit typed Go constants. An enum can also be named
  through `-constants qualified::Enum=Name`. To expose module constants,
  include a fieldless enum whose discriminants reference the original
  constants, and retain that enum in the layout tuple.
- Explicit tagged enums expose `Tag`, raw `Payload`, per-variant tag
  constants and `AsVariant` accessors. Set the tag before obtaining the
  payload view. Accessors return nil for an inactive variant. The caller
  owns synchronization and publication.
- Niche/default enum variants are rejected. Rust unions retain raw storage;
  interpreting their active member remains the caller's responsibility.
  Packed fields use the existing raw-byte representation.

This adds a DWARF path; it does not switch existing Rust modules away from
the derive generator. The generated API is intentionally concrete and is
not a drop-in replacement for that generator's generic container API.
Module migration and matching existing names/accessors remain separate
work. No source-language-independent reader can infer a custom pointer or
ownership protocol from offsets alone; new SDK representations require
an explicit, validated mapping.
