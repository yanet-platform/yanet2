---
name: yanet-module-new
description: >-
  Create and integrate a new in-tree YANET2 module under modules/<name>/:
  dataplane, native shared-memory controlplane, generated Go views, FlatBuffers,
  Rust CLI, fuzz target, tests and every registration surface. Use when
  scaffolding a module or checking that a new one is registered everywhere.
---

# New YANET2 module

Create a module under `modules/<name>/` in the repository you are in, taking the current code as the source of truth. `AGENTS.md` → Module layout names the canonical modules (`forward`, `unrdup`, `dscp`); copy the wiring of the nearest one and read the rest from the tree, not from memory.

## Establish the contract

Before writing files, determine:

- the module name and its kebab-case, snake_case and PascalCase forms; ask when a compact name such as `samplefilter` could mean either `Samplefilter` or `SampleFilter`;
- packet matching and action semantics, IPv4/IPv6 support, malformed-packet behavior, counters and the configuration lifecycle;
- which RPCs and CLI commands expose that behavior.

Do not invent packet-processing semantics when the request does not establish them. Ask for the missing behavior, or create only the structural scaffold when that is what was requested.

## Layout

Create only the directories the requested behavior needs. A complete module has:

```text
modules/<name>/
  meson.build
  dataplane/
    config.h
    dataplane.c
    dataplane.h
    meson.build
  controlplane/
    <name>fb/v1/
      <name>.fbs       # RPC service and message tables
    <name>shm/         # builds and frees the shared-memory configuration without cgo
      build.go
      build_test.go
      free.go
      free_test.go
    backend.go
    cfg.go
    mod.go
    service.go
    service_test.go
  cli/
    Cargo.toml
    build.rs
    src/
  tests/functional/
    <name>_test.go
    fuzz_test.go
```

## Dataplane

`modules/<name>/dataplane/meson.build` builds a static library and hands the dataplane a dependency; startup then finds the module by its constructor's name:

```meson
lib_<name>_dp = static_library(
  '<name>_dp',
  dp_sources,
  dependencies: dp_dependencies,
  install: false,
)

lib_<name>_dp_dep = declare_dependency(
  link_with: lib_<name>_dp,
  link_args: [
    '-Wl,--require-defined=new_module_<name>',
    '-Wl,--export-dynamic-symbol=new_module_<name>',
  ],
  dependencies: dp_dependencies,
)

dataplane_module_deps += lib_<name>_dp_dep
```

Copy the dependency variable names from the neighboring module.

- The configuration in shared memory starts with `struct cp_module cp_module`. Declare shared-memory references with the pointer-shaped field types the current APIs expect and reach them through `ADDR_OF()` and `SET_OFFSET_OF()` from `common/memory_address.h`; never store a process-local pointer value.
- The handler takes the current signature and reads its configuration from the execution context:

```c
static void
<name>_handle_packets(
	struct dp_worker *dp_worker,
	struct module_ectx *module_ectx,
	struct packet_front *packet_front
) {
	struct <name>_module_config *config = container_of(
		module_ectx->abs_cp_module,
		struct <name>_module_config,
		cp_module
	);
```

- Iterate with `packet_list_pop(&packet_front->input)` and hand every packet to a destination: `packet_front_output()` or a drop. Never strand a packet.
- Export `new_module_<name>()`. It returns `NULL` when allocation fails and zeroes the whole descriptor before returning it, because the loader copies every field of `struct module`, including the ones this constructor leaves unset.
- When related shared-memory arrays grow, allocate every replacement first and commit the new offsets and counts together.

## Controlplane

