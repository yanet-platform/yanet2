# FlatBuffers API compatibility

Keep changes to a published API version additive. Preserve the behavior of
requests that omit new fields.

- Append optional fields to the end of a table. YANET schemas use declaration
  order for field IDs. Keep existing names, types, defaults, required flags
  and meanings unchanged. Field names can serve as YAML keys and determine
  the generated accessors used by Go clients and the CLI.
- To retire a field, keep its slot, mark it `(deprecated)` and document the
  replacement. Migrate callers first because regenerated bindings omit its
  accessors. Never reuse the slot.
- Keep struct layouts fixed, including field order, types and size. Even
  appending a field can change the stride of a vector of structs.
- Preserve enum values and union tags, including the order of implicitly
  numbered entries. Check how older readers handle new values before sending
  them. They may reject unknown union tags.
- Check for `reject_unknown_fields`, as in [L3B v2](../modules/l3b/controlplane/l3bfb/v2/l3b_v2.fbs).
  An older Go verifier for a strict root rejects extra fields even in nested
  tables. Treat sending those fields as a breaking change.

Keep each RPC's fully qualified service name, method name, request and response
types, and streaming directions unchanged. For example, the gateway exposes
`POST /api/controlplane.ynfb.v1.ReadinessService/Ready`. The corresponding
[permission](../controlplane/etc/yanet2/auth/permissions.yaml) uses the gRPC
path `/controlplane.ynfb.v1.ReadinessService/Ready`. Review access rules when
adding an RPC.

For a breaking change, introduce a new version with matching directory and
namespace suffixes, such as `v2/` and `.v2`. Coordinate the rollout across
affected services, gateway, Go clients, CLI and web UI. Update permissions,
operator configs and binary schemas as needed. Migrate or recapture affected
[snapshots](../tools/README.md).

## Checks

CI does not compare schemas with the PR base. To compare the Ring schema
with `origin/main`, run these commands from the repository root.

```sh
mkdir -p build
schema=objects/ring/controlplane/ringfb/v1/ring.fbs
git show "origin/main:$schema" > build/ring-base.fbs &&
    flatc --warnings-as-errors --conform build/ring-base.fbs "$schema"
```

For schemas with imports, resolve each side's includes from its own revision.
Review the diff and test the affected clients and services. `flatc --conform`
can miss field renames, optional fields becoming required, added struct
fields and changes to RPC signatures or streaming modes.

Run `make flatbuffers-go` at the repository root to regenerate Go bindings
and verifiers. Run `make test-flatbuffers` to exercise all four RPC shapes
between the Rust client and the Go test service.
