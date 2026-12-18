# Protobuf API compatibility

Make only additive changes to a published API version. Use new numbers for
new fields and enum values. Preserve the behavior of requests that omit
new fields. You can also add messages, enums, RPCs and services.

- Do not rename or remove published declarations, reuse numbers, or change
  a field's type, cardinality or meaning.
- To retire a field, keep it with `[deprecated = true]` and document its
  replacement. Marking its name and number `reserved` does not make deletion
  compatible.
- For an incompatible change, introduce a new package version alongside the
  old one. Reserve the names and numbers of fields dropped from the new
  version. Match the directory and package suffix (`v2/` and `.v2`). The
  Go alias is the directory name immediately before the version:

  ```protobuf
  option go_package = "github.com/yanet-platform/yanet2/modules/l3b/controlplane/l3bpb/v2;l3bpb";
  ```

The gateway exposes `POST /api/<package>.<Service>/<Method>`. The same RPC
name is used in [permissions](../controlplane/etc/yanet2/auth/permissions.yaml)
without the `/api` prefix. When adding an RPC, review access rules and
update the affected Go, CLI and web clients.

## Checks

Run from the repository root with [Buf](https://buf.build/docs/installation/) installed:

```sh
make proto-lint
make proto-breaking
```

Without Buf, both targets skip the Buf checks with a warning. `proto-lint`
still tests and runs the repository's `go_package` linter.

`proto-breaking` compares against local `main`. On PRs that trigger the
[Proto Lint workflow](../.github/workflows/proto-lint.yml), CI compares
against the PR's base branch. See [buf.yaml](../buf.yaml) for the rules
and exceptions.
