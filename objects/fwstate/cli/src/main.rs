use core::{fmt, net::IpAddr, time::Duration};
use std::{
    borrow::Cow,
    time::{SystemTime, UNIX_EPOCH},
};

use args::{CreateCmd, DeleteCmd, DirectionArg, EntriesCmd, InsertLayerCmd, ListCmd, ModeCmd, StatsCmd};
use clap::{CommandFactory, Parser};
use clap_complete::engine::CompletionCandidate;
use commonpb::pb::IpAddress;
use fwstatemappb::{
    CreateMapRequest, DeleteMapRequest, Direction, GetMapStatsRequest, InsertLayerRequest, Kind, ListEntriesRequest,
    ListMapsRequest, fw_state_map_service_client::FwStateMapServiceClient, fw_state_map_service_server::SERVICE_NAME,
};
use serde::Serialize;
use tabled::Tabled;
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    completion, display,
    errors::{Error, ErrorKind},
    humanfmt, output,
};

mod args;

#[allow(clippy::std_instead_of_core, non_snake_case)]
pub mod fwstatemappb {
    tonic::include_proto!("objects.fwstate.controlplane.fwstatemappb.v1");
}

fn client(channel: LayeredChannel) -> FwStateMapServiceClient<LayeredChannel> {
    FwStateMapServiceClient::new(channel)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

/// Manages fwstate-map objects that fwstate, acl and nat64s configs link
/// by name.
#[derive(Debug, Clone, Parser)]
#[command(version = ync::version(), about)]
#[command(flatten_help = true)]
pub struct Cmd {
    #[clap(subcommand)]
    pub mode: ModeCmd,
    #[command(flatten)]
    pub globals: GlobalArgs,
}

type FWStateMapService = Service<FwStateMapServiceClient<LayeredChannel>>;

/// Warns when a response reports a different generation than the one
/// before it, `seen` carrying the last one across the batches.
///
/// A bump means layers were relinked, so the cursor and `--layer` stop
/// denoting what they did when the dump began, and the remaining
/// entries can repeat or be missed. Rows already printed were accurate
/// when read, so the dump goes on and only warns.
fn note_generation(seen: &mut Option<u64>, generation: u64) {
    match seen.replace(generation) {
        Some(previous) if previous != generation => log::warn!(
            "fwstate-map changed mid-dump (generation {previous} -> {generation}): \
             entries may repeat or be missed"
        ),
        _ => {}
    }
}

/// The wire kind of the tables the `--kind` argument names.
fn kind_from_arg(kind: args::MapKind) -> Kind {
    match kind {
        args::MapKind::V4 => Kind::V4,
        args::MapKind::V6 => Kind::V6,
        args::MapKind::Nat64 => Kind::Nat64,
    }
}

/// The name `list` prints for a map's kind.
fn kind_name(kind: Kind) -> &'static str {
    match kind {
        Kind::V4 => "v4",
        Kind::V6 => "v6",
        Kind::Nat64 => "nat64",
    }
}

async fn map_create(service: &mut FWStateMapService, cmd: CreateCmd) -> Result<(), Error> {
    let request = CreateMapRequest {
        name: cmd.map_name.clone(),
        kind: kind_from_arg(cmd.kind).into(),
        index_size: cmd.index_size.unwrap_or(0),
        extra_bucket_count: cmd.extra_bucket_count.unwrap_or(0),
        worker_count: cmd.worker_count.unwrap_or(0),
        stash_size: cmd.stash_size.unwrap_or(0),
    };
    service
        .unary("create", request, async |client, request| {
            client.create_map(request).await
        })
        .await?;

    output::success("create", format_args!("Created map '{}'.", cmd.map_name));

    Ok(())
}

async fn map_delete(service: &mut FWStateMapService, cmd: DeleteCmd) -> Result<(), Error> {
    let request = DeleteMapRequest { name: cmd.map_name.clone() };
    service
        .unary_with(
            "delete",
            request,
            service.not_found("delete", &format!("map '{}'", cmd.map_name)),
            async |client, request| client.delete_map(request).await,
        )
        .await?;

    output::success("delete", format_args!("Deleted map '{}'.", cmd.map_name));

    Ok(())
}

