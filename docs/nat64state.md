# NAT64 session state reference

A nat64 session map is a standalone shared-memory object. It holds the two
session tables of one stateful NAT64 instance: the lan table, keyed by the
IPv6 flow a client sends, and the wan table, keyed by the IPv4 flow it
translates to. The fwstate-map service creates the map. A config of the
stateful NAT64 module links it by name.

The map object, its keys, the session record and the rules of its merges are
in the tree, and the stateful NAT64 module, `nat64s`, drives them as written:
it carries the flags of its packets into the refreshes and asks the helpers of
the record for the timeout of each. One part is still to come: no service
publishes a config of the module yet.

## Ownership

- A session map is a `cp_object` of type `"nat64state_map"`, the `nat64`
  kind of the fwstate-map family. `FWStateMapService` creates, grows and
  deletes it. The fwstate module control plane hosts that service.
- No session map is created implicitly. Every map exists because a `create`
  call named it.
- Storage is charged to the fwstate module's agent arena, the same arena
  the firewall state maps use. A map of the default sizing, an index of
  2^20 slots in each table, takes about 240 MiB. The limit is the fwstate
  `memory_requirements` in the controlplane config, 8 GB in `default.yaml`.
  A create that would go over the limit fails.
- A stateful NAT64 config links exactly one map by name. The name resolves
  when the config is published, and the dataplane reaches both tables
  through that link.
- Publishing a config that names a map which does not exist fails. Nothing
  is published, and the answer is `FailedPrecondition` naming the map.
- Two configs never share one map. The session keys name no instance, so
  a config naming a map that another config links is refused.
- A config that names a map the published config of the same name does not
  link is refused while that map still holds a live session, one whose
  deadline is ahead of the dataplane clock, in either table. Those sessions
  were created under another instance's pool and prefixes. The map is free
  once its last session expires. To reuse it at once, delete it, which is
  allowed once no config links it, and create it again.
- Deleting a map that a published config links is refused, by the check
  every shared object gets. The map stays usable.
- Deleting a config leaves its map and its sessions where they are. The
  sessions age out on their own timeouts.
- After its restart the stateful NAT64 control plane holds no record of the
  configs it published. It reads which config links a map from the
  configuration its predecessor published, and the instance goes on
  translating through the sessions in it.
- The fwstate control plane that hosts the map service does not take a map
  back after its restart. The map stays published, linked and in use, but
  the service cannot list, grow, read, delete or sweep it any more.
- A `create` of a session map under the name of such a map is not
  refused. It replaces the map with an empty one, and a config linking the
  name uses that one from then on.
- `ListEntries` refuses a session map: its entries are sessions, not
  firewall state. `GetMapStats` describes both tables, the lan one in
  `stats` and the wan one in `wan_stats`. Sessions are listed through the
  stateful NAT64 module.

## Keys

- The lan key is the client's flow as the IPv6 side sees it: the protocol,
  the client's address, the destination address under a NAT64 prefix, the
  client's port and the remote's port. It is 40 bytes.
- The wan key is the translated flow: the protocol, the pool address, the
  allocated port, the remote's address and the remote's port. It is 16
  bytes.
- Ports are host order. Addresses are network-order bytes.
- An ICMP query is keyed by its identifier in both port fields of either
  table, being a 3-tuple as RFC 6146 3.5.3 keys it.
- The padding of a key takes no part in a lookup. Two keys equal in their
  fields match whatever their padding holds.

## Record

- A session is one 64-byte value, the same in both tables, aligned to a
  cache line.
- The identity of a session is fixed by the entry's first write and
  survives every refresh and promotion: the pool address and port, the
  client's port and address, and the NAT64 prefix the session left with.
  With several prefixes configured, each session returns under the one it
  left with.
- A lan entry carries the pool allocation and a wan entry the client's
  address. The fields of the other side stay zeroed.
