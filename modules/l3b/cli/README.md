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

Use `--port` to distinguish reals sharing an IP. The CLI pins the observed real incarnation and VS token. Supply `--expected-token` to require an earlier version. `vs list --unready` scans all inventory pages for confirmed serving failures. Unknown readiness is reported as JSON null by `vs status`.

If the create response is lost, check the outcome using the planned identity from the error or the explicit permit. Use the same kind and name.

```sh
yanet-cli-l3b prepare-create service dns --resolve-incarnation "$PLANNED_ID"
```

The command cancels the unused permit of that attempt. The `current_incarnation` field contains the current identity or `absent`. Only a match with `planned_incarnation` confirms your incarnation. After a lost response, repeat the check.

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

Successful mutations still print a confirmation to stderr in human mode and an object with `message` in JSON mode. A `DataLoss` error in the confirmation means the change may have been applied. Check the state before writing again.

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

`state` lists live sessions by module, VIP, protocol, virtual port, real address and real port. Filters are positional and `any` matches all values. The session API exposes expiry but neither creation nor last-packet time, so `created` and `last_seen` are `n/s`.

The CLI reports L3B scheduler names. For [YANET1 migration](../../../docs/l3b-mvp-spec.md#L117), use `hash` with unit weights for `rr`, `hash` with configured weights for `wrr`, `wrr` for `purr`, and `wlc` for `wlc`.

The module is an L3B module configuration. The CLI resolves the VIP and real against its live bindings. A VS shared by several configurations changes for all of them. Use `any` for an absent port in writes; zero is a distinct port. Packet and byte totals use incoming VS traffic and forwarded real traffic. `version` is the VS `metadata` string for both service and real rows. Missing metadata and unavailable counters display `n/s`. `connections` counts live records across all pages of the L3B session table, by VS or by real incarnation. A scan is not an atomic snapshot. Exclude `connections` with `YANET_FORMAT_COLUMNS` in text mode to skip the scan.

Changes are pending in the publisher process until `real flush`. Restarting it loses pending changes. The last request for an endpoint wins. Flush publishes each VS separately in name order. On a conflict, earlier VS changes remain published; re-read and restage the conflicting VS before retrying. Native commands apply immediately.