async fn map_list(service: &mut FWStateMapService, _cmd: ListCmd) -> Result<(), Error> {
    let response = service
        .unary("list", ListMapsRequest {}, async |client, request| {
            client.list_maps(request).await
        })
        .await?;

    // The wire response's kinds map has no defined iteration order and
    // HashMap serialization is keyed by name only, so a stable payload
    // pairs each name with its kind, sorted by name. A kind the enum does
    // not know (a server ahead of this CLI) reads as "unknown" rather than
    // silently pretending to be one it is not.
    let mut listed: Vec<ListedMap> = response
        .maps
        .iter()
        .map(|name| ListedMap {
            name,
            kind: response
                .kinds
                .get(name)
                .and_then(|raw| Kind::try_from(*raw).ok())
                .map_or("unknown", kind_name),
        })
        .collect();
    listed.sort_by(|a, b| a.name.cmp(b.name));

    output::data(
        || &listed,
        || {
            if listed.is_empty() {
                output::empty_with_hint(
                    format_args!("No fwstate-map objects found."),
                    format_args!("create one with 'yanet-cli-fwstatemap create --name <name> --kind <v4|v6|nat64>'"),
                );
                return;
            }

            display::print_table_from_entries(&listed);
        },
    );

    Ok(())
}

/// One map of a `list`: its name paired with its kind.
#[derive(Serialize)]
struct ListedMap<'a> {
    name: &'a str,
    kind: &'a str,
}

impl Tabled for ListedMap<'_> {
    const LENGTH: usize = 2;

    fn fields(&self) -> Vec<Cow<'_, str>> {
        vec![
            Cow::Owned(display::escape_wire_text(self.name)),
            Cow::Borrowed(self.kind),
        ]
    }

    fn headers() -> Vec<Cow<'static, str>> {
        vec![Cow::Borrowed("NAME"), Cow::Borrowed("KIND")]
    }
}

async fn map_stats(service: &mut FWStateMapService, cmd: StatsCmd) -> Result<(), Error> {
    let request = GetMapStatsRequest { name: cmd.map_name.clone() };
    let response = service
        .unary_with(
            "stats",
            request,
            service.not_found("stats", &format!("map '{}'", cmd.map_name)),
            async |client, request| client.get_map_stats(request).await,
        )
        .await?;

    let Some(stats) = &response.stats else {
        return Err(Error::new(
            ErrorKind::Rpc,
            "stats",
            service.endpoint(),
            format!("the service answered without stats of map '{}'", cmd.map_name),
        ));
    };

    output::data(
        || &response,
        || {
            // A nat64 map reports two tables, each under its name.
            match &response.wan_stats {
                Some(wan) => {
                    println!("{}", output::dim("lan table:"));
                    stats_block(stats).print();
                    println!("{}", output::dim("wan table:"));
                    stats_block(wan).print();
                }
                None => stats_block(stats).print(),
            }
        },
    );

    Ok(())
}

/// The rows of one table's statistics.
fn stats_block(stats: &fwstatemappb::MapStats) -> display::KeyValue {
    let mut block = display::KeyValue::new()
        .row("index size", stats.index_size)
        .row("extra buckets", stats.extra_bucket_count)
        .row("max chain length", stats.max_chain_length)
        .row("layers", stats.layer_count)
        .row("stale layers", stats.stale_layer_count)
        .row("elements", stats.total_elements)
        .row("max deadline", format_deadline(stats.max_deadline, SystemTime::now()))
        .row("memory used", bytesize::ByteSize::b(stats.memory_used));
    if !stats.note.is_empty() {
        block = block.row("note", &stats.note);
    }
    block
}

