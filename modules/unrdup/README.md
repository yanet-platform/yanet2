# unrdup

## Configuration

Save the complete configuration in `edge.yaml`. Each service needs a VIP,
at least one peer and at least one endpoint. Set a source network for
each address family used by the peers.

```yaml
source_v4: 10.0.0.0/30
source_v6: "2001:db8:a::/96"
services:
  - vip: 192.0.2.1
    peers: [10.0.0.10, "2001:db8:b::11"]
    endpoints:
      - {port: 443, proto: tcp}
      - {port: 443, proto: udp}
```

Pass the configuration name separately. The YAML returned by `show`
can be fed back to `update`.

```sh
ync unrdup update --name edge edge.yaml
ync unrdup show --name edge
```

The control plane masks host bits in source networks and converts
IPv4-mapped VIPs and peers to IPv4. Peers must be unique within each
service. One service owns each VIP and port pair. It can serve both TCP
and UDP on that port, each once. Valid ports range from 1 through 65535.
Sending `{}` clears the services and sources. A failed replacement leaves
the previous configuration in effect.

The CLI reports endpoints in JSON as `{"port":443,"protocol":1}` for TCP
and `{"port":443,"protocol":2}` for UDP. The generic operator accepts the
[update request](controlplane/unrdupfb/v1/unrdup.fbs) with a top-level
`config` field, IP address strings and `protocol: PROTOCOL_TCP` or
`protocol: PROTOCOL_UDP`. It takes the name from the operator entry.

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
