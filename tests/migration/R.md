# Requirements for yanet1 → yanet2 Test Migration

## 1. Purpose and Scope

This document defines high‑level requirements for the automated migration of functional tests
from **yanet1** (C++/YAML/PCAP) to **yanet2** (Go/CLI/QEMU).

It covers:
- The **converter** (`yanet2/tests/migration/converter/`)
- Test execution infrastructure (`tests/functional/`)
- Documentation and maintenance requirements

The converter is a migration aid with Scapy-based codegen and PCAP-based analysis. Generated code is not acceptance evidence until it compiles and runs in the declared YANET2 test lane.

**Current Status**: YAML/PCAP parsing, packet generation, and several route, NAT64, and decap paths are exercised. Balancer2 conversion is not executable: the generated configuration and real-server commands target a legacy CLI shape, and the functional framework does not copy the otherwise built and packaged `yanet-cli-balancer2` into the guest. No generated Balancer2 regression currently qualifies as compiled or run evidence.

## 2. Functional Requirements

### FR‑1: Parsing yanet1 Inputs

- **FR‑1.1 YAML parsing**
  - Parse `autotest.yaml` without errors.
  - Support all step types used in yanet1 route/NAT64/balancer/decap/ACL tests:
    `ipv4Update`, `ipv6Update`, `sendPackets`, `cli`, `sleep`, `checkCounters`,
    `reload`, `values`, `clearFWState`, etc.
  - Correctly handle nested structures, arrays and special characters.
  - **Status**: YAML parsing is implemented, but executable step conversion is
    partial. Dispatch currently handles `ipv4Update`, `ipv6Update`,
    `ipv4LabelledUpdate`, `ipv4Remove`, `ipv4LabelledRemove`, `sendPackets`,
    `checkCounters`, `cli`, `cli_check`, and `sleep`. Other step types, including
    `reload`, `values`, and `clearFWState`, currently emit no executable step and
    must remain disabled or receive an explicit replacement disposition.

- **FR‑1.2 PCAP parsing**
  - Read PCAP headers and extract all packets.
  - Parse Ethernet, VLAN, IPv4/IPv6, TCP/UDP/ICMP, MPLS, GRE and common yanet1
    packet patterns.
  - Treat empty PCAPs as “drop” expectations.
  - **Status**: Implemented (`pcap_utils.go`, `pcap_equivalence_test.go`).

- **FR‑1.3 Controlplane config parsing**
  - Parse `controlplane.conf` JSON.
  - Extract module configs for `nat64`, `balancer`, `acl`, `route`, `forward`, `decap`.
  - Track dependencies between modules for correct pipeline wiring.
  - **Status**: Partial. Generic modules are parsed, while typed inventory and
    command translation currently cover NAT64 and balancer; the remaining module
    paths depend on template detection or manual adaptation.

### FR‑2: Converting Configuration and Commands

- **FR‑2.1 Routing commands**
  - Convert yanet1 `ipv4Update`/`ipv6Update` and related route operations into
    yanet2 CLI commands (`yanet-cli-route …`).
  - Support IPv4/IPv6 routes, default routes and labelled routes where used.
  - **Status**: Implemented for current route tests; new patterns may still need
    incremental support.

- **FR‑2.2 NAT64 configuration**
  - Convert NAT64 translations from controlplane config into:
    - `nat64 prefix add`
    - `nat64 mapping add` with correct `--prefix-index`.
  - Generate pipeline configuration with NAT64 in the correct position.
  - **Status**: Implemented (`converter_templates.go`, NAT64 templates).

- **FR‑2.3 Balancer configuration**
  - Convert balancer services and reals from config into CLI commands.
  - Generate pipeline configuration with balancer in the correct position.
  - Preserve virtual-service, real, scheduler, flag, source-network, and session intent only when it is consistent with the Balancer2 SPEC and closed OQs.
  - **Status**: Code generation exists, but the emitted `service add` and `real --cfg` commands do not match the current `yanet-cli-balancer2 update` and `reals` surface. Balancer2 scenarios remain disabled until translation, staging, compilation, and QEMU execution pass.

- **FR‑2.4 ACL configuration**
  - Convert ACL/firewall rules to `yanet-cli-acl …` commands.
  - Support basic permit/deny patterns used in yanet1 tests.
  - **Status**: Partially implemented; complex ACL use‑cases may still require
    manual work.

- **FR‑2.5 Pipeline configuration**
  - Automatically determine required modules from config and steps.
  - Generate `yanet-cli-pipeline update` commands with correct order:
    `nat64 > balancer > decap > acl > route` as needed.
  - **Status**: Implemented for supported test types.

