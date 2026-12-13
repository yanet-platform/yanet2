# Protobuf API Compatibility Policy

All gRPC/protobuf APIs in YANET2 are versioned with a `.v1` fully-qualified package name — enforced by directory layout and the custom `go_package` linter. This document defines what is frozen, what kinds of changes are safe, and what is forbidden, with the `buf breaking` CI gate ensuring no wire-incompatible change can land on `main`.

## API Surface Inventory

The following versioned package families are covered by the breaking gate.

**Gateway core** — `controlplane/ynpb/v1/`
- Package prefix: `controlplane.ynpb.v1`

**Shared types** — `common/*/v1/`
- `common.commonpb.v1` — IP addresses, ranges, MAC addresses, metrics, targets
- `common.filterpb.v1` — packet filter types
- `common.readinesspb.v1` — readiness probes

**Per-module services** — `modules/<name>/controlplane/<name>pb/v1/`
- `modules.acl.controlplane.aclpb.v1`
- `modules.decap.controlplane.decappb.v1`
- `modules.dscp.controlplane.dscppb.v1`
- `modules.forward.controlplane.forwardpb.v1`
- `modules.fwstate.controlplane.fwstatepb.v1`
- `modules.nat64.controlplane.nat64pb.v1`
- `modules.pdump.controlplane.pdumppb.v1`
- `modules.route.controlplane.routepb.v1`
- `modules.route_mpls.controlplane.routemplspb.v1` (directory `route-mpls`, package `route_mpls` — see Exclusions)

**Devices** — `devices/<name>/controlplane/<name>pb/v1/`
- `devices.plain.controlplane.plainpb.v1`
- `devices.vlan.controlplane.vlanpb.v1`

**Standalone objects** — `objects/<name>/controlplane/<name>pb/v1/`
- `objects.fwstate.controlplane.fwstatemappb.v1`
- `objects.ring.controlplane.ringpb.v1`

**Operators** — `operators/<name>/.../v1/`
- `operators.pipeline.operatorpb.v1`
- `operators.route.operatorpb.v1`
- `operators.forward.operatorpb.v1` and `operators.decap.operatorpb.v1` exist only as runtime
  `ReadinessService` and `MetricsService` names of the static module operator
  (`common/go/operator`), not as proto packages
- `operators.bird_adapter.adapterpb.v1` (directory `bird-adapter`, package `bird_adapter` — see Exclusions)