- `created_at` is when the connection on the session's tuple began. A
  client SYN that restarts the session begins a new one, dated at the SYN
  or a tick past the connection before, so that a refresh built before the
  restart speaks for the ended connection.
- `updated_at` is the time of the last refresh retained. An older packet
  and a packet of another connection do not move it.
- `last_ttl` is the timeout the newest packet asked for. The slot's
  deadline is the entry's time plus this timeout for as long as that
  packet's insert set the deadline last.
- Four states ride in the spare bits of the TTL word: whether the remote
  answered the session, whether each end closed its half, and whether the
  deciding packet carried a reset. The first three latch until a client SYN
  starts a new connection on the tuple. The reset does not latch: the
  newest packet sets it anew.
- `lan_flags` and `wan_flags` hold the TCP flags every segment of that
  direction carried, ORed together. A packet of another protocol carries
  none.
- A refresh carries the flags of its own packet alone, in the byte of its
  direction, and a merge joins them to the entry's. One that brings a lan
  entry up to its session carries the session's flags of both bytes too.
  A client SYN brings none while its session goes on. A refresh of a
  connection that ended brings none either. A restart starts the bytes
  over, the client's with the SYN's flags and the remote's empty.
- 25 bits of the value are spare and zero: nine in the TTL word and the
  16-bit word after the flags.

## Allocation

- A TCP session is opened by a SYN alone. A first TCP packet of any other
  kind is dropped and counted, as RFC 6146 3.5.2.2 creates a session.
- The pool address and the port of a new session derive from the client's
  endpoint alone: its protocol, address and source port. Every destination
  of one client endpoint therefore starts from the same external identity.
- The port is the client's own source port when it lies in the configured
  window. Otherwise it is a hash-derived port of the window, among the
  ports of the source port's parity, as RFC 6146 3.5.1.1 recommends. The
  default window is 1024 to 65535.
- That identity is reserved per session, not per endpoint. When the
  translated flow is already taken towards a remote, the session steps to
  the neighbouring ports of the same parity, and then to those of the
  other parity, for at most 64 probes.
- A session that finds every probed port taken is dropped, and nothing is
  recorded: a flow shared with another session would hand one client's
  return traffic to another. The drop is counted.
- A port the probes found free may be taken by the time the packet records
  its session. A client's packet writes its wan entry into a vacant slot
  alone, and refreshes the entry on its tuple only where that entry is its
  session's own: one of another session is left as it is, neither refreshed
  nor restarted, and the packet is dropped as above. Another packet of the
  same session, racing on a second worker, refreshes the entry the first one
  wrote.
- An empty pool drops the packet. Nothing is allocated from the IPv4 side.
- Nothing keeps a client's external identity once its sessions are gone.
  The first version keeps no bindings, as the deviations from RFC 6146
  below record.

## Filtering

- A datagram, a segment or an echo from the IPv4 side is matched against
  the full 5-tuple of a session in the wan table: the pool address and
  port it is addressed to, and the remote address and port it comes from;
  an error, by the packet it quotes. A miss is dropped and counted, as an
  attack on the pool or as a reply to a session that expired.
- A SYN from the IPv4 side creates no session. RFC 6146 3.5.2.2 lets the
  security policy drop externally initiated connections silently, and
  this is that policy. A simultaneous open relies on the remote repeating
  its SYN once the client's has opened the session.
- A client addressing a pool address is hairpinned: once the lan side has
  translated the packet, the same wan lookup decides whether it reaches
  the client it is addressed to. That client must hold a session towards
  the sender's external identity; the hairpin creates none for it. A
  packet the wan side refuses is counted as translated, by the wan side's
  reason and as a missed hairpin; one that reaches its peer as translated
  by both sides and as hairpinned. A segment that returns to the client
  that sent it establishes nothing: its SYN is no remote's answer. A packet
  whose source lies under one of the configured prefixes is dropped as a
  hairpin loop. Two clients that keep one source port on one pool address
  cannot hairpin to each other: the first to open its session sees its own
  packets return, and the other's are missed. An echo reaches a peer
  through the hairpin only where the two hold one external identifier, on
  different pool addresses: both echo under one inside the window, so that
  each keeps it, or two outside it derive the same one.