/// Formats a dataplane deadline, Unix nanoseconds, as an RFC 3339 instant
/// with the time left until it relative to `now`.
///
/// Zero means no entry holds a deadline and reads as `-`; a deadline
/// already reached reads as passed.
fn format_deadline(deadline_ns: u64, now: SystemTime) -> String {
    if deadline_ns == 0 {
        return "-".to_owned();
    }

    let deadline = UNIX_EPOCH + Duration::from_nanos(deadline_ns);
    let instant = humantime::format_rfc3339_seconds(deadline);
    match deadline.duration_since(now) {
        Ok(left) => {
            let left = humantime::format_duration(Duration::from_secs(left.as_secs())).to_string();
            let left = left.split_whitespace().take(2).collect::<Vec<_>>().join(" ");
            format!("{instant} (in {left})")
        }
        Err(..) => format!("{instant} (passed)"),
    }
}

/// Formats the time elapsed since a dataplane timestamp, Unix nanoseconds,
/// relative to `now`.
///
/// Zero means the timestamp was never set and reads as `-`.
fn format_age_ns(timestamp_ns: u64, now: SystemTime) -> String {
    if timestamp_ns == 0 {
        return "-".to_owned();
    }

    let seconds = i64::try_from(timestamp_ns / 1_000_000_000).expect("u64 nanoseconds in seconds fit i64");
    humanfmt::age_since(seconds, now)
}

async fn map_insert_layer(service: &mut FWStateMapService, cmd: InsertLayerCmd) -> Result<(), Error> {
    // The map object carries its own kind; the request's kind
    // field is redundant with it, so it is left at the default.
    let request = InsertLayerRequest {
        name: cmd.map_name.clone(),
        index_size: cmd.index_size.unwrap_or(0),
        extra_bucket_count: cmd.extra_bucket_count.unwrap_or(0),
        worker_count: cmd.worker_count.unwrap_or(0),
        ..Default::default()
    };
    service
        .unary_with(
            "insert-layer",
            request,
            service.not_found("insert-layer", &format!("map '{}'", cmd.map_name)),
            async |client, request| client.insert_layer(request).await,
        )
        .await?;

    output::success(
        "insert-layer",
        format_args!("Inserted layer into map '{}'.", cmd.map_name),
    );

    Ok(())
}

async fn map_entries(service: &mut FWStateMapService, cmd: EntriesCmd) -> Result<(), Error> {
    let direction = match cmd.direction {
        DirectionArg::Forward => Direction::Forward,
        DirectionArg::Backward => Direction::Backward,
    };

    let limit = usize::try_from(cmd.count).expect("a count fits usize");
    let mut generation = None;
    let mut rows = output::rows(print_entries_header, |entry| print_entry(entry, SystemTime::now()));

    // Plain cursor pagination: each request carries the full cursor
    // and the response's index feeds the next call until has_more is
    // false, so a failed page is one failed call rather than a torn
    // stream.
    let mut index = cmd.index as i64;
    loop {
        let request = ListEntriesRequest {
            map_name: cmd.map_name.clone(),
            layer_index: cmd.layer,
            include_expired: cmd.include_expired,
            direction: direction as i32,
            batch_size: cmd.batch,
            index,
        };
        let resp = service
            .unary_with(
                "entries",
                request,
                service.not_found("entries", &format!("map '{}'", cmd.map_name)),
                async |client, request| client.list_entries(request).await,
            )
            .await?;

        note_generation(&mut generation, resp.generation);

        for entry in &resp.entries {
            if limit > 0 && rows.printed() >= limit {
                break;
            }

            rows.push(entry);
        }

        if (limit > 0 && rows.printed() >= limit) || !resp.has_more {
            break;
        }
        index = resp.index;
    }

    rows.finish(format_args!(
        "No firewall state entries found for map '{}'.",
        cmd.map_name
    ));

    Ok(())
}

/// Formats an address and port as an endpoint, bracketing IPv6.
///
/// Without brackets the port merges into the trailing hextet: `2001:db8::2`
/// on port 80 would read as `2001:db8::2:80`. An IPv4-mapped IPv6 address is
/// unmapped first, and a malformed one reads as `invalid`, both as
/// `IpAddress` renders them on its own. An absent address reads as `?`.
fn format_endpoint(addr: Option<&IpAddress>, port: u32) -> String {
    let Some(addr) = addr else {
        return format!("?:{port}");
    };

    match IpAddr::try_from(addr).map(|addr| addr.to_canonical()) {
        Ok(IpAddr::V4(v4)) => format!("{v4}:{port}"),
        Ok(IpAddr::V6(v6)) => format!("[{v6}]:{port}"),
        Err(..) => format!("invalid:{port}"),
    }
}

