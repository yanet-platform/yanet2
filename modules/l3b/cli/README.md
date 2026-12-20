# Managing L3B

Run both services on the same shared-memory version. Then create a Service group, a virtual service, and a module configuration.
The CLI obtains a single-use permit automatically. To record the planned identity before sending a create request, run `prepare-create` explicitly and supply `--permit`.

```sh
yanet-cli l3b service create dns
yanet-cli l3b service get dns
yanet-cli l3b vs create dns-udp --file vs.yaml
yanet-cli l3b vs list
yanet-cli l3b vs list --unready
yanet-cli l3b vs status dns-udp
yanet-cli l3b real list dns-udp
yanet-cli l3b real enable dns-udp 203.0.113.1
yanet-cli l3b real set-weight dns-udp 203.0.113.1 10
yanet-cli l3b real disable dns-udp 203.0.113.1
```

Use `--port 0` for an explicit zero and `--no-port` for an absent port. An IP alone must identify a single real. The CLI pins the observed real incarnation and VS token. Supply `--expected-token` to require an earlier version. `vs list --unready` scans all inventory pages for confirmed serving failures. Unknown readiness is reported as JSON null by `vs status`.

Start with `vs status` to see readiness, failed checks and traffic counters. Counts of real servers and workers refer to the current page. In `real list`, **Admin** is the configured switch; **Effective** tells you whether the real can receive new connections. A dash means no value was reported. `vs list-sessions` shows remaining lifetime in milliseconds at the time of the page's clock reading.

Use `-v` for full identities in inventory lists, session timestamps, status tokens and diagnostic details. Use `--format json` for scripts.

If the create response is lost, check the outcome using the planned identity from the error or the explicit permit. Use the same kind and name.

```sh
yanet-cli-l3b prepare-create service dns --resolve-incarnation "$PLANNED_ID"
```

The command cancels the unused permit of that attempt. The `current_incarnation` field contains the current identity or `absent`. Only a match with `planned_incarnation` confirms your incarnation. After a lost response, repeat the check.

### Scripting

List unready names (empty inventory prints nothing), then disable a real only if the VS still has the version you read:

```bash
set -eo pipefail
yanet-cli-l3b vs list --unready --format json | python3 -c 'import json, sys; [print(json.loads(line)["name"]) for line in sys.stdin]'
status=$(yanet-cli-l3b vs status --format json -- "$VS")
token=$(python3 -c 'import json, sys; print(json.load(sys.stdin)["accepted_token"])' <<<"$status")
yanet-cli-l3b real disable --port "$PORT" --expected-token "$token" --format json -- "$VS" "$IP"
```

A successful create or update returns `incarnation` and `token`. A failed request writes JSON to stderr. Stop on `error.code` of `NotFound` or `Aborted` and reread before deciding whether to retry. For automatic creates, use `error.planned_incarnation` to resolve an uncertain outcome.

### Command output

By default, `get` and the operator read up to 4 MiB per object.
If you raise `l3b.policy.config_max_export_bytes`, set the same byte limit for clients.
Use `--config-max-export-bytes` for `get` and `config_max_export_bytes` for the operator.

`prepare-create` (including `--resolve-incarnation`), `vs status`, `module-config status`, and `service status` write data to stdout. Continuation hints go to stderr. With `--format json`, read the object fields directly without a `message` wrapper. Bytes use standard padded Base64; enum values are numbers.

```sh
yanet-cli-l3b prepare-create service dns --format json | jq -r '.permit, .planned_incarnation'
yanet-cli-l3b module-config status edge --format json | jq '.object.incarnation, .adoption, .end'
```

When resolving a create attempt, the JSON contains `resolved_incarnation` and `current_incarnation` (`null` if the object does not exist).
When cleaning up a deleted incarnation, `vs_state` contains only `cleanup`.
For a live incarnation, the CLI shows the state when a token, a publication identity, and a current table size are present.
If cleanup information is unavailable or not applicable, `cleanup` keeps only `availability`. A missing observation does not mean zero.