The unused pre-v1 `modules.balancer2.controlplane.balancerpb.v1` package and its CLI were intentionally removed. Its breaking-gate exclusion remains for comparisons against revisions that contain it. See [Upgrade notes](upgrade.md#balancer2-scaffold-and-cli-removed).

## Package and Layout Conventions

The package name is derived from the file's repo-relative directory path, ending in `.v1`. The proto source lives in a `v1/` subdirectory. The `go_package` option follows the pattern:

```protobuf
option go_package = "github.com/yanet-platform/yanet2/<dir-path>/v1;<alias>";
```

The alias (e.g., `ynpb`, `aclpb`, `routemplspb`) keeps the Go package identifier stable so existing consumers only gain a `/v1` suffix in the import path — they do not need to rename any Go symbols. Shared protos are compiled with `-I <repo-root>` so they register under their full repo-relative path and can be imported across modules.

## Additive (Safe) Changes

The following changes are backwards-compatible and pass the gate:

- Adding a new field with a previously unused field number.
- Adding a new `message` or `enum` type.
- Adding new values to an existing `enum` (with a new number).
- Adding a new RPC method to an existing service.
- Adding a new `service`.

## Breaking (Forbidden) Changes

The following changes are wire-incompatible and are blocked by the gate on any frozen `.v1` package:

- Changing or reusing a field number.
- Changing a field's type or cardinality (e.g., `string` → `bytes`, singular → repeated).
- Renaming or removing a field, message, enum value, RPC, or service.
- Renaming the package itself.

The package and service name together form the gateway's HTTP-to-gRPC wire route (`POST /api/<package>.<Service>/<Method>`). A rename therefore breaks the Rust CLI clients, the web client, and the auth permissions file at `controlplane/etc/yanet2/auth/permissions.yaml` simultaneously — and must never happen in place. When a genuinely incompatible evolution is required, create a new versioned package (`.v2` in a `v2/` directory) rather than modifying the existing one.

## Deprecating and Removing Fields

The gate's `PACKAGE` category includes `FIELD_NO_DELETE` and related `*_NO_DELETE` rules, which means deleting a field, message, enum value, RPC, or service from a frozen `.v1` package fails `make proto-breaking` — even if its number and name are subsequently marked `reserved`. Deletion is therefore forbidden in place; the only compliant way to retire a field within an existing `.v1` package is to keep it on the wire and mark it deprecated:

```protobuf
string legacy_name = 3 [deprecated = true]; // Use new_name instead.
```

Keep the field declaration present so existing serialized data continues to decode correctly and so the gate does not fire.

The `reserved` keyword is still useful in two narrower cases. First, when carving out a new versioned package (`.v2` in a `v2/` directory) you may drop fields that existed in v1; reserve their old numbers and names in the v2 message so they can never be accidentally recycled:

```protobuf
message Foo {
  reserved 3;
  reserved "old_field";
}
```

Second, `reserved` is appropriate for field numbers that were removed from a package before its v1 freeze, where no `*_NO_DELETE` violation can occur because the deletion predates the gate baseline. In both cases the rule is the same: never reuse a field number, even for a field of the same type.

## What the Gate Enforces

`buf breaking` runs on every pull request, comparing the branch against its base using the `PACKAGE` breaking-change category configured in `buf.yaml`. The `PACKAGE` ruleset catches wire-incompatible changes at the package, file, message, field, enum, and RPC level — covering all cases described above. Critically, it is additive-only for existing packages: it blocks deleting fields, enum values, messages, RPCs, and services (via the `*_NO_DELETE` rules) in addition to catching type and number changes, so the only safe in-place evolution of a frozen `.v1` package is adding new elements. For the full rule taxonomy, see the [buf breaking overview](https://buf.build/docs/breaking/overview).

In CI (`proto-lint.yml`), the `buf-breaking` job runs only on pull requests (not on direct pushes to `main`), comparing against the pull request's own base branch. For an ordinary pull request that base is `main`. For one opened against another branch it is that branch, so the parent's breaking changes are not reported against the child.

## Documented Exclusions and Rule Exceptions

The following entries in `buf.yaml` intentionally deviate from the defaults. Each has a specific reason.

**`modules.excludes`**
- `subprojects` — vendored DPDK source; not part of the YANET API surface.
- `.claude` — agent worktree directories; not source files.

**`breaking.ignore`**
- `modules/balancer2` — the unused pre-v1 declarations and clients were intentionally removed. Keep the exclusion while comparisons can target revisions containing the package; this is not a freeze of the deleted API.
- `modules/nat64/controlplane/nat64pb/v1/nat64.proto` — the #2197 migration intentionally replaces all three NAT64 prefix byte fields with the shared family-typed IPv6 prefix message in one cutover. Remove this line after the new wire shape reaches `main`.
- `controlplane/ynpb/v1/module.proto` — removed intentionally because no gateway ever registered or exposed its service, so no runtime route existed.
- `operators/forward/operatorpb` and `operators/decap/operatorpb` — the readiness packages of the forward and decap operators were deleted on purpose. The static module operator preserves `/operators.<name>.operatorpb.v1.ReadinessService/Ready` and also registers `/operators.<name>.operatorpb.v1.MetricsService/GetMetrics` as runtime routes using the shared readiness and metrics messages. These runtime names do not recreate proto packages, and no generated client of the deleted packages existed outside the operators themselves.

**`breaking.ignore_only`**
- `FIELD_SAME_NAME` and `FIELD_SAME_JSON_NAME` for `modules/dscp/controlplane/dscppb/v1/dscp.proto` allow the destination fields to become `destination_prefixes4` and `destination_prefixes6`. Their field numbers and types stay unchanged, and the generic operator accepts the old YAML names as aliases. Regenerate API clients for the renamed fields. Other compatibility checks still apply; remove these name exceptions once the rename reaches the comparison base.
- `RPC_NO_DELETE` and `PACKAGE_MESSAGE_NO_DELETE` for `modules/pdump/controlplane/pdumppb/v1/pdump.proto` allow `PdumpService.ReadDump` and its record messages to be removed on purpose in #3804. A ring is read through its own service instead, `RingService.ReadRecords` of `objects.ring.controlplane.ringpb.v1`, by ring name. No surviving message lost a field. A client that still calls `ReadDump` gets `Unimplemented`; see [Upgrade notes](upgrade.md#ring-records-are-read-through-the-ring-service). Other compatibility checks still apply; remove these two entries once the removal reaches the comparison base.

**`lint.except`** — six identifier-naming rules are disabled globally because enforcing them would require renaming existing wire identifiers, which would itself be a breaking change:
- `ENUM_VALUE_PREFIX`
- `ENUM_ZERO_VALUE_SUFFIX`
- `RPC_REQUEST_STANDARD_NAME`
- `RPC_RESPONSE_STANDARD_NAME`
- `RPC_REQUEST_RESPONSE_UNIQUE`
- `SERVICE_SUFFIX`

**`lint.ignore_only`**
- `PACKAGE_DIRECTORY_MATCH` for `modules/route-mpls` and `operators/bird-adapter` — hyphenated directory names cannot match the underscored package identifier that protobuf requires (`route_mpls`, `bird_adapter`). The mismatch is structural and cannot be resolved without a rename.
- `ENUM_VALUE_UPPER_SNAKE_CASE` for `common/filterpb` — the `FragmentKind` enum has legacy wire values (`Any`, `None`, `Frag`) that use mixed case. Renaming them to screaming snake case would change the wire names and break existing serialized data.

## Freeze Status

All surfaces listed in the API Surface Inventory are frozen as of the `buf breaking` gate landing. The CI gate prevents regressions from that point forward.

The former `modules/balancer2` API was removed before v1 freeze. Its retained `breaking.ignore` entry covers intentional deletion, not an active API or a compatibility promise for the separate `l3b` service.

## Running the Checks Locally

Requires `buf` to be installed ([installation guide](https://buf.build/docs/installation)). Both targets soft-skip with a warning if `buf` is absent.

```bash
# Run buf lint + the custom go_package linter
make proto-lint

# Run buf breaking against main
make proto-breaking
```

`make proto-lint` also runs the custom Go-based `protolint` tool that checks `go_package` alignment across all protos. `make proto-breaking` invokes `buf breaking --against ".git#branch=main"` — run it on a feature branch to catch issues before opening a PR. It always compares against `main`, so for a pull request opened against another branch, point it at that branch instead to match what CI will check.

## PR Author Checklist

- [ ] Editing an existing `.v1` package? Only add new fields, messages, enums, or RPCs — never renumber, retype, rename, or remove.
- [ ] Retiring a field? Keep the declaration and mark it `[deprecated = true]` with a comment pointing at the replacement. Do NOT delete the field from a frozen `.v1` package — the gate forbids it. Reserve old numbers and names only when creating a new `v2` package.
- [ ] Ran `make proto-lint` locally and it passed with zero errors.
- [ ] Ran `make proto-breaking` locally and it passed with zero errors.
- [ ] Added a new RPC or service? Updated all consumers: Go generated code, Rust CLI `build.rs`, web client, and `controlplane/etc/yanet2/auth/permissions.yaml`.
- [ ] Need an incompatible change? Open a discussion about introducing a `.v2` package in a `v2/` directory instead of modifying the existing one.