- Define the `rpc_service` and its request and response tables in `<name>fb/v1/<name>.fbs`. Follow the neighboring module's FlatBuffers namespace and include shared types as needed.
- Add the repository-relative schema path without `.fbs` to `FB_SERVICES` in `common/commonfb/flatbuffers.mk`. Run `make flatbuffers-go` to generate Go types, verifiers and gRPC bindings. The shared Meson target `common-flatbuffers` already belongs to `go_codegen_targets`. Keep generated `*.fb.go` and `*.bfbs` files out of Git.
- The Go views of the C structures come from `controlplane/native/layout`. Add `#include "modules/<name>/dataplane/config.h"` to `controlplane/native/layout/c/types.c`, add the configuration struct to `native_layout_roots` in `controlplane/native/layout/meson.build`, and add the module's enum constants to `native_layout_modules` when the Go side names them. `make native-layout` generates the views into the source tree; never write them by hand.
- `<name>shm.NewConfig` builds a configuration in an agent's memory without cgo, in the order the dataplane's C reads it. Check the module name with `cpconfig.CheckModuleNames` and refuse caps and malformed input before allocating; exhaustion is `shmalloc.ErrNoMemory`. After `cpconfig.InitModule`, one deferred destroy frees what a failed build took.
- `<name>shm.FreeConfig` frees with `cpconfig.TryDestroyModule` and `cpconfig.DestroyReleased`, which returns the agent's hold so a superseded configuration is reclaimed.
- The module attaches with `modulebase.NewNativeBase`, its backend publishes a complete replacement configuration through `cpconfig.UpdateModules`, and a failed publish leaves the previous configuration intact. Errors reach the caller through `crud.PublishError` and `crud.DeleteError`.
- Write the service over `crud.NewCore`, following `.agents/conventions/tests.md` for its tests.

## CLI

- The crate lives in `modules/<name>/cli` and its binary is `yanet-cli-<name>`; model it on `modules/dscp/cli`.
- Generate the client from the same schema with `ync_build::flatbuffers` in `build.rs`.
- Root `Cargo.toml` lists workspace members one by one: add `modules/<name>/cli`.

## Fuzzing

`tests/functional/fuzz_test.go` holds `Fuzz<Name>`, as `modules/dscp/tests/functional/fuzz_test.go` does. It builds the configuration once with the package's harness helpers, seeds frames from `nativetest.FuzzSeeds` and sends each fuzzed frame through `FuzzRound`. The seeds run as an ordinary test, and the nightly fuzz workflow finds the target by its name.

## Tests

- Tests are Go. Module behavior runs through `controlplane/native/nativetest` (`nativetest.NewDataplane`), as `.agents/conventions/tests.md` requires; packet cases go in `tests/functional/<name>_test.go`.
- The builder's tests in `<name>shm` cover refusals, contents, exhaustion and free balance over an agent in Go memory.
- A new C or Meson test needs the maintainers' agreement first.

## Registration

A module is wired in these places; a miss in any of them builds green and ships broken:

| What | Where |
|---|---|
| Meson subdirectories | `modules/<name>/meson.build` and `subdir('<name>')` in `modules/meson.build` |
| Dataplane library | `dataplane_module_deps` in `modules/<name>/dataplane/meson.build` |
| Dataplane startup | the module's snake_case type in `default_modules`, `dataplane/dataplane.c` |
| FlatBuffers service | `FB_SERVICES` in `common/commonfb/flatbuffers.mk` |
| Go views | `controlplane/native/layout/c/types.c` and `native_layout_roots` in `controlplane/native/layout/meson.build` |
| Bundle configuration | an optional field in `ModulesConfig`, `controlplane/bundle/cfg.go` |
| Bundle service | the service factory in `controlplane/bundle/bundle.go` |
| Rust workspace | `members` in the root `Cargo.toml` |
| CLI build | `CLI_MODULES` in the root `Makefile` |
| CLI package | `usr/bin/yanet-cli-<name>` in `debian/yanet2-cli.install` |
| Go build packages | `./modules/<name>/controlplane/...` in `NATIVE_PACKAGES`, root `Makefile` |
| Go test packages | `./modules/<name>/tests/functional/...` in `NATIVE_TEST_PACKAGES`, root `Makefile` |
| Source tracking | `!/modules/<name>/` in the root `.gitignore` |

## Verify

From the repository root:

```sh
make build
make test
go test ./modules/<name>/tests/functional -run '^$' -fuzz '^Fuzz<Name>$' -fuzztime 60s
make gate
```

## Avoid

- Reading the configuration from `module_ectx->data`.
- Omitting `struct dp_worker *` from the handler.
- Publishing partially constructed parallel arrays.
- Adding a cgo binding or a C control-plane API for the module; its configuration is built natively.
- Replacing the layout above with ad-hoc units under `dataplane/` and `controlplane/`.
