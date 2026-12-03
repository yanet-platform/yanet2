# Route

## Control plane

The control plane builds route configurations in shared memory without cgo.
A configuration is two entities published under one name
(`dataplane/config.h`, `dataplane/fib.h`): a module that holds the device
table, links the route table object of its own name and counts what it
forwards and drops, and the table object, IPv4 and IPv6 prefix trees over
route lists over nexthops, each nexthop counted in the object's link counter
registry. `controlplane/routeshm` builds, frees and reads both.

Every `UpdateFIB` builds a fresh table and publishes it alone, the module
following it by name. A table naming a device the published module lacks
publishes a grown module too: a first table before its module, a grown
module before its new table. The service attaches its agent natively, frees
a replaced entity once no generation holds it, and after a restart serves
and updates what the earlier process published.

A refused update reports its status:

| Request | Status |
| --- | --- |
| A range that does not parse, mixes families or ends before it starts, or a nexthop without a device | InvalidArgument |
| A counter name while nexthop counters are disabled, two counter names for one nexthop, or one its counter cannot hold whole | InvalidArgument |
| More than 1,024 distinct nexthops | InvalidArgument |
| Agent memory exhausted | ResourceExhausted |
| A publication the dataplane refuses in its current state | FailedPrecondition |