### FR‑3: Go Code Generation

- **FR‑3.1 Packet builders**
  - Generate Go helpers that build packets from PCAP or Scapy IR using
    `converter/lib` packet‑builder API.
  - Support Ethernet, Dot1Q, IPv4/IPv6, TCP/UDP/ICMP, GRE, MPLS, ARP, ESP and
    Raw payloads, including:
    - Port ranges
    - Parameter arrays
    - IPv4/IPv6 fragmentation
    - CIDR expansion helpers
    - String multiplication for payloads
  - **Status**: Implemented and validated by `scapy_codegen_v2_*` and
    `packet_builder_*` tests.

- **FR‑3.2 Test functions**
  - Generate `TestXXX(t *testing.T)` functions in package `functional` by default.
  - Use `framework.F.Run` with unique subtest names per step.
  - Structure each test as `Configure → Send → Validate`.
  - Use `require`/`assert` consistently.
  - **Status**: Implemented in `converter_templates.go`.

- **FR‑3.3 Result validation**
  - For non‑drop tests, compare received packets with expect PCAP semantics,
    not raw bytes only.
  - For drop tests, ensure no packet is received and timeouts are treated as
    success.
  - Provide detailed diffs (per layer) when packets differ.
  - **Status**: Implemented via generated tests (`cmp.Diff`) and
    `validation.go` for internal equivalence tests.

### FR‑4: Address Adaptation

- **FR‑4.1 MAC addresses**
  - Normalise all packets to use functional‑framework MAC addresses:
    - Source MAC (client): `framework.SrcMAC` (`52:54:00:6b:ff:a1`)
    - Destination MAC (yanet): `framework.DstMAC` (`52:54:00:6b:ff:a5`)
  - Swap MACs for expect packets.
  - **Status**: Implemented (`scapy_codegen_v2.go`, `packet_builder.go`).

- **FR‑4.2 IPv4 addresses**
  - Map yanet1 test IPv4s onto yanet2 infra using `AdaptIPAddress`:
    - Gateway → `framework.VMIPv4Gateway` (203.0.113.1)
    - Host → `framework.VMIPv4Host` (203.0.113.14)
  - Preserve logical relationships from the original test.
  - **Status**: Implemented (`address_mapping.go`).

- **FR‑4.3 IPv6 addresses**
  - Map yanet1 IPv6 addresses to:
    - Gateway → `framework.VMIPv6Gateway` (fe80::1)
    - Host → `framework.VMIPv6Host` (fe80::5054:ff:fe6b:ffa5)
  - Support both explicit fe80:: addresses and legacy `aaaa:…` test prefixes.
  - **Status**: Implemented (`address_mapping.go`).

### FR‑5: Batch Conversion and Skiplist

- Support batch conversion (`-batch`) with per‑test and per‑step skip control.
- Use `skiplist.yaml` with three states: `enabled`, `wovlan`, `disabled`.
- Precedence: step‑level state > test‑level state > global `*` default.
- Auto‑generate disabled entries with original step YAML embedded as comments.
- Record adoption dispositions and reasons in comments only; do not add YAML keys or state values beyond `enabled`, `wovlan`, and `disabled`.
- Treat `disabled` as no executable evidence yet, not as an implicit rejection.
- **Status**: Partial. State precedence and in-place update are implemented, but
  the lightweight source scanner omits or merges inline scalar steps such as
  `- sleep: 1`. Generated indices are not a complete source-step ledger and must
  be reconciled against parsed `autotest.yaml` before adoption evidence is valid.

### FR‑6: Balancer2 Regression Adoption and Evidence

- OQ-9 in the Balancer2 SPEC must have an accountable owner before any converted legacy scenario becomes an implementation acceptance gate.
- Classify every selected YANET1 scenario and parsed source step as `adopted`, `adapted`, `replaced`, or `rejected`; record `unsupported` and `skipped` steps with explicit reasons, without treating generated skiplist indices as source-step identity.
- Record the source test, source hash, step mapping, target CAP, assertion owner, converter identity, repository build identity, and execution environment.
- Treat YANET1 behavior as `legacy-production-evidence`; never infer a YANET2 contract from successful conversion alone.
- Require every adopted or adapted generated test to pass `gofmt`, compile, and run. A commented-out step, compile failure, skipped run, or `NOT RUN` result is non-evidence.
- Keep direct tests, QEMU functional tests, and Lab Manifest v1 results separate. Do not require or credit Lab for multi-phase updates, Monalive announcement timing, or accepted-versus-published-versus-active provenance that Manifest v1 cannot express.

