# yanet-packet

Byte-level packet header library for the YANET2 Rust module SDK. It ports the
header handling of the C packet library and grows on demand.

## Scope

- Ethernet, 802.1Q VLAN tag, IPv4 (options aware), IPv6 fixed header, TCP,
  UDP, ICMPv4, ICMPv6.
- RFC 1624 incremental checksum update with the exact semantics of the C
  checksum helpers, plus full one's-complement sums. The streaming
  `InternetChecksum` sums bytes written in any number of parts, split at odd
  offsets too, after an optional IPv4 or IPv6 pseudo header. It returns the
  L4 checksum to store or verifies a received one.
- Typed in-place views over `&[u8]` / `&mut [u8]`. A view is built at the
  offset where a header starts and refuses short or malformed input by
  returning a `ParseError` that says why. Two checks differ from the C
  parser: an IPv4 view also refuses a version other than 4, and `has_vlan`
  also reports the 802.1ad tag 0x88a8, which the C parser treats as an
  unknown L3 type.
- IPv4 and IPv6 headers as values written whole (`IpRepr`), their lengths
  and the IPv4 checksum filled, for a header built anew or translated.
- TCP headers written anew: `TcpHeader::init` writes one without options, and
  `TcpHeader::init_with_options` one whose data offset counts the options it
  writes from `TcpOptions`. The checksum is filled over the pseudo header with
  `fill_checksum_ipv4` or `fill_checksum_ipv6`, or computed by the caller over
  the pseudo header and the segment with the field zero and stored with
  `set_checksum`.
- TCP control flags use `TcpFlags`. `header.flags().contains(TcpFlags::SYN)`
  matches both SYN and SYN-ACK, as required for MSS clamping.
  `mutation.set_flags(TcpFlags::SYN | TcpFlags::ACK)` replaces the nine
  control bits without changing the data offset or reserved bits.
  `mutation.clear_reserved()` zeroes the reserved bits, as RFC 9293 requires
  of a generated segment, and keeps the data offset and flags.
- The VLAN tag reads its priority, drop eligible indicator and VLAN
  identifier apart and sets the priority and VLAN identifier apart. `tci` and
  `set_tci` read and write the whole TCI.
- Setters keep checksums consistent incrementally where the C code does (TTL,
  DSCP, addresses, ports). Rewriting an address also requires a call to the
  L4 header to fix the pseudo-header checksum.

Out of scope for now: DSCP policy, encapsulation and decapsulation.

## no_std and safety

The crate is `#![no_std]`, uses no allocator, and is
`#![forbid(unsafe_code)]`. Parsing is done by `zerocopy` derives; no function
panics on attacker-controlled bytes. Buffers only: no mbuf, no DPDK types.

The headers implement the `zerocopy` traits, so `zerocopy` is a public
dependency: a new major version of it is a breaking change here. Those traits
also map bytes onto a header without the checks of `parse`; only a view from
`parse` is a validated one.

MAC addresses are `netip::MacAddr` from the YANET `netip` crate, also
`no_std` without dependencies; it is a public dependency too.

The crate has no path dependencies and inherits nothing from a workspace, so
it can be moved to its own repository as is.

## Testing

The checks CI runs on the crate:

```
cargo test                                   # standalone, outside the workspace
cargo check --target x86_64-unknown-none     # standalone: no std, no alloc
```

Inside the SDK workspace it is also linted by the workspace's
`CARGO_BUILD_WARNINGS=deny cargo clippy --workspace --all-targets --keep-going`.
