# Pipeline operator readiness

The pipeline operator exposes one readiness scope per configured gateway,
covering the whole device list pushed to that gateway.

- gRPC FQN: `operators.pipeline.operatorpb.v1.ReadinessService`
- Service implementation: the operator framework (`common/go/operator`)
  serves the shared readiness contract under the operator's name.
- Scope logic: `operator.go` names a scope for each gateway target; the
  framework records every apply outcome in it.

## Scopes

| Scope                | Meaning                                                 |
| -------------------- | ------------------------------------------------------- |
| `pipeline:<gateway>` | Per-gateway apply outcome of the whole ordered devices. |

One scope per entry in `gateways`, named `pipeline:<gateway.name>`. Each scope
starts at `STATE_UNKNOWN`.

An apply walks the `devices` list in order — per device the pipelines it
references, then the device itself — and stops at the first failure. State is
driven by the apply outcome the framework records for the gateway's target:

- Every device applied: `STATE_READY`.
- Apply failed, scope previously READY or DEGRADED: `STATE_DEGRADED`, reason
  `APPLY_FAILED`.
- Apply failed, scope never applied: `STATE_NOT_READY`, reason `APPLY_FAILED`.

Because the walk stops at the first failing device, a scope reaches
`STATE_READY` only once the full device list has applied; a mid-list failure
leaves the devices before the failure applied and the scope not ready.

On shutdown `Drain` flips every scope to `STATE_NOT_READY` (`SHUTTING_DOWN`)
before the reconciler stops, while the service still answers. The tracker is
drain-latched, so an apply cut off by the shutdown leaves `SHUTTING_DOWN` in
place.

## `observed_at` freshness

`observed_at` advances on every reconcile apply attempt, regardless of
success, because the framework records every apply. Advancing `observed_at`
means the reconcile loop is alive — it does **not** mean the devices applied
correctly (read `state` for that).

Config parameters (under `reconcile:`):

- `reconcile.interval` (default 30s): steady-state refresh cadence on a
  successful apply. One apply attempt is made per interval.
- `reconcile.initial_backoff` (default 500ms): first backoff sleep after a
  failed apply; grows exponentially with each retry.
- `reconcile.max_backoff` (default 30s): cap on the exponential backoff during
  persistent failure. `observed_at` still advances on each failed retry.

Freshness checks must poll `Ready`, not `Watch`. `Watch` emits only on
state/reason changes, so a successful re-apply that leaves the state unchanged
never streams — a `Watch`-based checker would hold a stale `observed_at` while
the service stays fresh.

### Idle (no devices)

A config without `devices` (which `Validate` permits — only `gateways` is
required) has nothing to apply: no state is published, the reconciler idles
without ever applying or recording an outcome, and pipelines no device
references are never pushed. The `pipeline:<gateway>` scopes stay at
`STATE_UNKNOWN` and `observed_at` is never set (the field is omitted from the
response).

This is a healthy idle state, not a stalled loop. An external checker must not
treat the missing `observed_at` (or `STATE_UNKNOWN`) as staleness or failure
for a pipeline deployed without devices. Once at least one device is
configured, its apply drives `observed_at` as described above.

When devices are present, each scope publishes
`expected_observation_interval = reconcile.interval`. Consumers choose a small
multiplier and judge the scope stale when its age exceeds that product. Retry
backoff deliberately does not inflate the contract: a prolonged retry or slow
apply remains visible as freshness lag. With no devices the field is absent, so
staleness is not applicable.