- No packet off the IPv4 interface carries a pool address: none as the
  source of a datagram or of an error, and no quote addressed to one. The
  hairpin alone brings such a packet. Any other finds no session, unless
  refused before that rule, as any packet is for a transport header cut
  short or an ICMP message that is neither echo nor error, and as any
  error is for its quote; it is then counted for the refusal.
- An ICMP error, of the three ICMPv4 types or the four ICMPv6 ones, creates
  no session and refreshes none. It is translated through the session its
  quote belongs to: the quoted port is rewritten and, where the quote holds
  one, its checksum repaired, a checksum the repair carries to zero written
  as all ones; a quoted datagram without a checksum keeps none. Towards
  IPv4 it takes two identifications. From the lan side the error is
  addressed to the sender of the packet it quotes under a configured
  prefix and leaves under the public address of its session, whoever sends
  it: a router on the way to a client reports as well, from an address that
  side forwards, as any packet of it must. An error about a datagram a peer
  sent through the hairpin is hairpinned to that peer. From the remote its
  source is accepted where a remote's address would be, whoever sends it:
  one a router forwards a packet under, and under the Well-Known Prefix a
  global one alone.
- An error is counted as a missed one when no session holds the quoted flow
  and, off the IPv4 interface, when the packet carries a pool address; as a
  gone one when the configuration no longer serves it. It is counted as
  malformed when its quote is cut short, when its IPv4 quote declares a
  header or a total length too short, when it is addressed to another than
  the sender of its quote, or when the translation finds it so. It is
  counted as an unsupported message when its quote is of a fragment, behind
  an extension header or carrying IP options, of a protocol no session is
  keyed on or of another error, when its type, code or pointer is one the
  translation does not carry, when an option of its own header is one the
  translation does not take, when the message is neither echo nor error, of
  the other address family or of a reserved type, or else when the
  translation refuses it. A source or destination no router of the lan side
  would forward is counted as non-global before the error is read; once a
  session is found for the quote, a source no remote could have is too. An
  error from the lan side addressed under no configured prefix is counted
  as under no prefix, as any packet so addressed is.
- Every fragment is dropped, the first one included, and counted; so is a
  datagram whose Fragment header carries neither an offset nor the more
  flag, which the parser flags as no fragment.
- A transport header whose fixed part the IP header's declared length
  cuts short is dropped, counted as malformed. Bytes past that end in
  the frame, a padding or a forged tail, are no part of the packet.

## Lifetimes

- A session ages on one of four timeouts, in seconds: a UDP one, an ICMP
  query one, and the transitory and the established one of TCP. Zero
  selects the default.
- The defaults and the least values follow RFC 6146 (3.5.1, 3.5.2.2, 3.5.3
  and 4). A UDP session ages in five minutes, and never in less than two.
  An ICMP query session ages in one minute. A TCP session the remote has
  not answered, and one both ends have closed, age in four minutes, and
  never in less.
- An established TCP session ages in two hours and four minutes, and never
  in less. That is the floor RFC 5382 REQ-5 sets for a NAT that sends no
  probe.
- A UDP session and an ICMP query session take their timeout on every
  packet but an ICMP error, which moves no deadline.
- A TCP session takes the transitory timeout until the remote's SYN answers
  it, and the established timeout from then on, for as long as fewer than
  both ends have closed it and no reset has parked it.
- A first FIN changes no timeout. The second returns the session to the
  transitory timeout. A reset parks an open or unanswered session there;
  on an established session that one end alone has closed it is taken as
  any of its packets.
- A client SYN restarts a session the client has closed, one a reset
  parked, or any session when the SYN itself carries a reset. Any other
  session takes the SYN as one of its packets.
