# Route-MPLS

`yanet-cli-route-mpls create --name <name> <file>` calls `CreateConfig`
to replace the entire rule set. Start from the YAML of an unfiltered
`show`: reapplying `show -4` or `show -6` removes the other family's rules.

For operator-managed tables, enable `route-mpls` on every gateway and set
both `mpls.source_v4` and `mpls.source_v6` in the
[route operator config](../../operators/route/etc/yanet2/yanet-route-operator-default.yaml).
Without `mpls.weight_community`, each tunnel has weight 1.

Check `mpls:<gateway>` after feeding VPN routes: the scope can be ready
before the first publication. An empty table blocks publication of the
entire MPLS snapshot, leaving the last published rules in place.

## Control plane

The control plane builds route-mpls configurations in shared memory without
cgo. `controlplane/routemplsshm` compiles a ruleset into what the dataplane
reads (`dataplane/config.h`): the module header, one target per rule with its
weighted nexthop selection map and its nexthops, each nexthop's counter in the
`routes` registry, and the IPv4 and IPv6 destination classifiers. The service
orders the rules longest prefix first and appends a default rule per family,
so the first rule covering a destination is its longest match. The service
attaches its agent natively, publishes and deletes configurations through the
native control plane and frees a replaced one once no generation holds it.

A refused update reports its status; the first two refusals come before
anything is allocated:

| Request | Status |
| --- | --- |
| No rules, a rule without nexthops, a tunnel whose ends differ in family, or a rule's weights over one selection map's slots | InvalidArgument |
| A module or counter name its field cannot hold whole | InvalidArgument |
| Agent memory exhausted | ResourceExhausted |
