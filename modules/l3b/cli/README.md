# Configuration Documents

`create-service`, `update-service` and `update-module-config` retain their
current YAML documents and `--file` option. This is not a migration to a new
protobuf API or ProtoJSON format. Existing field names and native network
parsing remain unchanged. Default values and wire requests keep their shape;
the meaning of the numbers in `session_timeouts` changes to milliseconds, see
below.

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
null protocol subtype endpoints select their existing defaults. In contrast,
`session_timeouts: null` is not a valid structure; omit it or use `{}` for the
current defaults. Imported native network semantics are unchanged.

L3B v1 `session_timeouts` values are unsigned integers in milliseconds. Each
omitted or zero field uses 60000 ms (60 seconds). Omit the entire map or use `{}`
to select all defaults. For example, `session_timeouts: {udp: 500}` sets the UDP
lifetime to half a second.

Multiply old nonzero values in seconds by 1000. The largest supported value is
4,294,967,295 ms. Leave omitted and zero fields unchanged. Update gRPC clients
that send seconds as well.

Upgrade and restart the control plane and dataplane together. Do not reuse L3B
state published by a different version. Apply converted values only to the
upgraded service. On rollback, restore the original values in seconds.

The `v2` write inputs are strict: a field the writable block does not carry is an
error rather than a warning, because dropping it would accept a document that
means something else. The `v2 vs create` and `v2 vs update` documents carry a
`session_timeouts` container, which may be absent, `null` or `{}` — all meaning
every child is absent, so each child resolves to its own default rather than to a
value the document carried; a scalar or a list in its place is invalid, and an
explicit `0` is a value rather than an absence. A `v2 module-config` document has
no such field and rejects it. The v1 commands above are stricter: their
`session_timeouts` container may be absent or `{}`, but not `null` — an older v1
rule that F18 does not share.

Invalid documents produce an invalid-input failure with their source file and
location or field path and do not send a mutation RPC. A connection may already
have been opened before parsing by an operational command.

## Paged v2 Reads

Everything the `v2` subcommands describe — writes, filters, retention and the
status line — is what registration will expose: the `v2` service is not registered
in this release, so a request that reaches it fails as `service_unregistered`, a
gRPC `NotFound` the gateway marks as an unregistered service; the CLI reports it
with exit code 3 and a hint pointing at `yanet-cli gateway list`. Local refusals
below — document strictness, base64 and width checks, an empty `--cursor`, half a
parent filter, an F01 name — still fail before any request is sent. The v1
commands above are unaffected.

`v2 vs list`, `v2 vs list-sessions`, `v2 vs status`, `v2 service list`,
`v2 service status`, `v2 module-config list` and `v2 module-config status` are
paged. A page that does not finish states its continuation in a `hint:` line on
stderr, naming the flags to rerun with — the cursor, the filter or name the
request carried, and the incarnation it pinned; the command itself is the one
that was run. The rows themselves stay on stdout. The hint is written even when
stdout is a pipe or `--format json`, so a script can follow the cursor; it is not
part of the machine-readable payload.

`v2 vs get`, `v2 service get` and `v2 module-config get` page through the
accepted export in `SnapshotPage` chunks instead: one invocation issues one RPC
per page and assembles one document, and the command prints either the complete
document or an error, never a truncated one. They take no `--cursor` and offer
no continuation: a run that is interrupted starts again from the first page.

On a list or status read, an explicitly empty `--cursor` is refused: omitting the
flag starts from the first page, while an empty value usually means a script
variable was never set, and silently re-reading page one would loop.

Every paged list or status read takes `--limit`, where `0` selects the server
default; the three `get` reads take no limit. The hint repeats the cursor, the
filter or name and the pinned incarnation, never a non-default limit, so a rerun
that follows it asks for the default page size again.

The `v2 vs list` filter is a pair: `--parent` and `--parent-incarnation` are
required together, because the name and the incarnation select one parent
between them, and one without the other is refused before the request is built.
Omitting both lists every virtual service. The name is held to F01 (1..255 ASCII
`[A-Za-z0-9_.-]`) and the incarnation to 1..256 bytes once decoded.

Under `--format human` a status or publication line is written to stderr like
the hint, so stdout keeps carrying only rows. A response that carries no page,
or a status or publication page without its `PageEnd`, is refused rather than
printed, because a page without an end cannot say whether its traversal
finished. A session page must name the chain identity and the clock domain it
was read in, so even a page with no sessions carries both.

