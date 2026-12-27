# BIRD Adapter

Adapter for importing routes from BIRD into YANET.

## Architecture

```
BIRD daemon → Unix Socket → bird-adapter server → gRPC → route service → RIB → FIB
                                ↑
                          bird-adapter client (configuration)
```

## Components

### Server ([`server.go`](server.go:1))
gRPC server managing BIRD route imports:
- Listens on `listen_addr` for configuration requests
- Connects to `route_operator_endpoint` (route service) to send route updates
- Manages multiple imports simultaneously

**Note:** `route_operator_endpoint` is the endpoint serving the route operator's RouteService. The adapter can connect to the route operator directly or through the gateway, which proxies by service name. The adapter sends every BIRD route on FeedRIB, VPN routes with their route distinguisher, and the route operator puts those in its MPLS RIB. It publishes the MPLS tables to route-mpls itself, with the tunnel sources of its `mpls` config, so the adapter no longer needs any route-mpls access or MPLS source addresses.

### Client ([`client.go`](client.go:1))
CLI for configuring the server:
- Sends import configuration to the server
- Specifies paths to BIRD Unix sockets

### Adapter Service ([`service.go`](../../service.go:1))
Import logic:
- Reads routes from BIRD via [`bird.Export`](../../internal/bird/export.go:1)
- Streams FlatBuffers batches to the route operator via [`FeedRIB`](../../../route/operatorfb/v1/route.fbs)
- Automatically reconnects on errors
- Manages sessions for stale route cleanup

Upgrade the adapter and route operator together. The
[`FeedRIB` batch layout](../../../../docs/arch.md#upgrading-route-rib-clients)
requires matching schemas at both ends of the stream. The adapter splits
dumps between routes at 2 MiB before compression. A single larger route
travels alone. The adapter sends one flush after the last batch of each dump.

## Usage - Quick Start

### Start Server

```bash
yanet-bird-adapter server -c config.yaml
```

**config.yaml:**
```yaml
logging:
  level: info
listen_addr: "localhost:50051"
route_operator_endpoint: "[::1]:8080"
bird:
  name: route0
  sockets:
    - /var/run/bird/yanet-master4.sock
    - /var/run/bird/yanet-master6.sock
```

The `bird` block is applied automatically at startup when present. Older
configuration files may omit the block — the server then starts bare and
expects the client subcommand to configure it later. Set `name: ""` to
disable a present block — a bare `name:` (YAML null) does not, since it leaves
the shipped default in place. There is no separate bootstrap step.

Set `debug.endpoint` to serve the Go runtime profiles under `/debug/pprof/`,
off by default. It takes `host:port` or an absolute unix socket path, which is
created owner-only and replaces a stale socket. The server has no
authentication and its profiles expose the process internals, so keep it on a
socket or a loopback address:

```bash
curl --unix-socket /run/yanet-bird-adapter-debug.sock \
  http://localhost/debug/pprof/heap > heap.pb.gz
go tool pprof heap.pb.gz
```

### Reconfigure at Runtime

The `client` subcommand reconfigures an already-running server, for example
to switch to a different set of BIRD sockets without a restart:

```bash
yanet-bird-adapter client \
  --server-config config.yaml \
  --config route0 \
  --sockets /var/run/bird/bird.sock,/var/run/bird/bird6.sock
```

**Parameters:**
- `--server-config` — path to server config (to get `listen_addr`)
- `--config` — route configuration name
- `--sockets` — comma-separated list of BIRD Unix socket paths

## BIRD Protocol

Parses BIRD binary export format:
- Prefixes: IPv4/IPv6/VPN4/VPN6
- Operations: insert/remove
- BGP attributes: AS_PATH, NEXT_HOP, MED, LOCAL_PREF, Large Communities

## Route Management

After import, use [`route` CLI](../../../../modules/route/cli/src/main.rs:1):

```bash
# Show imported routes
route show -c route0

# Lookup route
route lookup 10.0.0.1 -c route0

# Sync RIB → FIB
route flush -c route0
```

## Fault Tolerance

- **Automatic reconnection** on connection loss to BIRD or route service,
  also while BIRD sends nothing: a new stream gets the whole BIRD table again
- **Exponential backoff** for retry attempts, at most 30 s between them
- **Heartbeats** after 5 s without a message on the stream: gRPC sets the
  TCP user timeout to the 20 s keepalive timeout, so a half-open connection
  to the route service endpoint is dropped about 20 s after a heartbeat goes
  unacknowledged, and the import reconnects and replays; keepalive pings
  every 5.5 minutes are only the fallback. Both cover only the hop to that
  endpoint and are no recovery guarantee.
- **Session management** for stale route cleanup on restart
- **Graceful shutdown** on termination signal