## 3. Non‑Functional Requirements

### NFR‑1: Performance

- Convert a single test in **< 5 seconds** in normal conditions.
- Infrastructure must allow batch conversion of all tests in **O(N)** time.
- Memory usage of the converter should stay comfortably below **1 GB**.
- **Status**: Current implementation comfortably meets single‑test targets;
  batch performance depends mainly on disk/PCAP size.

### NFR‑2: Robustness and Error Handling

- Converter must:
  - Provide clear error messages with context (file, step, command).
  - Continue batch conversion even if some tests fail (best‑effort mode).
  - Support a strict mode (`-strict`) that fails fast on unsupported layers or
    missing AST parser.
- Invalid YAML/PCAP inputs should be detected and reported without panicking.
- **Status**: Implemented (`Config.StrictMode`, `TolerantMode`, validation
  helpers and tests).

### NFR‑3: Maintainability

- Go code must follow standard `gofmt` and project style rules.
- Public converter APIs in `converter/lib` must have godoc comments.
- Core logic must be covered by unit and property tests:
  - YAML/PCAP parsing
  - IR and address mapping
  - Packet builder and codegen
  - Skiplist update logic
- **Status**: Core areas are covered; adding tests for newly introduced
  behaviours remains an ongoing task.

## 4. Quality and Correctness

### QR‑1: Generated Code Quality

- All generated Go tests must:
  - Compile without errors.
  - Pass `gofmt`.
  - Import only what is actually used (no dead imports).
  - Run through the declared YANET2 test entrypoint; generation and compilation alone are insufficient for adopted or adapted regressions.

### QR‑2: Semantic Equivalence

- For converted tests the following must hold:
  - Module configuration in yanet2 is semantically equivalent to yanet1.
  - Packet flows (forwarding, NAT64, ACL decisions) match original intent.
  - Drop vs non‑drop behaviour is preserved.
- For Balancer2, semantic equivalence is bounded by the canonical CAP, AD, and closed OQ decisions. An intentional YANET2 difference is recorded as adapted, replaced, rejected, or unsupported rather than hidden in generated code.
- Internal PCAP equivalence tests (`pcap_equivalence_test.go`,
  `gen_py_equivalence_test.go`) must remain green for supported scenarios.

### QR‑3: Coverage of yanet1 Test Types

- The converter should eventually support:
  - Route tests
  - NAT64 tests
  - Balancer tests
  - ACL/Firewall tests
  - Decap and tunnel‑related tests
  - Mixed/combined scenarios
- **Status (high‑level)**:
  - Route and NAT64 flows are implemented in the current templates.
  - Balancer parsing and templates exist, but the generated CLI/config path does not match Balancer2 and has no qualifying compile-and-run evidence.
  - ACL and some advanced/combined tests are partially supported and may need
    manual post‑editing.

### QR‑4: Evidence Lanes

- Direct tests are the primary evidence for deterministic service semantics, CGO ownership and errors, dataplane packet/session behavior, policy, failure injection, and fuzzing.
- QEMU functional tests are the primary evidence for generated YANET1 regressions and CLI-to-Gateway-to-shared-memory-to-dataplane behavior.
- Lab Manifest v1 may supplement exact single-run Boot/Steps/Probes cases only. It is not required where its schema cannot express the behavior, and its Optional Evidence Handoff never becomes an implicit release gate.

## 5. Production Readiness Criteria

The migration tooling is considered production‑ready when:
- Generated tests compile and run reliably from `tests/functional/main`; `tests/functional/converted` remains harness support.
- Every enabled Balancer2 regression has an OQ-9 disposition and source/step provenance, compiles, and passes its QEMU functional entrypoint.
- Reports distinguish conversion, compilation, execution, skipped/unsupported work, and optional Lab evidence without counting `NOT RUN` as success.
- Core converter features (YAML/PCAP parsing, templates, address adaptation)
  are covered by automated tests.
- There are no leftover “TODO” markers in critical conversion paths
  (converter library and generated tests).
- Documentation in `tests/migration/README.md` and
  `tests/migration/converter/README.md` accurately reflects the implemented
  behaviour and supported scope.

## 6. References

- `tests/migration/README.md` – top‑level migration overview
- `tests/migration/converter/README.md` – Scapy converter and internal pipeline
- `tests/migration/converter/lib/*.go` – converter library implementation
- `tests/migration/skiplist.yaml` – test and step‑level skip configuration
- `tests/functional/` – QEMU‑based functional test framework and converted tests
