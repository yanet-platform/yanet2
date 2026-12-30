# unrdup

## Configuration

Save the complete configuration in `edge.yaml`. Replace the example ingress
with a configured device and the two example incarnations with the current
L3B module and virtual service IDs (64 hexadecimal digits each).

```yaml
source_v4: 10.0.0.1/32
services:
  - vip: 192.0.2.1
    module_incarnation: "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb"
    ingress: port0
    locals: [10.0.0.1]
    peers: [10.0.0.10]
    fanout_rate: 3
    fanout_burst: 2
    endpoints:
      - port: 443
        proto: tcp
        vs_incarnation: "cccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccccc"
```

Pass the configuration name separately. Omit the revision only when
creating a configuration. For replacement or deletion, use the revision
from `show` as `$revision`. Use `show --config-only` to save reusable YAML.

```sh
ync unrdup update --name edge edge.yaml
ync unrdup show --name edge
ync unrdup show --name edge --config-only > saved.yaml
ync unrdup update --name edge --expected-revision "$revision" saved.yaml
```

Use a single source address per family (`/32` or `/128`). If any peer
family lacks a source, the service sends no clones to any peer.
Use native IPv4 or IPv6 addresses,
not IPv4-mapped IPv6. Both `locals` and `peers` are required and may be
empty. Set a positive rate and burst. The burst must cover all distinct
nonlocal peers. One service owns each VIP and port pair. It can serve both
TCP and UDP on that port, each once. Ports range from 1 through 65535.
Sending `{}` clears the services and sources. Original ICMP errors then drop
as unserved and ICMP tunnels from former peers drop as untrusted. Neither
triggers fanout. A failed replacement leaves the previous configuration
in effect.

The generic operator takes the name from its entry. Use the FlatBuffers
[update request](controlplane/unrdupfb/v1/unrdup.fbs) with a top-level
`config` field, 32-byte arrays for incarnations, IP address strings and
`protocol: PROTOCOL_TCP` or `protocol: PROTOCOL_UDP`.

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
