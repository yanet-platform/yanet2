use core::{
    fmt::{self, Display, Formatter},
    net::IpAddr,
};
use std::collections::HashMap;

use colored::Colorize;
use flatbuffers::{ForwardsUOffset, Vector};
use netip::{Contiguous, IpNetwork};
use tabled::Tabled;
use ync::output;

use crate::{fb, net};

type Routes<'a> = Vector<'a, ForwardsUOffset<fb::Route<'a>>>;

pub fn show_routes(routes: Routes<'_>, name: &str) {
    if routes.is_empty() {
        output::empty(format_args!("No routes found for '{}'.", name));
        return;
    }

    let mut entries: Vec<RouteEntry> = routes.iter().map(RouteEntry::from).collect();
    entries.sort_by(|a, b| a.prefix.0.cmp(&b.prefix.0));
    annotate_ecmp_groups(&mut entries);
    print_route_table(entries);
}

pub fn lookup_route(routes: Routes<'_>, addr: IpAddr) {
    if routes.is_empty() {
        output::empty(format_args!("No routes found for {}.", addr));
        return;
    }

    let mut entries: Vec<RouteEntry> = routes.iter().map(RouteEntry::from).collect();
    annotate_ecmp_groups(&mut entries);
    print_route_table(entries);
}

pub fn count_mpls_routes(response: fb::CountMPLSRoutesResponse<'_>) {
    print!("{}", format_mpls_count(response));
}

/// Formats the size of an MPLS RIB, one line per figure and source.
fn format_mpls_count(response: fb::CountMPLSRoutesResponse<'_>) -> String {
    let mut text = format!(
        "Prefixes:  {}\nPublished: {}\nRoutes:\n",
        response.prefixes(),
        response.published()
    );
    for source in response.sources().unwrap_or_default() {
        text.push_str(&format!("  {:<8} {}\n", source.source().as_str(), source.routes()));
    }
    text
}

pub fn lookup_mpls_route(routes: Vector<'_, ForwardsUOffset<fb::MPLSRoute<'_>>>, addr: IpAddr) {
    if routes.is_empty() {
        output::empty(format_args!("No MPLS routes found for {}.", addr));
        return;
    }

    let mut entries: Vec<MplsRouteEntry> = routes.iter().map(MplsRouteEntry::from).collect();
    annotate_ecmp(&mut entries, |entry| &mut entry.prefix);
    ync::display::print_table_from_entries(entries);
}

impl Display for fb::LargeCommunity {
    fn fmt(&self, f: &mut Formatter) -> Result<(), fmt::Error> {
        write!(
            f,
            "{}:{}:{}",
            self.global_administrator(),
            self.local_data_part1(),
            self.local_data_part2()
        )
    }
}

/// Keeps malformed wire prefixes distinct while ordering parsed values first.
///
/// Malformed identity retains the debug representation of the original
/// optional wire value and orders it lexicographically.
#[derive(Debug, Clone, PartialEq, Eq, PartialOrd, Ord, Hash)]
pub enum PrefixValue {
    Parsed(Contiguous<IpNetwork>),
    Malformed(String),
}

impl From<Option<net::IPPrefix<'_>>> for PrefixValue {
    fn from(prefix: Option<net::IPPrefix<'_>>) -> Self {
        match prefix.map(Contiguous::<IpNetwork>::try_from) {
            Some(Ok(network)) => Self::Parsed(network),
            _ => Self::Malformed(format!("{prefix:?}")),
        }
    }
}

impl Display for PrefixValue {
    fn fmt(&self, f: &mut Formatter) -> Result<(), fmt::Error> {
        match self {
            Self::Parsed(prefix) => write!(f, "{prefix}"),
            Self::Malformed(_) => f.write_str("invalid"),
        }
    }
}

/// Best-route and ECMP hints do not affect prefix identity or ordering.
///
/// The initial group width is one; annotation counts best routes sharing
/// the same prefix.
#[derive(Debug)]
pub struct Prefix(pub PrefixValue, pub bool, pub usize);

impl Display for Prefix {
    fn fmt(&self, f: &mut Formatter) -> Result<(), fmt::Error> {
        let Prefix(prefix, is_best, ecmp_size) = self;
        let s = prefix.to_string();

        if output::is_colored() {
            if *is_best {
                if *ecmp_size > 1 {
                    write!(f, "{} {}", s, "⇉".green())
                } else {
                    write!(f, "{s}")
                }
            } else {
                write!(f, "{}", output::paint_dim(&s))
            }
        } else if *is_best && *ecmp_size > 1 {
            write!(f, "{s} ⇉")
        } else {
            write!(f, "{s}")
        }
    }
}

