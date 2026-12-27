# Managing L3B v2

The v2 commands require an endpoint implementing the [FlatBuffers v2 service](../controlplane/l3bfb/v2/l3b_v2.fbs).
The built-in module currently registers only v1. Use a matching v2 endpoint for these examples.
Rebuild clients and servers from the same schema and restart interrupted reads from the first page.
The client accepts only version 2 snapshot bodies and never falls back to the previous protocol.

Create a Service group, a virtual service, and a module configuration.
Before creating each object, request a permit for its kind and name. Save `planned_incarnation` and pass only `permit` to `--permit`.

```sh
yanet-cli-l3b v2 prepare-create service dns
yanet-cli-l3b v2 service create --name dns --permit "$SERVICE_PERMIT"
yanet-cli-l3b v2 service get --name dns
yanet-cli-l3b v2 prepare-create virtual-service dns-udp
yanet-cli-l3b v2 vs create --name dns-udp --file vs.yaml --permit "$VS_PERMIT"
yanet-cli-l3b v2 vs status --name dns-udp
```

If the create response is lost, check the outcome using the saved identity. Use the same kind and name.

```sh
yanet-cli-l3b v2 prepare-create service dns --resolve-incarnation "$PLANNED_ID"
```

The command cancels the unused permit of that attempt. The `current_incarnation` field contains the current identity or `absent`. Only a match with `planned_incarnation` confirms your incarnation. After a lost response, repeat the check.

### Command output

By default, `get` and the operator read up to 4 MiB per object.
If you raise `l3b.policy.config_max_export_bytes`, set the same byte limit for clients.
Use `--config-max-export-bytes` for `get` and `config_max_export_bytes` for the operator.

`prepare-create` (including `--resolve-incarnation`), `vs status`, `module-config status`, and `service status` write data to stdout. Continuation hints go to stderr. With `--format json`, read the object fields directly without a `message` wrapper. Bytes use standard padded Base64; enum values are numbers.

```sh
yanet-cli-l3b v2 prepare-create service dns --format json | jq -r '.permit, .planned_incarnation'
yanet-cli-l3b v2 module-config status --name edge --format json | jq '.object.incarnation, .adoption, .end'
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
yanet-cli-l3b v2 prepare-create module-config edge
yanet-cli-l3b v2 module-config create --name edge --file module.yaml --permit "$MODULE_PERMIT"
yanet-cli-l3b v2 module-config status --name edge
```

To modify an object, use the latest token. If the service returns `Aborted`, read the object again. To admit a real, enable it with `vs set-real-state`. The service also requires all mandatory checks to succeed.
