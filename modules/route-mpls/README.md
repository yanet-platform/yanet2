# Route-MPLS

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