impl PartialOrd for Prefix {
    fn partial_cmp(&self, other: &Self) -> Option<core::cmp::Ordering> {
        Some(self.cmp(other))
    }
}

impl Ord for Prefix {
    fn cmp(&self, other: &Self) -> core::cmp::Ordering {
        self.0.cmp(&other.0)
    }
}

impl PartialEq for Prefix {
    fn eq(&self, other: &Self) -> bool {
        self.0 == other.0
    }
}

impl Eq for Prefix {}

#[derive(Debug, Tabled)]
pub struct RouteEntry {
    #[tabled(rename = "Prefix")]
    pub prefix: Prefix,
    #[tabled(rename = "Next Hop")]
    pub next_hop: String,
    #[tabled(rename = "Peer")]
    pub peer: String,
    #[tabled(rename = "Source")]
    pub source: &'static str,
    #[tabled(rename = "Peer AS")]
    pub peer_as: u32,
    #[tabled(rename = "Origin")]
    pub origin_as: u32,
    #[tabled(rename = "Pref")]
    pub pref: u32,
    #[tabled(rename = "MED")]
    pub med: u32,
    #[tabled(rename = "Global ID")]
    pub global_id: u32,
    #[tabled(rename = "Ifindex")]
    pub ifindex: u32,
    #[tabled(rename = "Communities")]
    pub communities: String,
}

impl From<fb::Route<'_>> for RouteEntry {
    fn from(route: fb::Route<'_>) -> Self {
        let communities = route
            .large_communities()
            .unwrap_or_default()
            .iter()
            .map(ToString::to_string)
            .collect::<Vec<_>>()
            .join(" ");
        Self {
            prefix: Prefix(route.prefix().into(), route.is_best(), 1),
            next_hop: route.next_hop().map(|hop| hop.to_string()).unwrap_or_default(),
            peer: route.peer().map(|peer| peer.to_string()).unwrap_or_default(),
            source: route.source().as_str(),
            peer_as: route.peer_as(),
            origin_as: route.origin_as(),
            pref: route.pref(),
            med: route.med(),
            global_id: route.global_id(),
            ifindex: route.ifindex(),
            communities,
        }
    }
}

/// A row of the MPLS RIB.
#[derive(Debug, Tabled)]
pub struct MplsRouteEntry {
    #[tabled(rename = "Prefix")]
    pub prefix: Prefix,
    #[tabled(rename = "Next Hop")]
    pub next_hop: String,
    #[tabled(rename = "Labels")]
    pub labels: String,
    #[tabled(rename = "Weight")]
    pub weight: u64,
    #[tabled(rename = "RD")]
    pub route_distinguisher: u64,
    #[tabled(rename = "Peer")]
    pub peer: String,
    #[tabled(rename = "Source")]
    pub source: &'static str,
    #[tabled(rename = "Pref")]
    pub pref: u32,
    #[tabled(rename = "MED")]
    pub med: u32,
    #[tabled(rename = "Global ID")]
    pub global_id: u32,
}

impl From<fb::MPLSRoute<'_>> for MplsRouteEntry {
    fn from(mpls_route: fb::MPLSRoute<'_>) -> Self {
        let route = mpls_route.route();
        let labels = route
            .and_then(|path| path.mpls_label_stack())
            .unwrap_or_default()
            .iter()
            .map(|label| label.to_string())
            .collect::<Vec<_>>()
            .join(" ");
        let prefix = route.and_then(|path| path.prefix());
        Self {
            prefix: Prefix(prefix.into(), route.is_some_and(|path| path.is_best()), 1),
            next_hop: route
                .and_then(|path| path.next_hop())
                .map(|hop| hop.to_string())
                .unwrap_or_default(),
            labels,
            weight: mpls_route.weight(),
            route_distinguisher: route.map(|path| path.route_distinguisher()).unwrap_or_default(),
            peer: route
                .and_then(|path| path.peer())
                .map(|peer| peer.to_string())
                .unwrap_or_default(),
            source: route.map(|path| path.source()).unwrap_or_default().as_str(),
            pref: route.map(|path| path.pref()).unwrap_or_default(),
            med: route.map(|path| path.med()).unwrap_or_default(),
            global_id: route.map(|path| path.global_id()).unwrap_or_default(),
        }
    }
}

/// Best routes with the same prefix share one ECMP width across sources.
///
/// Non-best entries keep their initial width of one. A single best route
/// also remains unmarked.
fn annotate_ecmp_groups(entries: &mut [RouteEntry]) {
    annotate_ecmp(entries, |entry| &mut entry.prefix);
}