/// Format IANA protocol number as a human-readable name.
/// See: https://www.iana.org/assignments/protocol-numbers/protocol-numbers.xhtml
fn format_proto(proto: u32) -> String {
    match proto {
        1 => "ICMP".into(),
        4 => "IPv4".into(),
        6 => "TCP".into(),
        17 => "UDP".into(),
        41 => "IPv6".into(),
        47 => "GRE".into(),
        58 => "ICMPv6".into(),
        132 => "SCTP".into(),
        _ => proto.to_string(),
    }
}

/// Decoded TCP flags for a single direction (4-bit nibble).
///
/// Bit layout (from [`lib/fwstate/types.h`]):
///   - 0x01 = FIN
///   - 0x02 = SYN
///   - 0x04 = RST
///   - 0x08 = ACK
struct TcpNibble(u8);

const TCP_FLAG_TABLE: [(u8, char); 4] = [(0x08, 'A'), (0x02, 'S'), (0x04, 'R'), (0x01, 'F')];

impl fmt::Display for TcpNibble {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        for (mask, ch) in TCP_FLAG_TABLE {
            if self.0 & mask != 0 {
                write!(f, "{ch}")?;
            } else {
                f.write_str("-")?;
            }
        }
        Ok(())
    }
}

/// Firewall state flags byte containing src (lower nibble) and dst
/// (upper nibble) TCP flag sets.
///
/// The raw byte is stored in `fw_state_value.flags` and transmitted
/// via protobuf as `FwStateValue.flags`.
/// See `struct fw_state_flags` (from `lib/fwstate/types.h`)
struct FwStateFlags(u32);

impl FwStateFlags {
    fn src(&self) -> TcpNibble {
        TcpNibble((self.0 & 0x0f) as u8)
    }

    fn dst(&self) -> TcpNibble {
        TcpNibble(((self.0 >> 4) & 0x0f) as u8)
    }
}

impl fmt::Display for FwStateFlags {
    fn fmt(&self, f: &mut fmt::Formatter<'_>) -> fmt::Result {
        write!(f, "{}|{}", self.src(), self.dst())
    }
}

fn print_entries_header() {
    println!(
        "{:<6} {:<48} {:<48} {:<8} {:<9} {:<14} {:<14} {:>12} {:>12} {:<3} {:<5}",
        "IDX", "SRC", "DST", "PROTO", "FLAGS S|D", "AGE", "IDLE", "FWD PKTS", "BWD PKTS", "EXT", "EXPRD"
    );
}

