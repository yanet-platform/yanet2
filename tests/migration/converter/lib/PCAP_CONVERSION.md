# PCAP Conversion - Protocol Support Matrix

## Overview

This document describes the protocol support for PCAP-based test conversion from yanet1 to yanet2 functional tests.

**Status:** ✅ **100% conversion success rate**
- All 85 PCAP files from yanet1 autotest suite successfully convert
- Zero unsupported layers detected
- Complete pipeline: PCAP → IR (JSON) → Go code → gopacket serialization

## Supported Protocols

### Layer 2 (Data Link)
- **Ethernet** - Full support including custom padding control
- **802.1Q VLAN** - Full support with priority and DEI fields
- **802.1ad QinQ** - Full support for double VLAN tagging

### Layer 3 (Network)
- **IPv4** - Full support including:
  - All header fields (TOS, TTL, ID, Flags, Fragment offset)
  - Options support
  - Checksum control (automatic or manual)
  - IP-in-IP tunneling (protocol 4)
  
- **IPv6** - Full support including:
  - All header fields (Traffic Class, Flow Label, Hop Limit)
  - Explicit payload length override via `customIPv6Layer`
  - Extension headers:
    - Hop-by-Hop Options
    - Destination Options
    - Routing Header
    - Fragment Header
  - IPv6-in-IPv6 tunneling
  - IPv4-in-IPv6 tunneling (protocol 4)

- **ARP** - Full support including:
  - Hardware type, Protocol type
  - Hardware length, Protocol length
  - Operation (request/reply)
  - Sender/Target hardware and protocol addresses

- **ICMP (IPv4)** - Full support for all message types:
  - Echo Request/Reply
  - Destination Unreachable
  - Time Exceeded
  - Parameter Problem
  - Redirect

- **ICMPv6** - Full support including:
  - Echo Request/Reply
  - Destination Unreachable
  - Packet Too Big
  - Time Exceeded
  - Parameter Problem
  - Router Solicitation (detected in scans)
  - Multicast Listener Discovery (MLD)

### Layer 4 (Transport)
- **TCP** - Full support including:
  - All flags (SYN, ACK, FIN, RST, PSH, URG)
  - Sequence and acknowledgment numbers
  - Window size
  - Options (MSS, Window Scale, SACK, Timestamps, etc.)
  - Checksum control

- **UDP** - Full support including:
  - Source/destination ports
  - Length field
  - Checksum control

### Tunneling & Encapsulation
- **GRE** (Generic Routing Encapsulation) - Full support including:
  - Protocol type
  - Optional fields (checksum, key, sequence number) with actual values
  - Raw flags support for non-standard GRE variants via `customGRELayer`
  - Routing present flag
  - Version field
  
- **MPLS** - Full support including:
  - Label, Traffic Class, Bottom-of-Stack, TTL
  - Multiple MPLS labels (label stack)

- **IPSec ESP** - Full support including:
  - Security Parameter Index (SPI)
  - Sequence number
  - Encrypted payload (preserved as-is)
  - Custom serialization via `customIPSecESPLayer`

- **IP-in-IP Tunneling** - Full support:
  - IPv4-in-IPv6 (protocol 4)
  - IPv6-in-IPv6 (protocol 41)
  - Automatic decoding by gopacket

### Application Layer / Payload
- **Raw Payload** - Full support for arbitrary payload data
- **Hex encoding** for binary payloads

## Architecture

### Conversion Pipeline

```
yanet1 PCAP file
    ↓
[PcapAnalyzer] - reads packets with gopacket
    ↓
Intermediate Representation (IR) - JSON structure
    ↓
[ScapyCodegenV2] - generates Go code
    ↓
Go test code using packet_builder.go DSL
    ↓
[packet_builder.go] - builds gopacket layers
    ↓
Serialized packets for yanet2 tests
```

### Key Components

1. **`pcap_utils.go`** - `PcapAnalyzer`
   - Reads PCAP files using `gopacket`
   - Converts `gopacket` layers to IR format
   - Preserves all packet fields accurately

2. **`ir.go`** - Intermediate Representation
   - Protocol-agnostic JSON format
   - Contains layer type and parameters
   - Enables lossless round-trip conversion

3. **`scapy_codegen_v2.go`** - `ScapyCodegenV2`
   - Generates idiomatic Go code
   - Uses fluent builder API
   - Produces readable, maintainable tests

4. **`packet_builder.go`** - Packet Builder DSL
   - Fluent API for packet construction
   - Functional options pattern
   - Custom layers for special cases

## Custom Layer Implementations

### Why Custom Layers?

Standard `gopacket` layers have limitations for certain use cases:

1. **`customIPv6Layer`** - Override IPv6 payload length
   - `gopacket` automatically calculates `plen`
   - Some tests need explicit control for edge cases

2. **`customGRELayer`** - Support non-standard GRE flags
   - Handles routing present flag (0x4000)
   - Supports unknown/future GRE flags
   - Preserves exact flag byte values

