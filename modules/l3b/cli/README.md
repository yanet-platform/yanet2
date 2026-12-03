# Configuration Documents

`create-service`, `update-service` and `update-module-config` retain their
current YAML documents and `--file` option. This is not a migration to a new
protobuf API or ProtoJSON format. Existing field names, default values, wire
requests and native network parsing remain unchanged.

Unknown fields at L3B-owned nesting levels are ignored by default, including
null values and entire unknown subtrees. Warnings on stderr identify their
field paths, never their values; paths are escaped and truncated after 256
characters, and at most 16 paths plus a summary are reported per document.
Machine-readable stdout is unchanged. An ignored field is not sent to the
server. Existing snake_case names remain the supported names; camelCase
spellings are not aliases.

Known fields still reject invalid types and values. Duplicate keys, YAML merge
keys, custom tags and alias references are rejected throughout the document,
including ignored subtrees. Mapping keys must be scalars. Null members of known
lists remain invalid. Unknown values have no known field schema and are not
subject to the integer rules below. Comments, quoted values and native network
values are not scanned as YAML syntax.

Known integer fields require unquoted nonnegative decimal scalars made of ASCII
digits and within the field's existing range. Hexadecimal, octal, binary,
signed, floating-point, boolean and quoted numeric forms are rejected. Leading
zero forms that YAML treats as strings remain invalid for integer fields.
Service names in destination rules must be string scalars, not numbers or
booleans implicitly converted to strings. This does not impose new service-name
or address restrictions.

Existing optional nulls remain supported: `dscp: null` means no marking, and
null protocol subtype endpoints select their existing defaults. Imported native
network semantics are unchanged.

The `v2` write inputs are strict: a field the writable block does not carry is an
error rather than a warning, because dropping it would accept a document that
means something else. The `v2 vs create` and `v2 vs update` documents carry a
`session_timeouts` container, which may be absent, `null` or `{}` — all meaning
every child stays absent, so the service uses the current defaults; a scalar or a
list in its place is invalid, and an explicit `0` is a value rather than an
absence. A `v2 module-config` document has no such field and rejects it. The v1
commands above are stricter: their `session_timeouts` container may be absent or
`{}`, but not `null`.

Invalid documents produce an invalid-input failure with their source file and
location or field path and do not send a mutation RPC. A connection may already
have been opened before parsing by an operational command.

## Paged v2 Reads

`v2 vs list`, `v2 vs list-sessions`, `v2 vs status`, `v2 service list`,
`v2 service status`, `v2 module-config list` and `v2 module-config status` are
paged. A page that does not finish states its continuation in a `hint:` line on
stderr, naming the flags to rerun with — the cursor and the filter or name the
request carried; the command itself is the one that was run. The rows themselves
stay on stdout. The hint is written even when stdout is a pipe or
`--format json`, so a script can follow the cursor; it is not part of the
machine-readable payload.

An explicitly empty `--cursor` is refused: omitting the flag starts from the
first page, while an empty value usually means a script variable was never set,
and silently re-reading page one would loop.

The v1 `list-sessions` keeps its old behaviour and still reports no cursor when
stdout is a pipe; only the v2 reads carry the stderr hint.

A status page of a deleted incarnation carries no accepted token, because there
is no accepted configuration left. The CLI prints such a page only when the
request pinned the incarnation and the page reports pending cleanup of a known
phase for it (`AVAILABLE` with `EXPIRY`, `READER_SAFETY` or `RECLAMATION`). An
unavailable group, or an available group whose phase is unstated or unknown,
reads the same as a live service whose token is missing, so the CLI refuses that
page before writing any page data: under `--format human` stdout stays empty and the
error goes to stderr, and under `--format json` the failure envelope written to
stdout holds no part of the page. A page that does carry a token is not refused
for its cleanup group; when the request pinned it and its cleanup phase is a
pending one, its runtime is still blanked to `-`, because the page reports
retained work rather than a live runtime. Without the pin the page describes the
current incarnation, so its slot counts stay observations. The refusal names the
pinned case as a page whose context is not established, and the unpinned case as
a page that carries an empty accepted token. The phase chooses the retention
rule; it is not a reading of the caller's context.

The status line reports the three contexts the contract makes the page carry,
each in its own field: `vs_incarnation=<base64>`, `parent=<name>
parent_incarnation=<base64>` and `observed_policy_publication=<base64>`. The
incarnations come from the page that passed the checks, never from the request
or a later lookup, so a retained page still names the deleted incarnation and its
historical parent. The observed publication is a page observation with no
presence on the wire, so an absent one prints `-`; it is never filled with the
accepted token.

The same status line reports the cleanup observation next to the runtime one:
`cleanup=<availability> cleanup_phase=<phase> retained_bytes=<size>
provenance=<base64>`. The availability is always printed, while the phase, the
size and the provenance appear only when the group is `available`: an
unavailable group is not a zero and its phase is not an observation either. The
phase names one of `expiry`, `reader-safety` and `reclamation`, and is printed
whether or not the request pinned an incarnation, because it describes the group
rather than the caller's context; an unstated or unknown phase prints `-`. The
size is optional on the wire, so an explicit `0` and an absent value are
different reports, and the provenance uses the same base64 form as every other
byte field of the line.

## Strict Configuration CI

Use the explicit offline validation commands to reject unknown fields:

```sh
yanet-cli l3b validate-service service.yaml
yanet-cli l3b validate-module-config module.yaml
```

These commands require a document and use the same loaders and wire conversion
as the operational commands. They do not read connection configuration files,
resolve endpoints, contact a Gateway or send any RPC. The shared CLI parser
still requires valid flag and environment-variable syntax: for example,
`--timeout 0` or `YANET_TIMEOUT=garbage` is a usage error (exit 2) before document
validation. Valid connection options are otherwise unused. Success exits 0;
invalid documents exit 1, with the usual human or `--format json` output. This
checks local document validity, not server state or deployment readiness. CI
must use a binary/schema that knows the fields being introduced.

## Configuration-First Rollout

Additive configuration can precede supporting binaries only after this
compatibility policy has reached the binaries applying it. Already released
strict binaries still reject unknown fields until upgraded; this change does
not fix them retroactively.

An unsupported field is ignored when the configuration is applied, not stored
for later activation. It takes effect only when a supporting binary reapplies
the configuration. Ignoring a security- or routing-critical requirement is not
proof that it is enforced: verify enforcement before relying on it.

Renaming or removing existing fields, or changing their meaning, is not made
compatible by ignoring additions. Compatibility between a new CLI and an old
backend is a separate concern; this policy does not negotiate backend features.
