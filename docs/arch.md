# YANET architecture overview

## Configuring the "L3" network function

```mermaid
sequenceDiagram
    autonumber

    participant BA as Balancer Agent
    participant GW as Gateway API
    participant FS as FunctionService
    participant ACL as CP:ACL
    participant BL as CP:Balancer
    participant SM as Shared Memory
    participant DP as Dataplane

    note over BA: desired state: VIP, pools, ACL policy

    par ACL update
      BA->>GW: CP:ACL.Update(ACL rules)
      GW->>ACL: update ACL config
      ACL->>SM: write ACL config
    and Balancer update
      BA->>GW: CP:Balancer.Update(VS/RS)
      GW->>BL: update balancer config
      BL->>SM: write balancer config
    end

    BA->>GW: FunctionService.Update(balancerNF: chains=[ACL->balancer])
    GW->>FS: update balancerNF function
    FS->>SM: apply functions (via temporary function agent)

    DP->>SM: request actual configurations
    SM-->>DP: configurations to apply
    DP->>DP: apply changes

    DP-->>SM: application statuses (modules/functions)
    GW->>SM: request statuses
    SM-->>GW: application statuses
    GW-->>BA: confirmation and status (success/errors)

    loop Monitoring
      DP-->>SM: statuses and counters
      GW->>SM: read statuses/counters
      SM-->>GW: monitoring data
      GW-->>BA: summary state of the network function
    end
```

The exported metric names, types and labels are listed in
[metrics.md](metrics.md).

## System layer pyramid

```text
                                                   +--------------------------+
                                                   | Cluster(?)               |
                  +------------+--------------+----+--------------------------+----+
                  | CLI        | Web UI       | Network function operators         |
             +----+------------+--------------+------------------[gRPC ]-----------+----+
             | Gateway - single entry point to modules' gRPC APIs, proxy                |
        +----+---------------------------------------------------[gRPC ]----------------+----+
        | CP - configuration, shmem fill, gRPC API                                           |
   +----+--------------------------------------------------------[SHMEM]---------------------+----+
   | Dataplane — modules, network functions, pipelines                                            |
   +----------------------------------------------------------------------------------------------+
```

**Invariants**:

- Lower layers continue to work if the upper ones fail (DP processes traffic with the last valid configuration).
- Upper layers only configure and augment the lower ones, but do not replace them.

## Control plane configuration

On Debian, `yanet2-controlplane@<name>` reads
`/etc/yanet2/controlplane.d/<name>.yaml`. Check the
[packaged example](../controlplane/etc/yanet2/controlplane.d/default.yaml)
before running `systemctl enable --now yanet2-controlplane@default`.
Only listed modules and devices start. Set `instance_id` explicitly
on each one and on the gateway, even for instance 0. Budget the instance's
`cp_memory` for all their `memory_requirements` plus allocator overhead.

To configure an external module with the generic operator, set
`configs[].descriptors` to the path of the module's `FileDescriptorSet`
produced by `protoc --descriptor_set_out`. Use `--include_imports` for
dependencies not linked into the operator. The operator reads the set at
startup and uses it in preference to built-in descriptors.

### Gateway access

To reload file policies in `gateway.auth` with `mode: enabled`, set
`refresh_interval` on each file identity provider and
`permissions_refresh_interval` for the permissions file. Each interval is
independent; zero or omitted means startup only. Replace files by atomic
rename. A valid empty policy clears that source; a failed reload leaves the
last policy in effect, possibly delaying revocation indefinitely. Changes
apply to new calls, not running streams. Group and user permissions update
separately, so moving a grant between them can briefly deny access.
With multiple providers, disable an account to block it: deleting it lets
a later provider match the same name.

When rotating a client CA, add the new CA to the gateways' X.509 trust
bundles and wait for every gateway to reload them before replacing client
certificates. Once clients reconnect with the new certificates, retire
the old CA and any revocation lists signed only by it together.

For a server CA change, add the new CA to client trust bundles first
(`ca_file` for Go operators, `ca` for the CLI). Restart the operators
before replacing the gateway certificate. See
[gateway TLS metrics](metrics.md#gateway-tls-metrics).
