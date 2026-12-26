# YANET

> **Note:** This project is currently in active development.

YANET is a high-performance modular software router built on DPDK (Data Plane Development Kit) that provides exceptional packet processing capabilities. It's designed to be a versatile network solution that functions as a router, decapsulator, firewall, L3 load balancer, and NAT device, all in one platform.

## 🌐 Key Features

### 🚀 High Performance

- DPDK-accelerated packet processing bypasses the kernel networking stack for maximum throughput.
- Achieves near-hardware performance with the flexibility of software.
- NUMA-aware resource management for optimal multi-socket performance.
- Optimized memory management with huge pages support.

### 🧩 Modular Architecture

- Module system allows enabling only required networking functions.
- Clean separation between control plane and data plane components.
- Flexible pipeline configuration for customized packet processing flows.
- Add or remove functionality without affecting the entire system.

### 🛡️ Safe Initialization Process

- Controlled system initialization with failsafe mechanisms.
- BGP route announcement control based on system health.

## 🏗️ Architecture

The [architecture overview](docs/arch.md) follows a route update from the gateway to the workers and a packet from RX to TX.

### Data Plane (C & DPDK)

- Implements fast-path packet processing.
- Uses DPDK for direct hardware access and kernel bypass.
- Applies routing decisions, filtering, and packet transformations.
- Achieves high packet throughput with minimal latency.

### Control Plane (Go)

- Exposes management API.
- Handles configuration and management functions.
- Manages routing tables and policy.
- ACL compilation (TDB).

## 🛠️ Technologies

YANET employs a multi-language approach to leverage the strengths of different programming languages:

- **C** - Data plane and performance-critical components.
- **Go** - Control plane and orchestration components.
- **Rust** - CLI tools.
- **DPDK** - Kernel-bypass networking for high-performance packet processing.
- **gRPC** - Communication framework for inter-component messaging.
- **FlatBuffers** - [Gateway registry](docs/arch.md#upgrading-the-gateway-registry), [authentication](docs/arch.md#upgrading-authentication-clients), [logging](docs/arch.md#upgrading-logging-clients), [functions](docs/arch.md#upgrading-function-clients), [pipelines](docs/arch.md#upgrading-pipeline-clients), [ACL](modules/acl/README.md#upgrading-the-acl-service), [metrics](docs/metrics.md) and [readiness](controlplane/gateway/readiness.md).
- **Protocol Buffers** - The remaining services. Protobuf API compatibility policy: see [docs/proto-compatibility.md](docs/proto-compatibility.md).
- **Meson** - Build system for core components.

## 🔧 Building & Requirements

### System Requirements

- Linux-based operating system (Ubuntu 22.04+ or equivalent recommended).
- Hardware supporting DPDK (Mellanox NICs recommended).
- At least 64GB RAM recommended for production.

### Dependencies

- Go 1.27.1+.
- Rust 1.100+.
- Protobuf compiler 3.0+.
- [FlatBuffers compiler (`flatc`) 26.12.11](https://github.com/google/flatbuffers/releases/tag/v26.12.11) for Go, Rust and web builds.
- Meson 1.3+ (on Ubuntu 22.04, `pip install meson==1.3.2`).
- Ninja build system.
- CMake 3.5+.
- GCC/Clang.
- For `make test-asan`: clang with its sanitizer runtime, as `clang` or named by `ASAN_CC` and `ASAN_CXX` (the CI image takes it from apt.llvm.org).

### Build Instructions

1. Clone the repository:
   ```bash
   git clone https://github.com/yanet-platform/yanet2.git
   cd yanet2
   git submodule update --init
   ```

2. Configure and build with Meson:
   ```bash
   meson setup build
   meson compile -C build
   ```

3. Build CLI tools:
   ```bash
   cargo build --release
   ```

4. Install:
   ```bash
   meson install -C build
   ```

Go code in this repository uses no cgo. The Go tests that run the dataplane
start the dataplane test helper, a C program meson builds, and the pdump tests
load the filter compiler meson builds beside it. After changing C code or
project headers, run `make go-test-prepare` (equivalent to
`meson compile -C build go-test-prepare`) before direct Go commands:

```bash
make go-test-prepare
go test -count=1 ./modules/route/...
```

The root `make test`, `make test-asan` and `make bench` targets prepare these
dependencies automatically and reuse the Go build cache.

The shared FlatBuffers definitions in `common/commonfb/v1` include network
types and target identifiers. Meson generates the Go package and binary schema
from `all.fbs`. Cargo generates the Rust types in its build directory.

Run `make flatbuffers-go` to generate Go types, verifiers and grpc-go bindings
without configuring Meson. The test service in
`common/go/xflatbuffers/testdata/messages` exercises all RPC directions.
Run `CGO_ENABLED=0 go test ./common/go/xflatbuffers ./common/go/xgrpc` to check it.

Run `make test-flatbuffers` to exercise the generated Rust client against
grpc-go on loopback. The test alternates FlatBuffers and protobuf calls on
one channel and covers all four RPC shapes with and without compression.

Generate the RPC root tables and bindings in the same Go package. Keep
`rpc_service` in the schema and pass `--bfbs-builtins` to `flatc` so the
binary schema in `build/common/` includes streaming directions. `tools/fbgen`
reads that schema to generate the client, server registration and message
checks. The reflection schema comes from the pinned Go module cache.

Use `xgrpc.TakeFlatBuffer[Request](builder)` to send a request. The snapshot
takes ownership of the builder's finished bytes without copying, so any slices
previously obtained from the builder must be treated as read-only. The builder
is ready for reuse and will allocate a new backing buffer. The same applies to
responses. Locally built messages are not verified. On receipt, every message
is structurally verified exactly once, including messages received in streams.
Each receiver owns a verified copy of the message.
Treat the generated accessors and the slices they return as read-only.
Each generated call selects `application/grpc+flatbuffers` independently.

Custom Meson modules must append their existing protobuf targets to
`go_proto_targets` when declaring them. `build_by_default: true` alone does not
add a generator to the Go test preparation closure.

### Testing

```bash
meson test -C build
```

### Running in a Virtual Environment

For repeatable local experiments, use the reusable QEMU lab:

```bash
make -C tests/functional prepare-vm
just lab doctor
just lab up
just lab scenario run forward-route
just lab down
```

Run `make all` in a Linux build environment before `just lab doctor`; the Linux
guest requires x86_64 ELF dataplane, control-plane, operator, and CLI artifacts.
Prepare the functional-test image with `make -C tests/functional prepare-vm`.
On macOS, native Mach-O outputs are not usable lab artifacts. The doctor
command also checks the QEMU image and all artifacts required by the lab
baseline.
Running `just lab` without a subcommand only prints help.

See the [YANET2 Lab guide](docs/lab.md) for manifests, packet probes,
troubleshooting, and the built-in forward/route, decap, and NAT64 scenarios.

## 📄 License

YANET2 is licensed under the Apache License, Version 2.0.

## 🔗 Additional Resources

- [Documentation](docs/)
- [Upgrading an installation](docs/releasing.md#upgrading-an-installation)
- [Contributing Guidelines](CONTRIBUTING.md)