/// Sets the ECMP width of the best entries.
fn annotate_ecmp<T>(entries: &mut [T], prefix_of: fn(&mut T) -> &mut Prefix) {
    let mut best_counts: HashMap<PrefixValue, usize> = HashMap::new();

    for entry in entries.iter_mut() {
        let prefix = prefix_of(entry);
        if prefix.1 {
            *best_counts.entry(prefix.0.clone()).or_insert(0) += 1;
        }
    }

    for entry in entries.iter_mut() {
        let prefix = prefix_of(entry);
        if prefix.1 {
            prefix.2 = best_counts.get(&prefix.0).copied().unwrap_or(1);
        }
    }
}

fn print_route_table(entries: Vec<RouteEntry>) {
    ync::display::print_table_from_entries(entries);
}

#[cfg(test)]
mod test {
    use core::assert_matches;

    use flatbuffers::FlatBufferBuilder;

    use super::*;

    /// Creates a minimal row with zero metrics, identifiers set to one and an
    /// initial ECMP width of one.
    fn entry_with(prefix: PrefixValue, source: &'static str, is_best: bool) -> RouteEntry {
        RouteEntry {
            prefix: Prefix(prefix, is_best, 1),
            next_hop: String::new(),
            peer: String::new(),
            source,
            peer_as: 0,
            origin_as: 0,
            pref: 0,
            med: 0,
            global_id: 1,
            ifindex: 1,
            communities: String::new(),
        }
    }

    /// Creates a row from a valid CIDR prefix and an initial ECMP width of one.
    fn make_entry(prefix_str: &str, source: &'static str, is_best: bool) -> RouteEntry {
        let prefix = Contiguous::<IpNetwork>::parse(prefix_str).expect("must be valid prefix");
        entry_with(PrefixValue::Parsed(prefix), source, is_best)
    }

    /// Creates a row whose malformed identity is the supplied raw string.
    fn make_malformed_entry(prefix_str: &str, source: &'static str, is_best: bool) -> RouteEntry {
        entry_with(PrefixValue::Malformed(prefix_str.to_string()), source, is_best)
    }

