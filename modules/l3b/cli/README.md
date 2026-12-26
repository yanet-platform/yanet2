# Managing L3B v2

The L3B operator creates Services from the published snapshot. Its Service ACL publisher applies the rules and checks worker adoption. The CLI has read-only access to Services.

Use the same shared-memory ABI everywhere. Before managing virtual services (VSs) or modules manually, disable inventory management in the operator.

## Create a virtual service

For the parent Service `dns`, check the Service reference, revision and worker adoption:

```sh
yanet-cli-l3b v2 service get --name dns
yanet-cli-l3b v2 service status --name dns
```

In `vs.yaml`, replace `PARENT_ID` with the Base64 incarnation from `service get`. Replace `ASSIGNMENT_ID` with the Base64 encoding of the 32-byte assignment used by your health publisher.

```yaml
parent: {name: dns, incarnation: PARENT_ID}
key: {vip: 192.0.2.53, protocol: udp, port: 53}
scheduler: wrr
source_base_ipv4: 198.51.100.1
max_session_slots: 131072
session_timeouts: {udp: 30000}
reals:
  members:
    - destination: 203.0.113.1
      initial_weight: 1
      assignment_id: ASSIGNMENT_ID
```

UDP sessions default to 60000 ms. Set `session_timeouts.udp` to `0` to disable live bindings.

Run `prepare-create` for each new VS or module. Save `planned_incarnation` for recovery. Pass only `permit` to `--permit`.

```sh
yanet-cli-l3b v2 prepare-create virtual-service dns-udp
yanet-cli-l3b v2 vs create --name dns-udp --file vs.yaml --permit "$VS_PERMIT"
yanet-cli-l3b v2 vs status --name dns-udp
```

The CLI command `vs set-real-state` only changes administrative permission. For traffic, the health publisher must also send an enabled operational update for the same assignment with a positive weight, current token, increasing sequence and a future deadline. Without that publisher this example stays out of rotation.

## Create a module

```sh
yanet-cli-l3b v2 vs list --parent dns --parent-incarnation "$PARENT_ID"
```

Check every page. Stop if the revision changes or any child is missing or unexpected. In `module.yaml`, use the same parent incarnation and the revision you checked.

```yaml
services:
  members:
    - service: {name: dns, incarnation: PARENT_ID}
      membership_revision: REVISION
```

```sh
yanet-cli-l3b v2 prepare-create module-config edge
yanet-cli-l3b v2 module-config create --name edge --file module.yaml --permit "$MODULE_PERMIT"
yanet-cli-l3b v2 module-config status --name edge
yanet-cli-l3b v2 module-config get --name edge
```

## Change membership

Use the latest token. On `Aborted`, read the object again. Verify changes with `module-config get`.

- **On creation or when the confirmed list is empty**, the module confirms all active children of the listed Services except those with excluded VIPs.
- **With a nonempty confirmed list**, `module-config update` can only keep or remove children. A new `membership_revision` alone does not add children.
- **To expand a nonempty list or readmit an excluded VIP**, use the operator or call `UpdateModuleConfig` with `expected_token`, `expected_publication` and `admit_before_ms` (deadline in `CLOCK_BOOTTIME` milliseconds). The CLI cannot set the last two fields.
- **To remove a child**, run `vs retire --name dns-udp --expected-token "$VS_TOKEN"`. Confirm the new revision in every affected module. Wait for worker adoption before `vs delete`.

To clear a collection, use `reals: {}` or `services: {members: []}`. Both forms work for either list. The wrapper is required; omitted or null wrappers, bare lists, `empty` and nested `members.items` are invalid. Before upgrading, regenerate FlatBuffers clients and migrate CLI YAML. Operator inventory still uses sequences for services, reals and binding order.

## Recover a lost create response

Use the original kind, name and saved `planned_incarnation`:

```sh
yanet-cli-l3b v2 prepare-create virtual-service dns-udp --resolve-incarnation "$PLANNED_ID"
```

This cancels any unused permit for that attempt. Only a matching `current_incarnation` confirms your creation. A missing object appears as `absent` (`null` in JSON). JSON also includes `resolved_incarnation`. If the reply is lost, repeat the check.

## Output and limits

`prepare-create` (including `--resolve-incarnation`) and the three `status` commands write data to stdout and hints to stderr. Their JSON has no `message` wrapper. Bytes use standard padded Base64; enums are numbers.

```sh
yanet-cli-l3b v2 prepare-create virtual-service dns-udp --format json | jq -r '.permit, .planned_incarnation'
yanet-cli-l3b v2 module-config status --name edge --format json | jq '.object.incarnation, .adoption, .end'
```

Successful writes print confirmation to stderr or return JSON with `message`. On `DataLoss`, check the state before retrying: the write may have succeeded.

For a deleted VS incarnation, `vs_state` contains only `cleanup`. Live state requires a token, publication identity and current table size. If cleanup is unavailable or not applicable, only `cleanup.availability` appears. Missing data does not mean zero.

`get` and the operator read up to 4 MiB per object by default. If you raise `l3b.policy.config_max_export_bytes`, match it with CLI `--config-max-export-bytes` and operator `config_max_export_bytes`.
