# AGENTS.md

Keep under 8 KB: code, build/environment facts and repository review rules. Process rules belong in skills, hooks or linters.

## Project

YANET is a high-performance software router on DPDK: C + DPDK dataplane (`dataplane/`, `modules/*/dataplane/`), Go control plane (`controlplane/`, `modules/*/controlplane/`, `operators/`), Rust CLIs (`cli/`, `modules/*/cli/`), TypeScript/React web UI (`web/` shell + co-located `modules|operators|devices/<name>/web/`).

Data flow: CLI (Rust) → gRPC → gateway (Go) → gRPC → module control plane (Go) → shared memory → dataplane (C). The dataplane keeps the last valid config if upper layers fail; updates apply atomically.

## Build & test

```bash
git submodule update --init && meson setup build   # once; DPDK is a meson subproject
make all | make build | make cli                   # everything | meson compile -C build | cargo build --release --workspace --bins
npm ci && npm run build -w web                     # web is an npm workspace: install at repo root
make setup-debug | make setup-asan                 # debug / ASan+UBSan builds
make test | make test-asan | make test-tsan        # Go + meson tests
make test-functional                               # QEMU VM suite
meson test -C build <name>; make build && go test -count=1 ./modules/route/...
make proto-lint | make lint-go | make lint/clang-syntax | make lint-commit
make proto-go | make native-layout                 # *.pb.go | Go shm views; both before go lint
make gate                                          # CI checks for the layers changed since origin/main; prints failures only
make hooks                                         # install git hooks (once per clone)
make fuzz [MODULE=<name>]
```

[Shared Docker caches](docs/docker-cache.md).

## Layout

- `dataplane/` — DPDK binary (`main.c`, `config.c`, `dpdk.c`, `worker.c`, `drivers/`).
- `controlplane/` — `gateway/`, built-in services (`builtin/`), native shm readers and builders (`native/`), published-config store (`configstore/`), root protos (`ynpb/`), `yncp/`, entrypoint `cmd/yncp-director`.
- `modules/` — packet-processing modules; `devices/` — device adapters (`plain`, `vlan`, `trafgen`, `vxlan`), same layout.
- `operators/` — Go daemons above the gateway: `pipeline`, `route` (`cmd/` + `internal/` + `operatorpb/` + `cli/`), `generic`, `bird-adapter`, `neighbour-sidecar`, `neighbours` (web only here).
- `lib/` — C support libs (`controlplane`, `dataplane`, `dataplane_ut`, `classify`, `fwstate`, …); `api/` — public C API headers; `bindings/rust/` — Rust module SDK (own workspace).
- `common/` — shared code: `go/` (`xcfg`, `xcmd`, `xerror`, `xgrpc`, `logging`, …), `rust/`, `commonpb/`, `filterpb/`, C headers (`lpm.h`, `hash.h`, `memory*.h`).
- `cli/` — Rust CLI workspace: `core/` (crate `yanet-cli`, aliased `ync`), `modules/{inspect,pipeline,function,counters,common}`.
- `lint/` — repo linters (`style`, `commit`, `protobuf`); `docs/`, `deploy/`, `debian/`, `subprojects/dpdk/`.

- `lab/` — local QEMU lab library; `cmd/yanet-lab/` — developer-only lab CLI (not packaged); `tests/functional/framework/` — QEMU harness shared by functional tests and the lab (imports `testing`).
- `tools/` — developer tools, not packaged: configuration snapshot and hardware-free replay (`tools/README.md`).

### Module layout (canonical — forward, unrdup, dscp as reference)

```
modules/<name>/
  controlplane/  <name>pb/ protos, <name>shm/ (native cgo-free builder), mod.go (BuiltInModule, New(opts)), backend.go (publish path), service.go (+_test), cfg.go
  dataplane/     config.h (shm config struct), dataplane.c/h (entry; hot paths are static inline in headers)
  cli/           Rust crate (build.rs runs ync-build)
  tests/         functional/ (nativetest packet tests, fuzz_test.go)
  [internal/]
```

Active modules: `route, acl, l3b, blackhole, forward, decap, nat64, nat64s, fwstate, dscp, pdump, route-mpls, mirror, unrdup`. L3B object builders live under `objects/l3b/controlplane/`; their layouts and type registration live in `modules/l3b/dataplane/`. Dataplane symbols are exported via meson `--require-defined=new_module_<name>`.

