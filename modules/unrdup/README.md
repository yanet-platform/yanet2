# unrdup

## Control plane

The control plane builds unrdup configurations in shared memory without cgo.
`controlplane/unrdupshm` turns the sources and services into what the
dataplane reads (`dataplane/config.h`): the module header and its counters,
the outer tunnel source of each family, the services with their peers, and
per family the endpoints and the classifier that finds the endpoint an ICMP
error quotes by VIP and port. Endpoints of one VIP and port share one
classifier rule carrying both transports; an endpoint of another transport
is skipped, and a family without endpoints gets no classifier. The service
attaches its agent natively, publishes and deletes configurations through
the native control plane and frees a replaced one once no generation holds
it.

A refused update reports its status; the first two refusals come before
anything is allocated:

| Request | Status |
| --- | --- |
| A VIP or a peer that is no IPv4 or IPv6 address | InvalidArgument |
| A module name its field cannot hold whole | InvalidArgument |
| Agent memory exhausted | ResourceExhausted |