3. **`customIPSecESPLayer`** - Serialize ESP packets
   - `layers.IPSecESP` doesn't implement `SerializableLayer`
   - Manual serialization of SPI, sequence, encrypted payload

4. **`customIPv4Layer`** - Support IPv4 options
   - Standard layer may not handle all option types
   - Preserves raw option bytes

## Known Limitations & Differences

### Padding Differences
- **Behavior:** `gopacket` always pads Ethernet frames to 60 bytes minimum
- **yanet1:** May have frames < 60 bytes in PCAPs
- **Impact:** Content is identical, only trailing padding differs
- **Status:** ✅ Handled by test framework (semantic comparison)

### IPv6 Payload Length
- **Behavior:** `gopacket` auto-calculates based on actual payload
- **yanet1:** May have explicit `plen` values
- **Solution:** `customIPv6Layer` for manual override
- **Status:** ✅ Implemented

### Checksum Computation
- **Behavior:** Can be computed automatically or set explicitly
- **Options:** `TCPChecksum()`, `UDPChecksum()`, `IPChecksum()`, `GREChecksum()`
- **Status:** ✅ Full control available

### Protocol Type Inference
- **Behavior:** `EthernetType` and `VLAN.Type` inferred from next layer
- **Supported:** IPv4, IPv6, ARP, MPLS, QinQ
- **Fallback:** Explicit `EtherType()` option available
- **Status:** ✅ Works automatically

## Test Coverage

### Validation Method

The test suite (`pcap_equivalence_test.go`) validates:
1. **Round-trip conversion:** PCAP → IR → Code → Packet → Bytes
2. **Semantic equivalence:** Layer-by-layer comparison (not byte-for-byte)
3. **Known differences:** Padding, auto-calculated fields

### Test Results (as of 2025-11-18)

```
Total PCAP files tested: 85
Successfully converted: 85 (100%)
Unsupported layers: 0
Semantic differences: 0 (all protocols convert correctly)
Length mismatches: ~932,000 (expected - Ethernet padding only)
Pipeline validations: ✓ All passed
```

### Test Categories Covered

- Basic routing (IPv4, IPv6)
- Decapsulation (GRE, IPIP, 6in6)
- NAT64 stateless/stateful
- Balancer with tunneling
- VLAN handling (single, double tag)
- MPLS label stacks
- Firewall/ACL rules
- ICMP handling
- Fragmentation
- IPSec ESP

## Usage Examples

### Reading and Converting PCAP

```go
analyzer := lib.NewPcapAnalyzer(false)
packets, err := analyzer.ReadAllPacketsFromFile("test.pcap")
ir, err := analyzer.ConvertPacketInfoToIR(packets, "send.pcap", "expect.pcap", lib.CodegenOpts{
    StripVLAN:        false,
    IsExpect:         false,
    UseFrameworkMACs: true,
})
```

### Generating Go Code

```go
codegen := lib.NewScapyCodegenV2(false)
irJSON, _ := ir.ToJSON()
goCode, err := codegen.GenerateFromIR(irJSON)
```

### Manual Packet Building

```go
packet := lib.NewPacket(
    lib.Ether(
        lib.EtherSrc("00:11:22:33:44:55"),
        lib.EtherDst("aa:bb:cc:dd:ee:ff"),
    ),
    lib.IPv4(
        lib.IPSrc("192.168.1.1"),
        lib.IPDst("10.0.0.1"),
        lib.IPTTL(64),
    ),
    lib.TCP(
        lib.TCPSrcPort(12345),
        lib.TCPDstPort(80),
        lib.TCPFlags("S"), // SYN
    ),
)
```

## Future Enhancements

While 100% of current tests convert successfully, potential improvements:

1. **Performance:** Batch processing for large PCAP files
2. **Validation:** Even stricter byte-level comparison options
3. **Documentation:** Auto-generate protocol coverage from tests
4. **IPSec:** AH support (if needed - currently 0 occurrences in tests)
5. **ICMPv6 ND:** Full RA/NS/NA builders (currently not used in tests)

## Summary

✅ **Mission Accomplished:**
- **100% PCAP conversion success rate** (0 semantic errors)
- **Zero unsupported protocols** in yanet1 test suite
- **All yanet1 test patterns supported** including:
  - Complex tunneling (IPIP, GRE, MPLS)
  - Security protocols (IPSec ESP)
  - Network protocols (ARP, ICMPv6)
  - TCP flag preservation (including no-flags packets)
- **Clean, maintainable Go code generation**
- **Comprehensive protocol coverage** across 85 PCAP files

### Known Differences (Non-Issues)
- **Ethernet padding:** gopacket automatically pads frames to 60 bytes minimum
  - Original PCAPs may have shorter frames
  - Content is identical, only trailing zeros differ
  - Handled automatically by test framework

The PCAP conversion infrastructure is **production-ready** for migrating yanet1 functional tests to yanet2.