/// Prints one entry, its age and idle time counted to `now`.
fn print_entry(entry: &fwstatemappb::FwStateEntry, now: SystemTime) {
    let (src, dst, proto) = match &entry.key {
        Some(key) => (
            format_endpoint(key.src_addr.as_ref(), key.src_port),
            format_endpoint(key.dst_addr.as_ref(), key.dst_port),
            key.proto,
        ),
        None => (format_endpoint(None, 0), format_endpoint(None, 0), 0),
    };

    let value = entry.value.unwrap_or_default();

    println!(
        "{:<6} {:<48} {:<48} {:<8} {:<9} {:<14} {:<14} {:>12} {:>12} {:<3} {:<5}",
        entry.idx,
        src,
        dst,
        format_proto(proto),
        FwStateFlags(value.flags),
        format_age_ns(value.created_at, now),
        format_age_ns(value.updated_at, now),
        value.packets_forward,
        value.packets_backward,
        if value.external { "yes" } else { "no" },
        if entry.expired { "yes" } else { "no" },
    );
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.action();
    let mut service = Service::connect_for(&cmd.globals.connection, action, SERVICE_NAME, client).await?;

    match cmd.mode {
        ModeCmd::List => map_list(&mut service, args::ListCmd).await,
        ModeCmd::Create(cmd) => map_create(&mut service, cmd).await,
        ModeCmd::Delete(cmd) => map_delete(&mut service, cmd).await,
        ModeCmd::Stats(cmd) => map_stats(&mut service, cmd).await,
        ModeCmd::Entries(cmd) => map_entries(&mut service, cmd).await,
        ModeCmd::InsertLayer(cmd) => map_insert_layer(&mut service, cmd).await,
    }
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

fn map_candidates() -> Vec<CompletionCandidate> {
    completion::candidates(Cmd::command, client, async move |mut client| {
        Ok(client.list_maps(ListMapsRequest {}).await?.into_inner().maps)
    })
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_parse_stash_size_accepts_suffixes_and_plain_bytes() {
        assert_eq!(Ok(4096), args::parse_stash_size("4KiB"));
        assert_eq!(Ok(1 << 20), args::parse_stash_size("1MiB"));
        assert_eq!(Ok(0), args::parse_stash_size("0"));
        assert_eq!(Ok(62), args::parse_stash_size("62"));
    }

    #[test]
    fn test_parse_stash_size_rejects_garbage() {
        assert!(args::parse_stash_size("lots").is_err());
    }

    #[test]
    fn format_endpoint_brackets_ipv6_only() {
        let v4: IpAddress = "192.0.2.10".parse().unwrap();
        let v6: IpAddress = "2001:db8::2".parse().unwrap();

        assert_eq!("192.0.2.10:10000", format_endpoint(Some(&v4), 10000));
        assert_eq!("[2001:db8::2]:80", format_endpoint(Some(&v6), 80));
    }

    #[test]
    fn format_endpoint_leaves_ipv4_mapped_bare() {
        let mapped: IpAddress = "::ffff:192.0.2.10".parse().unwrap();

        assert_eq!("192.0.2.10:80", format_endpoint(Some(&mapped), 80));
    }

    #[test]
    fn format_endpoint_renders_absent_and_malformed() {
        let malformed = IpAddress { addr: vec![0u8; 5] };

        assert_eq!("?:0", format_endpoint(None, 0));
        assert_eq!("invalid:80", format_endpoint(Some(&malformed), 80));
    }

    #[test]
    fn test_format_deadline_future_passed_and_unset() {
        let now = UNIX_EPOCH + Duration::from_secs(1_700_000_000);
        let ahead = 1_700_000_090_500_000_000;
        let behind = 1_699_999_990_000_000_000;

        assert_eq!("2023-11-14T22:14:50Z (in 1m 30s)", format_deadline(ahead, now));
        assert_eq!("2023-11-14T22:13:10Z (passed)", format_deadline(behind, now));
        assert_eq!("-", format_deadline(0, now));
        assert_eq!(
            "2023-11-17T01:17:25Z (in 2days 3h)",
            format_deadline(1_700_183_845_000_000_000, now)
        );
    }

    #[test]
    fn test_format_age_ns_elapsed_and_unset() {
        let now = UNIX_EPOCH + Duration::from_secs(1_700_000_000);

        assert_eq!("42s", format_age_ns(1_699_999_958_900_000_000, now));
        assert_eq!("-", format_age_ns(0, now));
    }

    #[test]
    fn kind_follows_the_argument_and_the_wire() {
        assert_eq!(Kind::V4, kind_from_arg(args::MapKind::V4));
        assert_eq!(Kind::V6, kind_from_arg(args::MapKind::V6));
        assert_eq!(Kind::Nat64, kind_from_arg(args::MapKind::Nat64));
        assert_eq!("nat64", kind_name(Kind::Nat64));
    }

    #[test]
    fn stats_block_starts_with_the_index_and_leaves_an_empty_note_out() {
        let block = stats_block(&fwstatemappb::MapStats {
            index_size: 1024,
            ..Default::default()
        });

        assert_eq!(("index size".to_owned(), vec!["1024".to_owned()]), block.entries()[0]);
        assert!(block.entries().iter().all(|(key, _)| key != "note"));
    }
}