Shared-memory pattern: `modulebase.NewNativeBase` agent → `<name>shm.NewConfig` builds the config without cgo → `cpconfig.UpdateModules` publishes it; the dataplane reads it atomically. Exported Go APIs whose arguments index C arrays (device IDs, queue/worker indices) validate the range in Go. Multi-extent `shm.VSlice` elements hold no pointers, except self-relative ones into the same slice written through `sdk.MapVSlice`.

Rust CLI: a CLI is registered in THREE places that move together — root `Cargo.toml` members, root `Makefile` (`CLI_CORE_MODULES` / `CLI_MODULES`), `debian/yanet2-cli.install`; a miss in the last two builds green and is never installed. Private CLIs are standalone workspaces.

## Conventions

Language rules: `.agents/conventions/{go,rust,c,ts}.md` — read the one for your language (Claude Code loads them via `.claude/rules/`); all languages: `comments.md`, `tests.md` there.

- Go code takes no cgo (`make native-nocgo` refuses `import "C"`). After native changes run `meson compile -C build` before direct Go commands: Go tests start the C dataplane helper it builds. Shm layout or `YANET_MODULE_ABI_VERSION` changes need rebuilt binaries and coordinated restarts; stop attached processes before removing stale `/dev/hugepages/yanet*`.
- Skills live in `.agents/skills/<name>/` (symlinked from `.claude/skills/`). Hooks in `.agents/hooks/` (`.claude/settings.json`, `.codex/hooks.json`; Codex needs `/hooks` trust) format edited files and refuse writes on `main`, whole-tree `git add`, `--no-verify`, `git stash` and git commands that discard changes.
- Test invariants, not CLI prose (ASCII-only paths and canonical MAC/hex are contracts). Dataplane-module behavior must use and extend `dataplane_ut` (native tests: `nativetest`); see `tests.md`.
- Race tests need targeted `-run` repetition (~10–20 runs).
- `modules/*/tests/vm` exit code 127/3 means binaries are not staged, not a product defect.
- Benchmarks exercise the claimed path; `for b.Loop()` suppresses inlining — check allocations with `-gcflags=-m`.

## Worktrees

Default to worktrees in `.claude/worktrees/` (Claude) or `.agent-state/worktrees/` (Codex), from confirmed `origin/main`. Explicit user requests permit a task branch in the current checkout instead. Confirm root/branch; preserve existing changes. Otherwise keep primary on `main`, writing only ignored absolute paths there. Never edit tracked files on `main`. Go/build gates need their own configured `build/` and initialized submodules; only cargo/npm gates may link primary `build/` and `*.pb.go`.

## Commits & PRs

- PR review comments (inline, summaries, replies): English only, never mixed.
- Never `git commit`/`--amend` unless the request asks for it; never `stash`/`checkout`/`reset`/`restore` to A/B a pre-existing state — read `git show HEAD:<path>` instead.
- Subject: `feat|fix|refactor|perf|chore|docs|test|build|ci|style(<scope>)[!]: brief` — scope mandatory (lowercase, comma-separated), brief lowercase, no trailing period, no code-level detail. Enforced by the `commit-msg` hook and CI.
- No `Co-Authored-By` / `Generated with` footers.
- PR title = commit subject format. Body: bullets starting with a capital and ending with a period, `Closes #<n>.` when applicable, no `## Summary` header, no test-plan section.
- Mark breaking changes with `!`. Explain the break and migration in PRs and release notes. No cumulative upgrade log.
- GitHub via `gh`: reads freely, writes (PRs, comments, issues) only when the task asks.

## Working with agents

- One agent writes a change; subagents explore, reproduce, measure or review (`yanet-review`) in fresh context. Parallel writers only for independent PRs in own worktrees.
- A change to a shared primitive, return value or data-flow site starts with a grep of every consumer, generated and gitignored trees included.
- Verify a relayed claim against the code before repeating it; when readings diverge materially, ask with concrete options.

## Dependencies

DPDK v23+ (submodule) · Go 1.27.1+ · Rust 1.100+ (rustfmt nightly-2026-10-22) · Meson 1.3+ · CMake 3.5+ · Protobuf 3.0+ (protoc-gen-go ≥ 1.36.5, protoc-gen-go-grpc ≥ 1.5.1).
