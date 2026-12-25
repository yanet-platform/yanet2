# Gateway readiness

The gateway exposes a single readiness scope describing whether its built-in
service runners have finished initial registration.

- gRPC FQN: `controlplane.ynfb.v1.ReadinessService`
- Service implementation: `common/go/readiness/service.go`.
- Scope logic: `gateway.go`.

## Migrating external probes

Upgrade the gateway, operators, CLI and external probes together. Both
`Ready` and the server-streaming `Watch` now require
`application/grpc+flatbuffers`. Build clients from the
[shared messages](../../common/readinessfb/v1/readiness.fbs) and the service
schema for the [gateway](../ynfb/v1/readiness.fbs),
[pipeline](../../operators/pipeline/operatorfb/v1/readiness.fbs) or
[route](../../operators/route/operatorfb/v1/readiness.fbs).

Update probe targets and access policies for both methods. Change the
gateway namespace from `controlplane.ynpb.v1` to `controlplane.ynfb.v1`
and operator namespaces from `operators.<name>.operatorpb.v1` to
`operators.<name>.operatorfb.v1`, keeping each registered instance name.
The default policy allows anonymous probes of
`/controlplane.ynfb.v1.ReadinessService/Ready`.

## Scopes

| Scope     | Meaning                                                             |
| --------- | ------------------------------------------------------------------ |
| `gateway` | All built-in service runners completed their initial registration. |

The scope starts at `STATE_UNKNOWN` and is latched to `STATE_READY` once every
in-process service runner signals `Ready()` (or immediately when there are
no runners). On shutdown `Drain` flips it to `STATE_NOT_READY` with reason
`SHUTTING_DOWN`, and `WithDrainLatch` makes any later `Set` a no-op.

## `observed_at` freshness

The gateway sets `observed_at` when it enters `STATE_READY`. There is no
periodic refresh while it stays ready. On shutdown the gateway updates
`observed_at` as it enters `STATE_NOT_READY` with reason `SHUTTING_DOWN`.

A staleness check against `observed_at` is therefore **not applicable** to this
scope: a healthy, long-running gateway reports an ever-growing `observed_at`
age while sitting happily in READY. Base gateway liveness on the `Ready` RPC
returning `STATE_READY`, not on `observed_at` freshness. If a freshness signal
is required, treat `observed_at` age as a lower bound only (the gateway was up
at least this long), never as a staleness failure.