In human mode, mutations print a confirmation to stderr. In JSON mode, creates and updates (including real changes) return `incarnation` and `token`; deletes return `message`. A `DataLoss` error in the confirmation means the change may have been applied. Check the state before writing again.

In `vs.yaml`, use the group incarnation from the `service get` response. Replace `PARENT_ID` with that Base64-encoded identity.

```yaml
parent: {name: dns, incarnation: PARENT_ID}
key: {vip: 192.0.2.53, protocol: udp, port: 53}
scheduler: wrr
source_base_ipv4: 198.51.100.1
max_session_slots: 131072
session_timeouts: {udp: 30000}
reals:
  - destination: 203.0.113.1
    initial_weight: 1
```

`session_timeouts` sets lifetimes in milliseconds. For UDP, the service uses 60000 ms when the value is omitted. An explicit zero disables keeping a live binding.

In the module configuration file, list `bindings`. For each member, set the virtual service name and incarnation.

```sh
yanet-cli-l3b module-config create edge --file module.yaml
yanet-cli-l3b module-config status edge
```

To modify an object, use the latest token. If the service returns `Aborted`, read the object again. To admit a real, use `real enable` or batch changes with `real apply-state`. The service also requires all mandatory checks to succeed.

### YANET1 scripts

```sh
yanet-cli balancer
yanet-cli balancer announce
yanet-cli balancer state any
yanet-cli balancer state balancer0 10.0.0.3 tcp 80 2000::1 80
yanet-cli balancer service any
YANET_FORMAT=json YANET_FORMAT_KEYS=module,real_ip yanet-cli balancer real any
yanet-cli balancer real enable balancer0 10.0.0.3 tcp 80 2000::1 80 9
yanet-cli balancer real flush
YANET_FORMAT_COLUMNS=real_ip,enabled,weight yanet-cli balancer real balancer0
```

With no subcommand, `balancer` reports the number of VS bindings, administratively enabled and total reals, and live sessions per module. L3B pipelines select the next step, so `next_module` is `n/s`. `announce` lists each /32 or /128 once per module when at least one real on that VIP is administratively enabled, regardless of health. It does not report BGP advertisements.

`service` and `real` count successfully forwarded packets and their bytes after encapsulation. Dropped packets are excluded.

`state` lists live sessions by module, VIP, protocol, virtual port, real address and real port. Filters are positional and `any` matches all values. The session API exposes expiry but neither creation nor last-packet time, so `created` and `last_seen` are `n/s`.

The CLI reports L3B scheduler names. For [YANET1 migration](../../../docs/l3b-mvp-spec.md#L117), use `hash` with unit weights for `rr`, `hash` with configured weights for `wrr`, `wrr` for `purr`, and `wlc` for `wlc`.

`YANET_FORMAT_KEYS` supports up to 128 grouping levels, including repeated or unknown keys.

After `real`, the words `flush`, `enable` and `disable` are commands. In particular, `real flush` publishes pending changes. To inspect a module named `flush`, `enable`, `disable` or `any`, use the native module-config commands.

The balancer CLI reads at most 4 MiB per module or VS export, even when the server allows more. A larger export stops the lookup, including wildcard queries. The CLI resolves the VIP and real against its live bindings. A VS shared by several configurations changes for all of them. Use `any` for an absent port in writes; zero is a distinct port. `version` is the VS `metadata` string for both service and real rows. Missing metadata and unavailable counters display `n/s`. `connections` counts live records across all pages of the L3B session table, by VS or by real incarnation. A scan is not an atomic snapshot. Exclude `connections` with `YANET_FORMAT_COLUMNS` in text mode to skip the scan.

All callers share one queue in the publisher process. Any caller can replace a pending change or publish the queue with `real flush`. The total encoded size of pending requests is limited by `config_max_export_bytes`. Restarting it loses pending changes. The last request for an endpoint wins. A state change without a weight clears the legacy override and restores the last native weight (initially `initial_weight`, default 1). Flush publishes each VS separately in name order. On a conflict, earlier VS changes remain published and later ones stay queued; re-read and restage the conflicting VS before retrying. Native commands apply immediately.
