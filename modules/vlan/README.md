# VLAN module

Use one output pipeline for several plain devices. Place the VLAN module
before forwarding to the parent port so it sees the logical device name.
Publish the following file with `ync vlan update -n egress vlan.yaml`.

```yaml
devices:
  - device: blue
    tci: 100
  - device: green
    tci: 200
  - device: native
    tci: 0
```

Each device name must be unique. A nonzero TCI inserts or replaces the
outer tag, including priority and drop eligibility. Zero removes one outer
tag and leaves untagged frames unchanged. Later modules see the resulting
VLAN identifier.

With a nonempty device list, unmatched devices pass through unchanged.
Add a top-level `tci` to set their default action. For example, `tci: 0`
strips the outer tag on unmatched devices. Without device entries the
top-level action applies to every device and defaults to stripping for
compatibility with older clients.

The generic operator accepts the same file through its built-in schema.
Include this entry in the operator instance and reference the configuration
in the shared function.

```yaml
configs:
  - name: egress
    method: modules.vlan.controlplane.vlanfb.v1.VlanService/UpdateConfig
    file: /etc/yanet2/vlan.d/vlan.yaml
```

## Upgrade

The shared-memory layout has changed. Rebuild and restart the dataplane
and control plane together with fresh shared memory. Upgrade the CLI and
generic operator before publishing device mappings. Existing scalar
configurations need no changes.