    fn malformed_entry(args: Option<net::IPPrefixArgs<'_>>) -> RouteEntry {
        let mut builder = FlatBufferBuilder::new();
        let prefix = args.map(|network| net::IPPrefix::create(&mut builder, &network));
        let root = fb::Route::create(
            &mut builder,
            &fb::RouteArgs {
                prefix,
                is_best: true,
                ..Default::default()
            },
        );
        builder.finish(root, None);
        RouteEntry::from(flatbuffers::root::<fb::Route<'_>>(builder.finished_data()).unwrap())
    }

    #[test]
    fn test_route_entry_from_malformed_prefix_does_not_panic() {
        let v4 = net::IPv4Prefix::new(&net::IPv4Address::new(0x0a000000), 33);
        let v6 = net::IPv6Prefix::new(&net::IPv6Address::new(0, 0), 64);
        for prefix in [
            None,
            Some(net::IPPrefixArgs::default()),
            Some(net::IPPrefixArgs { v4: Some(&v4), v6: Some(&v6) }),
            Some(net::IPPrefixArgs { v4: Some(&v4), v6: None }),
        ] {
            let entry = malformed_entry(prefix);
            assert_matches!(entry.prefix.0, PrefixValue::Malformed(..));
            assert_eq!("invalid", entry.prefix.0.to_string());
        }
    }

    #[test]
    fn test_route_entry_malformed_prefixes_stay_distinct() {
        let entry_of = |addr: u32| {
            let v4 = net::IPv4Prefix::new(&net::IPv4Address::new(addr), 33);
            malformed_entry(Some(net::IPPrefixArgs { v4: Some(&v4), v6: None }))
        };

        assert_ne!(entry_of(1).prefix.0, entry_of(2).prefix.0);
    }

    /// Verifies that non-best routes do not increase a prefix's ECMP width.
    #[test]
    fn test_annotate_ecmp_groups_marks_multi_best_prefixes() {
        let mut entries = vec![
            make_entry("10.0.0.0/8", "static", true),
            make_entry("10.0.0.0/8", "static", true),
            make_entry("192.168.0.0/24", "static", true),
            make_entry("192.168.0.0/24", "static", false),
            make_entry("172.16.0.0/12", "static", true),
        ];

        annotate_ecmp_groups(&mut entries);

        assert_eq!(2, entries[0].prefix.2);
        assert_eq!(2, entries[1].prefix.2);
        assert_eq!(1, entries[2].prefix.2);
        assert_eq!(1, entries[3].prefix.2);
        assert_eq!(1, entries[4].prefix.2);
    }

    #[test]
    fn test_annotate_ecmp_groups_different_sources_are_grouped() {
        let mut entries = vec![
            make_entry("10.0.0.0/8", "static", true),
            make_entry("10.0.0.0/8", "bird", true),
        ];

        annotate_ecmp_groups(&mut entries);

        assert_eq!(2, entries[0].prefix.2);
        assert_eq!(2, entries[1].prefix.2);
    }

    #[test]
    fn test_annotate_ecmp_groups_same_source_grouped() {
        let mut entries = vec![
            make_entry("10.0.0.0/8", "bird", true),
            make_entry("10.0.0.0/8", "bird", true),
        ];

        annotate_ecmp_groups(&mut entries);

        assert_eq!(2, entries[0].prefix.2);
        assert_eq!(2, entries[1].prefix.2);
    }

    #[test]
    fn test_format_mpls_count_lists_each_source() {
        let mut builder = FlatBufferBuilder::new();
        let sources = builder.create_vector(&[
            fb::MPLSSourceCount::new(fb::RouteSourceID::ROUTE_SOURCE_ID_STATIC, 1),
            fb::MPLSSourceCount::new(fb::RouteSourceID::ROUTE_SOURCE_ID_BIRD, 4),
        ]);
        let root = fb::CountMPLSRoutesResponse::create(
            &mut builder,
            &fb::CountMPLSRoutesResponseArgs {
                prefixes: 2,
                published: 3,
                sources: Some(sources),
            },
        );
        builder.finish(root, None);
        let response = flatbuffers::root::<fb::CountMPLSRoutesResponse<'_>>(builder.finished_data()).unwrap();
        let data = serde_json::to_value(response).unwrap();
        assert_eq!(data["sources"][0]["source"], "static");
        assert_eq!(data["sources"][1]["source"], "bird");

        assert_eq!(
            "Prefixes:  2\nPublished: 3\nRoutes:\n  static   1\n  bird     4\n",
            format_mpls_count(response)
        );
    }

    #[test]
    fn test_mpls_route_entry_joins_label_stack() {
        let mut builder = FlatBufferBuilder::new();
        let labels = builder.create_vector(&[100u32, 200]);
        let route = fb::Route::create(
            &mut builder,
            &fb::RouteArgs {
                mpls_label_stack: Some(labels),
                route_distinguisher: 7,
                ..Default::default()
            },
        );
        let root = fb::MPLSRoute::create(&mut builder, &fb::MPLSRouteArgs { route: Some(route), weight: 5 });
        builder.finish(root, None);
        let entry = MplsRouteEntry::from(flatbuffers::root::<fb::MPLSRoute<'_>>(builder.finished_data()).unwrap());

        assert_eq!("100 200", entry.labels);
        assert_eq!(7, entry.route_distinguisher);
        assert_eq!(5, entry.weight);
    }

    #[test]
    fn test_route_data_preserves_mapped_ip_and_source_name() {
        let mut builder = FlatBufferBuilder::new();
        let prefix = crate::pack_prefix(&mut builder, Contiguous::<IpNetwork>::parse("2001:db8::/32").unwrap());
        let hop = crate::pack_address(&mut builder, "::ffff:192.0.2.7".parse().unwrap());
        let communities = builder.create_vector(&[fb::LargeCommunity::new(64512, 8, 9)]);
        let root = fb::Route::create(
            &mut builder,
            &fb::RouteArgs {
                prefix: Some(prefix),
                next_hop: Some(hop),
                source: fb::RouteSourceID::ROUTE_SOURCE_ID_BIRD,
                large_communities: Some(communities),
                ..Default::default()
            },
        );
        builder.finish(root, None);
        let route = flatbuffers::root::<fb::Route<'_>>(builder.finished_data()).unwrap();
        let data = serde_json::to_value(route).unwrap();
        assert_eq!(data["prefix"], "2001:db8::/32");
        assert_eq!(data["next_hop"], "::ffff:192.0.2.7");
        assert_eq!(data["source"], "bird");
        assert_eq!(data["large_communities"][0]["global_administrator"], 64512);
        assert_eq!(data["mpls_label_stack"], serde_json::json!([]));
        let entry = RouteEntry::from(route);
        assert_eq!(entry.next_hop, "192.0.2.7");
        assert_eq!(entry.communities, "64512:8:9");
    }

    #[test]
    fn test_annotate_ecmp_groups_keeps_distinct_malformed_prefixes_apart() {
        let mut entries = vec![
            make_malformed_entry("garbage-a", "static", true),
            make_malformed_entry("garbage-b", "static", true),
            make_malformed_entry("garbage-a", "static", true),
        ];

        annotate_ecmp_groups(&mut entries);

        assert_eq!(2, entries[0].prefix.2);
        assert_eq!(1, entries[1].prefix.2);
        assert_eq!(2, entries[2].prefix.2);
    }
}