A page whose own context does not hold up is refused the same way, before
anything is printed: an absent or unnamed parent, a parent incarnation outside
1..256 bytes, a real group without its key or incarnation, a real port above
65535, and a page naming another object or another incarnation than the request
asked about. `parent` is required on every status page, retained or not, and
`reals=0` is a whole page, not an absent one. The three `get` reads assemble at
most 4 MiB and 65536 pages per document and refuse a longer chain rather than
truncating it.

The v1 `list-sessions` keeps its old behaviour and still reports no cursor when
stdout is a pipe; only the paged list and status reads carry the stderr hint.

A status page of a deleted incarnation carries no accepted token — the line
prints `accepted_token=` with nothing after the `=`, the same empty-bytes form as
the provenance — because there is no accepted configuration left. The CLI prints
such a page only when the request pinned the incarnation
(`--incarnation=<base64>` on `v2 vs status`, 1..256 bytes after decoding, empty
refused) and the page reports pending cleanup of a
known phase for it (`AVAILABLE` with `EXPIRY`, `READER_SAFETY` or `RECLAMATION`). An
unavailable group, or an available group whose phase is unstated or unknown,
reads the same as a live service whose token is missing, so the CLI refuses such
a page that carries no token before writing any page data: stdout stays empty
and the error goes to stderr under `--format human`, and the failure envelope
written to stdout under `--format json` holds no part of the page. A page that
does carry a token is not refused for its cleanup group; when the request pinned
it and its group is `AVAILABLE` with a pending phase, its runtime is still
blanked to `-`, because the page reports retained work rather than a live
runtime. Without the pin the page describes the current incarnation, so its slot
counts stay observations. The refusal names the pinned case as a page whose
context is not established, and the unpinned case as a page that carries an
empty accepted token. The phase chooses the retention rule; it is not a reading
of the caller's context.

The status line reports the three contexts the contract makes the page carry:
`vs_incarnation=<base64>`, the parent as `parent=<name>` with
`parent_incarnation=<base64>`, and `observed_policy_publication=<base64|->`. The
incarnations come from the page that passed the checks, never from the request
or a later lookup, so a retained page still names the deleted incarnation and its
historical parent. The observed publication is a page observation with no
presence on the wire, so an absent one prints `-`; it is never filled with the
accepted token.

The same status line reports the cleanup observation next to the runtime one:
`cleanup=<availability>`, `cleanup_phase=<phase>`, `retained_bytes=<size>` and
`provenance=<base64>`. The availability is printed whenever the page carries a
cleanup group; without one, all four fields print `-`. It names `available`,
`unavailable` or `not-applicable`, and prints `unspecified` both for the defined
`AVAILABILITY_UNSPECIFIED` and for a number the wire does not define. The
phase, the size and the provenance carry a value only when the group is
`available`; for any other group all three print `-`, because an
unavailable group is not a zero and its phase is not an observation either. The
phase names one of `expiry`, `reader-safety` and `reclamation`, and is printed
whether or not the request pinned an incarnation, because it describes the group
rather than the caller's context; an unstated or unknown phase prints `-`. The
size is optional on the wire, so an explicit `0` and an absent value are
different reports. The provenance uses the same base64 form as every other byte
field, so an empty provenance prints nothing after the `=`.

The tail of the line is `reals=<count>`, the runtime, the cleanup group and
`complete=<bool>`. `reals=<count>` is the number of real groups the page
returned: a wire count of the page, not an observation of their health, and a
retained page still counts the groups it carries.

The runtime part reports three of the seven fields `VsRuntime` carries; its
cleanup group is reported beside this part rather than inside it, and the
runtime's own `publication`, its WLC and its occupied front slots are not on this
line. That `publication` is not the page-level `observed_policy_publication` of
the object context: the two are different fields with different meanings.
`readiness=<count>` is the number of readiness groups the page reported, and `-`
when it reported none; it is a cardinality, not an observation of the groups
themselves. `front_slots=<n>` is a plain wire count with no presence, so the line
prints whatever number the wire carries, `0` included, and that zero cannot be
told apart from an unset field. `back_slots=<n>` is optional on the wire, so an
absent value prints `-`. All three print `-` together when the page carries no
runtime at all, and the retention rule blanks the whole group as well, because a
pinned page that reports pending cleanup describes retained work rather than a
live runtime.

`complete=<bool>` is the page's `PageEnd.complete`. It reports whether the
traversal ended, not whether cleanup finished: a retained page can be complete
while its cleanup is still pending.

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
