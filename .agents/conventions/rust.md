---
paths:
  - "**/*.rs"
  - "**/Cargo.toml"
---

# Rust conventions

Loaded by path in Claude Code and on demand elsewhere, for the agent writing or reviewing Rust; this is the single source for these rules.

- `.rustfmt.toml` uses nightly-only options (`wrap_comments`, `format_code_in_doc_comments`, `imports_granularity`, `group_imports`). Always use `cargo +nightly-2026-10-22 fmt` — the date `rust-check.yml` pins, installed once with `rustup toolchain install nightly-2026-10-22 --component rustfmt`; a newer nightly rewraps comments differently. Bump the date together with a workspace reformat.
- Before committing, run `cargo +nightly-2026-10-22 fmt -- --check` and all-target Clippy with warnings denied. The CLI uses `CARGO_BUILD_WARNINGS=deny cargo clippy --workspace --all-targets --locked --keep-going`. For the SDK, use the [SDK package selection](../../bindings/rust/README.md#build) to check the host generator and plugin runtime separately.
- **`cargo fmt --all` also formats local path dependencies**, so it reaches outside the crate you think you are formatting. Scope it deliberately when the workspace pulls in path deps from another tree.
- **FlatBuffers clients**: use `ync_build::flatbuffers` in `build.rs` with the `flatc` version in `common/commonfb/flatc-version`. Reuse shared RPC roots through `extern_path`.
- **Orphan rule**: never implement a foreign trait for a foreign type. Give the CLI a local enum/wrapper, implement the foreign trait there, then `From<Local> for Foreign`; free functions are not a substitute.
- **Visibility**: keep modules and fields private by default. Give each type a small `pub` API for its operations; re-export only what callers need. Do not use `pub(crate)` or `pub(super)` to share internals or widen visibility for tests.
- **Source layout**: keep a type and its implementations together. Put inherent implementations immediately after the declaration, then trait implementations. Import children with `self::`, other items in the same crate with `crate::`. Keep private tests under their owner.
- **Layout expressions**: use `core::mem::size_of`, `core::mem::align_of` and `core::mem::offset_of!` at the call site instead of importing them. Where a crate denies redundant qualification, use the prelude names for size and alignment.
- **Wire vs domain types**: parse and check invariants in the domain type; wire types get `From<Domain>` and use `TryFrom` only when fallible. Confirm module-specific validation (ACL permits non-contiguous masks, forward/decap do not) before generalising.
- **`Display`/`Serialize`**: own types implement `Display`; `Serialize` uses `serializer.collect_str(self)`. Never blanket-derive `Serialize` for a generated type with a manual implementation.
- **`fmt` imports**: `use core::fmt::{self, Display, Formatter};` with explicit `Result<(), fmt::Error>` (not `fmt::Result` alias).
- **`clippy::std_instead_of_core`** is deny-level via `[workspace.lints.clippy]` + per-crate `[lints] workspace = true`; prefer `core::` for anything `core` provides (`error::Error`, `fmt`, `net`, `str::FromStr`, `time::Duration`, `mem`, `iter`, `ops`).
- **Escape hatches** are `#[allow(clippy::std_instead_of_core)]` on an enclosing item (function or module), never the `use` itself — clippy's `useless_attribute` rejects that: generated code may emit `std::` paths we do not control. `core_io`-gated items (`std::io::ErrorKind`, `std::io::Cursor`) do not trip the lint and need no escape hatch.
- **`unused_crate_dependencies`** is deny-level via the CLI workspace's `[workspace.lints.rust]` and runs per compilation unit: a dependency only tests reach goes to `[dev-dependencies]`, an unreferenced one is removed. The single escape hatch is `#![allow(unused_crate_dependencies)]` on a binary that shares its package with a library (`cli/core/src/main.rs`). A module CLI never carries it. The SDK workspace (`bindings/rust`) leaves the lint off, except the standalone `yanet-packet`, and runs `cargo shear --deny-warnings` plus `-D unused_crate_dependencies` on library targets in CI, so its targets carry no placeholder imports.
- **Inlining**: write `#[inline]` and leave the decision to the compiler. The SDK denies `clippy::inline_always`. Force a function only where a timing shows that the call itself costs, and name that cost in `#[expect(clippy::inline_always, reason = "…")]`. Executed instructions alone do not show it: a variant that runs fewer of them can still be slower.
- **Generated FlatBuffers modules**: fix malformed doc comments in the `.fbs` schema. Never widen the lint exemptions to silence them.
- **No doc comments** on `Display`/`Serialize`/`TryFrom`/`From`/`Debug`/ `Default`/`FromStr` impls — the trait name is the doc.
- **Comments**: follow `.agents/conventions/comments.md` (brief + blank + detailed), for both `///`/`//!` doc comments and plain `//`. `.rustfmt.toml`'s `wrap_comments` reflows any line past `comment_width` (80 columns) on `cargo +nightly-2026-10-22 fmt`, so keep each line within that width and author the blank-line separator so a reflow never merges it away. Place a comment only where the item is not self-explanatory.
- **No infallible `TryFrom`**: replace with `From`, or remove the impl if the call site is trivially inlinable.
- **`assert_eq!` order**: expected first, actual second: `assert_eq!(expected, actual)`.
- **`assert_matches!` for shapes**: in new or touched tests, assert a variant with `assert_matches!(result, Err(Error::Parse { .. }))`, not `assert!(result.is_err())` or `assert!(matches!(…))`: a failure prints the value, and the pattern pins the error kind rather than any error (`Err(_)` when the error type has no variant to name). The macro is not in the prelude: `use core::assert_matches;`.
- **Style**: prefer shadowing to `_str`, destructure `self` rather than `self.0`, put bounds in `where`, and import types directly.
- **Generic structs**: never put trait bounds on struct declarations,
  either inline (`struct State<T: Copy>`) or in a `where` clause.
  Put requirements on the `impl` blocks or methods that need them.
  Predicates on field types, such as `Slot<T>: Copy`, are no exception.
  Derives must add operational bounds to generated implementations,
  not to generated struct declarations. If a derive or field representation
  forces declaration bounds, fix the derive or agree on a representation/API
  change first. Do not propagate those bounds into enclosing structs.
- **Struct literals**: follow declaration order, including generated types; rustfmt/clippy do not check this.
- **Tests**: follow `.agents/conventions/tests.md` (naming `fn test_<what_to_test>_<case>`, one-brief `verifies that` doc comment, self-describing `#[case]` names). Reference: `objects/ring/cli/src/printer.rs`.

## Dataplane modules

- Keep `dataplane/src/lib.rs` short. Declare the module and its immutable configuration there, normally as one `#[repr(C)]` type implementing `Module` with `type Config = Self`. Keep SDK preparation and batch ownership in the adapter. Put classification, packet parsing, counters and actions with their owners in `src/`, not in the crate root.
- Resolve placement-specific state in `prepare`, not per packet. Name the usable view `XView`; add `XViewPrepared` only if a separate value must be opened or bound. Avoid a layer that only forwards calls.
- Put registration in `dataplane/examples/`. Select the target with `[[example]]` and `required-features`, without a `path` override. Use `staticlib` for a built-in worker. For a loadable `cdylib`, use `<name>_dp.rs` so Cargo produces the loader's required `lib<name>_dp.so` filename. Both use the same library code as host tests.
- Put the DWARF root and constants in a sibling `layout/` crate with `Cargo.toml`, `src/main.rs` and `meson.build`, not in `dataplane/src/bin/`. Generate Go views from the actual Rust configuration using the worker's target and profile. Do not maintain a second C layout.
- Set `unsafe_code = "forbid"` in each module crate's Cargo lints, including the layout crate, so the rule covers examples and tests too. Keep reusable unsafe boundaries in the SDK behind safe operations. Do not relax safety or specialize by burst size to improve a benchmark.
- Deny missing docs, raw borrows via references and wildcard enum arms. In the packet path, forbid `std` where `core` suffices, indexing and slicing that can panic, explicit panics, `unwrap`, `expect`, `unreachable!` and `unimplemented!`.
- Deny unused crate dependencies per target. When only a registration example needs the optional plugin runtime, check the library without the plugin feature (`cargo clippy --lib -- -D unused_crate_dependencies`) and lint the example separately with its feature and profile. Do not add dummy imports.