- An older packet moves no time back and cuts no deadline. The remote's
  older answer keeps the timeout it asked for where it leaves the session
  aging as established.
- The largest value of a timeout is 65535 seconds.

## Expiry and layers

- An insert sets the deadline of the slot to the dataplane time plus the
  timeout the packet asked for. A lookup treats a slot past its deadline
  as absent, and an insert may reuse it.
- An entry past its deadline keeps hiding the copies of its key in the
  older layers until another key takes its slot. So a session's lifetime
  holds wherever the entry sits.
- A map grows by layers. `InsertLayer` prepends an active layer to both
  tables at once. A lookup searches newest to oldest, as far as the first
  layer that holds the key. An insert promotes a session found in an older
  layer into the active one.
- The sweeper of the map service runs every 30 seconds unless configured
  otherwise. It unlinks a stale tail layer once its last deadline has
  passed, and frees it after a generation barrier. The active layer is
  never unlinked.

## Mode

- Stateful NAT64 is its own module, `nat64s`, separate from the stateless
  `nat64` module. A chain names the one it runs. Nothing is stateful by
  default.

## Deviations from RFC 6146

- No bindings. The RFC requires Endpoint-Independent Mapping (5.2): one
  IPv4 transport address per IPv6 source endpoint, shared by every session
  the endpoint opens and deleted with the last of them (3.1). The first
  version keeps sessions only, so the mapping of a client endpoint is
  reserved neither across destinations nor beyond its sessions.
- The pool address is hashed from the client's endpoint, its port included,
  where 3.5.1.1 and 3.5.2.3 recommend the address already mapped to the
  client's source address. The RFC states that rule over bindings.
- A client SYN restarts a session the client closed or a reset parked as a
  new connection (3.5.2.2), where the RFC keeps a closed session as it is
  and moves a parked one back to established.
- No V4 INIT (3.5.2.1 and 3.5.2.2). A SYN from the IPv4 side creates no
  session.
- No manually configured bindings (3.1).
- Fragments are dropped, where the RFC requires them handled (3.4).
- An ICMP error quoting a packet behind an extension header or carrying IP
  options is not translated, where RFC 7915 translates the error and skips
  the quoted options and extension headers as it does for any packet (4.1,
  4.3, 5.1, 5.3).
- No probe is sent at the established timeout (3.5.2.2). The longer minimum
  above stands in for it.
- No ICMP error is sent for a dropped packet, where the RFC says the NAT64
  SHOULD send one: for a failed allocation (3.5.1.1 and 3.5.2.3) and for a
  packet of another protocol (3.4).

## Changes from YANET1

YANET1 here is the historical revision the l3b documents pin, not current
YANET1.

- The record. YANET1 kept the accumulated TCP flags of each direction and
  a last-seen time of each, in seconds of 16 bits. The record keeps the
  flags and one last-packet time for both directions, in nanoseconds.
- Allocation. YANET1 kept the client's source port as the external port,
  set its low bits to the NUMA socket and, on a collision, tried seven
  more ports. The first version allocates from a configured window, keeps
  the parity of the source port, hashes a port when the source port lies
  outside the window and probes 64 ports. It embeds no NUMA socket: one
  instance owns a map.
- Opening a TCP session. YANET1 opened one on any first packet. Here a SYN
  alone opens one.
- Timeouts. YANET1 aged a TCP session on its `tcp_syn`, `tcp_ack` or
  `tcp_fin` timeout, 180 seconds by default. The timeouts here are those
  of RFC 6146.
- Expiry. YANET1 walked the tables in a garbage collector. Here the
  deadline of the slot decides at lookup and insert.
- The state dump. YANET1 walked the wan table of each socket. Sessions are
  listed from the lan table of the map.
- Unchanged. Two tables are keyed by the full flow, there are no bindings,
  and nothing is created from the IPv4 side.
