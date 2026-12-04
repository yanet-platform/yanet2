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
- Proto compilation needs `protobuf-compiler` in CI.
- **Proto crates**: tonic-include crates expose `pub mod pb`, never `pub mod <crate>`; consume shared `common/rust/` crates through `extern_path`.
- **CLI crates**: the `code-cli` skill (`.agents/skills/code-cli/`) owns every CLI-specific rule — binary shape, arguments, output, errors, tests. Load it before touching `cli/`, `modules|devices|objects|operators/*/cli/` or `common/rust`.
- **Orphan rule**: never implement a foreign trait for a foreign type. Give the CLI a local enum/wrapper, implement the foreign trait there, then `From<Local> for Foreign`; free functions are not a substitute.
- **Visibility**: avoid `pub(crate)`; items are `pub` or private. Conceptual type API methods are `pub`, even in binaries.
- **Wire vs domain types**: parse and check invariants in the domain type; wire types get `From<Domain>` and use `TryFrom` only when fallible. Confirm module-specific validation (ACL permits non-contiguous masks, forward/decap do not) before generalising.
- **`Display`/`Serialize`**: own types implement `Display`; `Serialize` uses `serializer.collect_str(self)`. Never blanket-derive `Serialize` for a proto module with a manual implementation.
- **`fmt` imports**: `use core::fmt::{self, Display, Formatter};` with explicit `Result<(), fmt::Error>` (not `fmt::Result` alias).
- **`clippy::std_instead_of_core`** is deny-level via `[workspace.lints.clippy]` + per-crate `[lints] workspace = true`; prefer `core::` for anything `core` provides (`error::Error`, `fmt`, `net`, `str::FromStr`, `time::Duration`, `mem`, `iter`, `ops`).
- **Escape hatches** are `#[allow(clippy::std_instead_of_core)]` on an enclosing item (function or module), never the `use` itself — clippy's `useless_attribute` rejects that: generated code may emit `std::` paths we do not control. `core_io`-gated items (`std::io::ErrorKind`, `std::io::Cursor`) do not trip the lint and need no escape hatch.
- **`unused_crate_dependencies`** is deny-level via the CLI workspace's `[workspace.lints.rust]` and runs per compilation unit: a dependency only tests reach goes to `[dev-dependencies]`, an unreferenced one is removed. The single escape hatch is `#![allow(unused_crate_dependencies)]` on a binary that shares its package with a library (`cli/core/src/main.rs`). A module CLI never carries it. The SDK workspace (`bindings/rust`) leaves the lint off, except the standalone `yanet-packet`, and runs `cargo shear --deny-warnings` plus `-D unused_crate_dependencies` on library targets in CI, so its targets carry no placeholder imports.
- **Generated proto modules** allow only `clippy::std_instead_of_core` and `non_snake_case`, so a malformed doc comment in a `.proto` file fails clippy on the generated code — fix the comment, never widen the list.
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
- **Struct literals**: follow declaration order, including generated protos; rustfmt/clippy do not check this.
- **Tests**: follow `.agents/conventions/tests.md` (naming `fn test_<what_to_test>_<case>`, one-brief `verifies that` doc comment, self-describing `#[case]` names). Reference: `modules/pdump/cli/src/printer.rs`.
