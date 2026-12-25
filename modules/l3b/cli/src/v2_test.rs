//! Wire-shape tests of the v2 command surface.
//!
//! They pin the request the CLI builds from a document, so a change to a field
//! name or an enum mapping fails here instead of at the first real call.

use prost::Message;

use super::v2::{
    AcceptedReal, EncapsulationDocument, ListCmd, ListVirtualServicesCmd, ModuleConfigDocument, ModuleConfigStatusCmd,
    SchedulerDocument, ServiceExport, ServiceStatusCmd, SessionsCmd, SnapshotChain, StateTargetsDocument,
    TransportDocument, V2Cmd, VirtualServiceDocument, VirtualServiceStatusCmd, VsExport, WeightTargetsDocument,
    address_text, cleanup_text, comment_text, continuation, cursor, decode_bytes, encode_bytes, inventory,
    inventory_hint, inventory_rows, list_hint, list_module_configs_request, list_services_request,
    list_virtual_services_request, module_config_status_request, name_identity, page_object, parent_filter, port_text,
    publication_status, read_document, request_identity, request_name, retained_cleanup, runtime_text,
    service_status_request, session_clock, session_hint, session_page_identity, session_record_identity, session_row,
    session_row_text, session_rows, sessions, sessions_request, status_continuation, status_hint,
    virtual_service_status, virtual_service_status_request,
};
use crate::{document, l3bpb_v2 as pb};

#[test]
fn test_mutation_receipt_requires_both_bounded_identities() {
    init_output();
    let receipt = |incarnation, token| {
        Some(pb::AcceptedVersion {
            incarnation: vec![1; incarnation],
            token: vec![2; token],
        })
    };
    for version in [None, receipt(0, 1), receipt(1, 0), receipt(257, 1), receipt(1, 257)] {
        let error = super::v2::accepted("create", version).unwrap_err();
        assert_eq!(tonic::Code::DataLoss, error.code());
        assert!(error.message().contains("may have applied"));
    }
    for version in [receipt(1, 256), receipt(256, 1)] {
        super::v2::accepted("create", version).unwrap();
    }
}

/// Installs the process output backend for the tests that render successfully.
///
/// `ync::init` panics on a second call and libtest runs tests concurrently, so
/// a shared `Once` replaces a run order that no test controls.
fn init_output() {
    static ONCE: std::sync::Once = std::sync::Once::new();
    ONCE.call_once(|| ync::init(0, ync::output::CommonFormat::Json));
}

/// Minimal accepted virtual service document.
const SERVICE: &str = "\
key:
  vip: 192.0.2.10
  protocol: tcp
  port: 80
parent:
  name: parent
  incarnation: Cgs=
reals:
  members:
    - destination: 10.0.0.1
      port: 8080
      initial_weight: 100
      metadata: first
session_timeouts:
  tcp: 60000
scheduler: wlc
encapsulation: ipip
metadata: fixture
max_session_slots: 65536
";

#[test]
fn test_service_document_maps_the_writable_block() {
    let parsed = document::parse::<VirtualServiceDocument>(SERVICE).unwrap();

    let message = parsed.into_message("vs-a").unwrap();

    assert_eq!(message.name, "vs-a");
    let key = message.key.unwrap();
    assert_eq!(key.vip, vec![192, 0, 2, 10]);
    assert_eq!(key.protocol, Some(1));
    assert_eq!(key.port, Some(80));
    assert_eq!(message.parent.unwrap().incarnation, vec![0x0a, 0x0b]);

    let reals = message.reals.unwrap().members;
    assert_eq!(reals.len(), 1);
    assert_eq!(reals[0].key.as_ref().unwrap().destination_address, vec![10, 0, 0, 1]);
    assert_eq!(reals[0].key.as_ref().unwrap().port, Some(8080));
    assert_eq!(reals[0].initial_weight, Some(100));
    assert_eq!(Some("first"), reals[0].metadata.as_deref());

    let timeouts = message.session_timeouts.unwrap();
    assert_eq!(timeouts.tcp, Some(60000));
    assert_eq!(timeouts.udp, None);
    assert_eq!(message.scheduler, Some(3));
    assert_eq!(message.encapsulation, Some(1));
    assert_eq!(message.max_session_slots, Some(65536));
}

#[test]
fn test_service_document_keeps_absent_optionals_absent() {
    let minimal = "\
key:
  vip: 2001:db8::1
parent: {name: parent, incarnation: Cg==}
reals: {}
session_timeouts: {}
";
    let omitted = minimal.replace("reals: {}\n", "");
    assert!(document::parse::<VirtualServiceDocument>(&omitted).is_err());
    let parsed = document::parse::<VirtualServiceDocument>(minimal).unwrap();
    let message = parsed.into_message("vs-b").unwrap();

    assert_eq!(message.key.unwrap().vip.len(), 16);
    assert_eq!(message.scheduler, None);
    assert_eq!(message.encapsulation, None);
    assert_eq!(message.source_base_ipv4, None);
    assert_eq!(message.max_session_slots, None);
    assert!(message.reals.unwrap().members.is_empty());
}

#[test]
fn test_service_document_rejects_unknown_field_in_strict_mode() {
    let extended = format!("{SERVICE}future: VALUE");
    let error = document::parse::<VirtualServiceDocument>(&extended).unwrap_err();
    assert!(error.contains("future"), "{error}");
}

#[test]
fn test_service_document_rejects_invalid_yaml_and_addresses() {
    for input in [
        format!("{SERVICE}scheduler: wlc"),
        SERVICE.replace("port: 80", "port: 80\n  port: 81"),
        SERVICE.replace("vip: 192.0.2.10", "vip: invalid"),
        SERVICE.replace("destination: 10.0.0.1", "destination: 10.0.0.999"),
        SERVICE.replace("  vip: 192.0.2.10\n", ""),
        SERVICE.replace("port: 80", "port: 0x50"),
        SERVICE.replace("port: 80", "port: 4294967296"),
        SERVICE.replace("metadata: first", "metadata: !custom first"),
        SERVICE.replace("metadata: first", "metadata: *value"),
        format!("{SERVICE}---\nkey: {{}}"),
    ] {
        assert!(document::parse::<VirtualServiceDocument>(&input).is_err(), "{input}");
    }
}

#[test]
fn test_unknown_member_field_reports_path_without_value() {
    let input = SERVICE.replace("metadata: first", "future: secret");
    let error = document::parse::<VirtualServiceDocument>(&input).unwrap_err();
    assert!(error.contains("reals.members[0].future"), "{error}");
    assert!(!error.contains("secret"));
    let second = SERVICE.replace(
        "metadata: first",
        "metadata: first\n    - destination: 10.0.0.2\n      future: 0x10",
    );
    let error = document::parse::<VirtualServiceDocument>(&second).unwrap_err();
    assert!(error.contains("reals.members[1].future"), "{error}");
}

#[test]
fn test_unknown_field_paths_are_bounded_and_escaped() {
    for key in [r#""line\nkey\u001b""#.to_string(), "x".repeat(512)] {
        let input = format!("{SERVICE}{key}: secret-value");
        let error = document::parse::<VirtualServiceDocument>(&input).unwrap_err();
        let path = error.strip_prefix("unknown field ").unwrap();
        assert!(path.is_ascii() && !path.chars().any(char::is_control));
        assert!(!error.contains("secret-value"));
        if key.len() > 256 {
            assert_eq!(path.len(), 259);
            assert!(path.ends_with("..."));
        } else {
            assert!(path.contains("line"));
        }
    }
}

#[test]
fn test_unknown_fields_preserve_yaml_syntax_checks() {
    let parse = |extra: &str| document::parse::<VirtualServiceDocument>(&format!("{SERVICE}{extra}")).unwrap_err();
    let alias = SERVICE
        .replace("metadata: first", "metadata: &label first")
        .replace("metadata: fixture", "metadata: *label");
    assert!(
        document::parse::<VirtualServiceDocument>(&alias)
            .unwrap_err()
            .contains("aliases")
    );
    for keys in [
        r#"key: a, "k\u0065y": b"#,
        "1: a, 0x1: b",
        "true: a, True: b",
        "null: a, ~: b",
        "1.5: a, 1.50: b",
    ] {
        assert!(parse(&format!("future: {{{keys}}}")).contains("duplicate"), "{keys}");
    }
    assert!(parse("future: {1: a, '1': b}").contains("unknown field future"));
    assert!(parse("<<: {}").contains("merge"));
    for key in ["'<<'", "\"<<\"", "!!str <<", "! <<"] {
        assert!(parse(&format!("{key}: secret-value")).contains("unknown field"));
        assert!(parse(&format!("future: {{nested: [{{{key}: secret-value}}]}}")).contains("unknown field future"));
    }
    let prefix = format!("future: {}", "[".repeat(2048));
    let suffix = "]".repeat(2048);
    assert!(parse(&format!("{prefix}-1{suffix}")).contains("unknown field future"));
    assert!(parse(&format!("{prefix}{{key: 1, key: 2}}{suffix}")).contains("duplicate"));
}

#[test]
fn test_port_requires_unsigned_decimal() {
    for (scalar, expected) in [("null", None), ("0", Some(0)), ("!!int 80", Some(80))] {
        let input = SERVICE.replace("port: 80\n", &format!("port: {scalar}\n"));
        assert_eq!(
            document::parse::<VirtualServiceDocument>(&input).unwrap().key.port,
            expected
        );
    }
    for scalar in [
        "-1",
        "-0",
        "+1",
        "0o10",
        "0b10",
        "'1'",
        "\"1\"",
        "1.0",
        "1e0",
        "true",
        "[]",
        "{}",
        "!!str 1",
        "!!float 1",
        "!!int '1'",
        "!!int \"1\"",
        "! 0x10",
        "18446744073709551616",
        "01",
    ] {
        for field in ["port: 80\n", "port: 8080\n"] {
            let input = SERVICE.replace(field, &format!("port: {scalar}\n"));
            assert!(
                document::parse::<VirtualServiceDocument>(&input).is_err(),
                "{field}: {scalar}"
            );
        }
    }
}

#[test]
fn test_timeout_integer_fields() {
    for value in [0, u32::MAX] {
        let input = SERVICE.replace("tcp: 60000", &format!("{{tcp: {value}, tcp_established: {value}, tcp_syn: {value}, tcp_time_wait: {value}, udp: {value}, other: {value}}}"));
        let parsed = document::parse::<VirtualServiceDocument>(&input).unwrap();
        let timeouts = parsed.into_message("vs").unwrap().session_timeouts.unwrap();
        assert_eq!(
            [
                timeouts.tcp,
                timeouts.tcp_established,
                timeouts.tcp_syn,
                timeouts.tcp_time_wait,
                timeouts.udp,
                timeouts.other
            ],
            [Some(value); 6]
        );
    }
    for field in ["tcp", "tcp_established", "tcp_syn", "tcp_time_wait", "udp", "other"] {
        for scalar in ["!!str 1", "0x10", "4294967296", "-1"] {
            let input = SERVICE.replace("tcp: 60000", &format!("{field}: {scalar}"));
            let parsed = document::parse::<VirtualServiceDocument>(&input);
            assert!(parsed.is_err(), "{field}: {scalar}");
        }
    }
}

#[test]
fn test_collection_requires_explicit_clear() {
    let null = "key: {vip: 192.0.2.1}\nparent: {name: parent, incarnation: Cg==}\nreals: {members: null}\n";
    assert!(document::parse::<VirtualServiceDocument>(null).is_err());
    assert!(document::parse::<ModuleConfigDocument>("services: {members: null}").is_err());
    for invalid in [
        "null",
        "[]",
        "{empty: {}}",
        "{members: [null]}",
        "{members: null}",
        "{empty: null}",
        "{empty: []}",
        "{members: {}}",
        "{members: {items: []}}",
        "{members: {items: [null]}}",
        "{members: {items: null}}",
        "{members: {}, empty: {}}",
    ] {
        let service =
            format!("key: {{vip: 192.0.2.1}}\nparent: {{name: parent, incarnation: Cg==}}\nreals: {invalid}\n");
        core::assert_matches!(document::parse::<VirtualServiceDocument>(&service), Err(_));
        core::assert_matches!(
            document::parse::<ModuleConfigDocument>(&format!("services: {invalid}")),
            Err(_)
        );
    }
    for clear in ["{}", "{members: []}", "!!map {members: !!seq []}"] {
        let text = format!("services: {clear}");
        let config = document::parse::<ModuleConfigDocument>(&text).unwrap();
        assert!(
            config
                .into_message("edge")
                .unwrap()
                .services
                .unwrap()
                .members
                .is_empty()
        );
    }
}

#[test]
fn test_module_document_maps_bindings() {
    for old in ["bindings: []", "services: {}\nbindings: []"] {
        assert!(document::parse::<ModuleConfigDocument>(old).is_err());
    }
    let document = "\
services:
  members:
    - service: {name: vs-a, incarnation: Cgs=}
      membership_revision: AQ==
    - service: {name: vs-b, incarnation: DA==}
      membership_revision: AQ==
metadata: fixture
";
    let missing = document.replace("membership_revision: AQ==", "membership_revision: null");
    assert!(document::parse::<ModuleConfigDocument>(&missing).is_err());
    let parsed = document::parse::<ModuleConfigDocument>(document).unwrap();
    let message = parsed.into_message("module-a").unwrap();

    assert_eq!(message.name, "module-a");
    let members = message.services.unwrap().members;
    assert_eq!(members.len(), 2);
    assert_eq!(members[1].service.as_ref().unwrap().incarnation, vec![0x0c]);
    assert_eq!(Some("fixture"), message.metadata.as_deref());
}

#[test]
fn test_target_documents_map_real_references() {
    let state = "\
targets:
  - real: {destination: 10.0.0.1, port: 8080, incarnation: Cg==}
    enabled: false
";
    let invalid = state.replace("port: 8080", "port: !!str 1");
    assert!(document::parse::<StateTargetsDocument>(&invalid).is_err());
    let parsed = document::parse::<StateTargetsDocument>(state).unwrap();
    let target = &parsed.targets[0];
    assert!(!target.enabled);
    assert_eq!(target.real.destination.to_string(), "10.0.0.1");
    assert_eq!(target.real.port, Some(8080));
    assert_eq!(
        encode_bytes(&decode_bytes("incarnation", &target.real.incarnation).unwrap()),
        "Cg=="
    );

    let weight = "\
targets:
  - real: {destination: 10.0.0.1, incarnation: Cw==}
    weight: 0
";
    for invalid in [
        weight.replace("weight: 0", "weight: !!str 1"),
        weight.replace("incarnation:", "port: !!str 1, incarnation:"),
    ] {
        assert!(document::parse::<WeightTargetsDocument>(&invalid).is_err());
    }
    let parsed = document::parse::<WeightTargetsDocument>(weight).unwrap();
    assert_eq!(parsed.targets[0].weight, 0);
    assert_eq!(parsed.targets[0].real.port, None);
}

#[test]
fn test_base64_helpers_accept_the_protojson_variants() {
    assert_eq!(encode_bytes(&[0x00, 0xff]), "AP8=");
    assert_eq!(decode_bytes("token", "AP8=").unwrap(), vec![0x00, 0xff]);
    assert_eq!(decode_bytes("token", "AP8").unwrap(), vec![0x00, 0xff]);
    assert_eq!(decode_bytes("token", "-_8=").unwrap(), vec![0xfb, 0xff]);
    assert_eq!(decode_bytes("token", "").unwrap(), Vec::<u8>::new());

    assert!(decode_bytes("token", "!").unwrap_err().contains("base64"));
    assert!(decode_bytes("token", "A").unwrap_err().contains("base64"));
}

#[test]
fn test_document_enums_use_lowercase_names() {
    assert!(matches!(
        serde_yaml::from_str::<TransportDocument>("udp").unwrap(),
        TransportDocument::Udp
    ));
    assert!(matches!(
        serde_yaml::from_str::<SchedulerDocument>("hash").unwrap(),
        SchedulerDocument::Hash
    ));
    assert!(matches!(
        serde_yaml::from_str::<EncapsulationDocument>("gre").unwrap(),
        EncapsulationDocument::Gre
    ));
    assert!(serde_yaml::from_str::<TransportDocument>("sctp").is_err());
}

#[test]
fn test_virtual_service_enum_numbers_match_names() {
    let numeric = FULL_SERVICE
        .replace("protocol: udp", "protocol: 2")
        .replace("scheduler: wlc", "scheduler: 3")
        .replace("encapsulation: gre", "encapsulation: 2");
    let named = document::parse::<VirtualServiceDocument>(FULL_SERVICE).unwrap();
    let numbered = document::parse::<VirtualServiceDocument>(&numeric).unwrap();
    assert_eq!(named.into_message("vs").unwrap(), numbered.into_message("vs").unwrap());
}

#[test]
fn test_virtual_service_rejects_invalid_enum_numbers() {
    for name in [": udp", ": wlc", ": gre"] {
        for value in ["0", "99", "\"1\"", "1.0", "true"] {
            let input = FULL_SERVICE.replace(name, &format!(": {value}"));
            core::assert_matches!(document::parse::<VirtualServiceDocument>(&input), Err(_));
        }
    }
}

#[test]
fn test_string_tags_are_not_service_numbers() {
    for number in [
        "initial_weight: 100",
        "wlc_power: 7",
        "prefix_length: 64",
        "max_session_slots: 65536",
    ] {
        let (key, _) = number.split_once(':').unwrap();
        let input = FULL_SERVICE.replace(number, &format!("{key}: !!str 1"));
        assert!(document::parse::<VirtualServiceDocument>(&input).is_err(), "{key}");
    }
}

/// Writable block that exercises every field of the accepted export.
const FULL_SERVICE: &str = "\
key:
  vip: 2001:db8::1
  protocol: udp
  port: 53
parent:
  name: parent
  incarnation: Cgs=
reals:
  members:
    - destination: 10.0.0.1
      port: 8080
      initial_weight: 100
      metadata: first
    - destination: 2001:db8::2
session_timeouts:
  tcp: 1
  tcp_established: 2
  tcp_syn: 3
  tcp_time_wait: 4
  udp: 5
  other: 6
scheduler: wlc
ops: true
wlc_power: 7
source_base_ipv4: 192.0.2.1
source_base_ipv6: 2001:db8::3
source_override_ipv4: 192.0.2.2
source_template_ipv6:
  address: 2001:db8::4
  prefix_length: 64
encapsulation: gre
metadata: fixture
max_session_slots: 65536
";

/// The accepted identity every page of a fixture chain reports.
fn accepted() -> pb::AcceptedVersion {
    pb::AcceptedVersion {
        incarnation: vec![1, 2, 3],
        token: vec![4, 5],
    }
}

fn page(
    accepted: &pb::AcceptedVersion,
    total: u64,
    offset: u64,
    chunk: &[u8],
    complete: bool,
    next_cursor: &[u8],
) -> pb::SnapshotPage {
    pb::SnapshotPage {
        accepted: Some(accepted.clone()),
        encoding_version: 1,
        total_bytes: total,
        offset,
        chunk: chunk.to_vec(),
        complete,
        next_cursor: next_cursor.to_vec(),
    }
}

/// One page of a fixture export, cut in half.
fn vs_export() -> VsExport {
    let parsed = document::parse::<VirtualServiceDocument>(FULL_SERVICE).unwrap();
    VsExport {
        vs: Some(parsed.into_message("vs-a").unwrap()),
        actual_slots: 65536,
        real_state: vec![AcceptedReal {
            real: Some(pb::RealRef {
                key: Some(pb::RealKey {
                    destination_address: vec![10, 0, 0, 1],
                    port: Some(8080),
                }),
                incarnation: vec![0x0a],
            }),
            configured_weight: 100,
            admin_enabled: Some(true),
        }],
    }
}

/// A chain that already accepted its first page of bytes.
fn started(bytes: &[u8]) -> (SnapshotChain, pb::AcceptedVersion) {
    let identity = accepted();
    let cut = bytes.len() / 2;
    let mut chain = SnapshotChain::new();
    assert!(
        chain
            .push(page(&identity, bytes.len() as u64, 0, &bytes[..cut], false, &[0x01]))
            .unwrap()
    );
    (chain, identity)
}

#[test]
fn test_snapshot_chain_assembles_two_pages() {
    let export = vs_export();
    let bytes = export.encode_to_vec();
    let (mut chain, identity) = started(&bytes);
    let cut = bytes.len() / 2;

    assert_eq!(chain.next_cursor(), &[0x01]);
    assert!(
        !chain
            .push(page(
                &identity,
                bytes.len() as u64,
                cut as u64,
                &bytes[cut..],
                true,
                &[],
            ))
            .unwrap()
    );

    assert_eq!(chain.finish::<VsExport>("export").unwrap(), export);
    assert_eq!(chain.accepted().unwrap().token, identity.token);
}

#[test]
fn test_snapshot_chain_refuses_a_broken_chain() {
    let export = vs_export();
    let bytes = export.encode_to_vec();
    let cut = bytes.len() / 2;
    let total = bytes.len() as u64;

    type ChainCase = (&'static str, Box<dyn Fn(&mut pb::SnapshotPage)>, &'static str);
    let cases: &[ChainCase] = &[
        (
            "noncontiguous offset",
            Box::new(move |page| page.offset = cut as u64 + 1),
            "expected",
        ),
        (
            "another token",
            Box::new(|page| {
                page.accepted.as_mut().unwrap().token = vec![9];
            }),
            "identity changed",
        ),
        (
            "another incarnation",
            Box::new(|page| {
                page.accepted.as_mut().unwrap().incarnation = vec![9];
            }),
            "identity changed",
        ),
        (
            "an empty accepted incarnation",
            Box::new(|page| {
                page.accepted.as_mut().unwrap().incarnation = Vec::new();
            }),
            "empty accepted incarnation",
        ),
        (
            "an empty accepted token",
            Box::new(|page| {
                page.accepted.as_mut().unwrap().token = Vec::new();
            }),
            "empty accepted token",
        ),
        ("another version", Box::new(|page| page.encoding_version = 2), "version"),
        (
            "another total",
            Box::new(move |page| page.total_bytes = total + 1),
            "total changed",
        ),
        (
            "complete with a continuation",
            Box::new(|page| {
                page.complete = true;
                page.next_cursor = vec![0x02];
            }),
            "continuation",
        ),
        (
            "incomplete without a continuation",
            Box::new(|page| {
                page.complete = false;
                page.chunk.truncate(1);
                page.next_cursor = Vec::new();
            }),
            "no continuation",
        ),
        (
            "oversized continuation",
            Box::new(|page| {
                page.complete = false;
                page.chunk.truncate(1);
                page.next_cursor = vec![1; 1025];
            }),
            "exceeds 1024",
        ),
        (
            "chunk past the declared total",
            Box::new(move |page| {
                let length = page.chunk.len() + 1;
                page.chunk = vec![0x2a; length];
            }),
            "past the declared",
        ),
        (
            "incomplete at the declared total",
            Box::new(|page| {
                page.complete = false;
                page.next_cursor = vec![0x02];
            }),
            "without completing",
        ),
        (
            "incomplete without progress",
            Box::new(|page| {
                page.complete = false;
                page.chunk = Vec::new();
                page.next_cursor = vec![0x02];
            }),
            "no progress",
        ),
    ];

    for (name, mutate, want) in cases {
        let (mut chain, identity) = started(&bytes);
        let mut second = page(&identity, total, cut as u64, &bytes[cut..], true, &[]);
        mutate(&mut second);
        let error = match chain.push(second) {
            Ok(_) => panic!("{name}: accepted"),
            Err(error) => error,
        };
        assert!(error.contains(want), "{name}: {error}");
    }
}

#[test]
fn test_snapshot_chain_refuses_an_unsupported_export_budget() {
    let identity = accepted();
    let mut chain = SnapshotChain::new();
    let error = chain
        .push(page(&identity, (4 << 20) + 1, 0, &[], false, &[0x01]))
        .unwrap_err();
    assert!(error.contains("above"), "{error}");
    let mut larger = SnapshotChain::with_limit(8 << 20);
    assert!(
        larger
            .push(page(&identity, (4 << 20) + 1, 0, &[1], false, &[1]))
            .unwrap()
    );
    let mut smaller = SnapshotChain::with_limit(1);
    assert!(smaller.push(page(&identity, 2, 0, &[1], false, &[1])).is_err());
}

#[test]
fn test_snapshot_chain_bounds_the_page_count() {
    let identity = accepted();
    let total = 4u64 << 20;
    let mut chain = SnapshotChain::new();
    let mut error = None;

    for offset in 0..70_000u64 {
        let complete = offset == total;
        match chain.push(page(
            &identity,
            total,
            offset,
            &[0x2a],
            complete,
            if complete { &[] } else { &[0x01] },
        )) {
            Ok(_) => {}
            Err(reason) => {
                error = Some(reason);
                break;
            }
        }
    }

    assert!(error.unwrap().contains("pages"));
}

#[test]
fn test_snapshot_chain_refuses_a_noncanonical_payload() {
    // Two bodies in one chain read as one duplicated name field: last-wins on
    // decode and one field on re-encode.
    let out_of_order = [
        ServiceExport {
            name: "first".to_owned(),
            ..Default::default()
        }
        .encode_to_vec(),
        ServiceExport {
            name: "svc".to_owned(),
            ..Default::default()
        }
        .encode_to_vec(),
    ]
    .concat();

    let identity = accepted();
    let mut chain = SnapshotChain::new();
    assert!(
        !chain
            .push(page(&identity, out_of_order.len() as u64, 0, &out_of_order, true, &[],))
            .unwrap()
    );
    let error = chain.finish::<ServiceExport>("export").unwrap_err();
    assert!(error.contains("canonically"), "{error}");

    let mut unknown = ServiceExport {
        name: "svc".to_owned(),
        ..Default::default()
    }
    .encode_to_vec();
    unknown.extend_from_slice(&[0x50, 0x00]);

    // A duplicated field decodes last-wins and re-encodes once.
    let duplicated = [
        ServiceExport {
            name: "a".to_owned(),
            ..Default::default()
        }
        .encode_to_vec(),
        ServiceExport {
            name: "b".to_owned(),
            ..Default::default()
        }
        .encode_to_vec(),
    ]
    .concat();

    // The length prefix of the three-byte name is not minimal: 0x83 0x00.
    let mut nonminimal = vec![0x0a, 0x83, 0x00];
    nonminimal.extend_from_slice(b"svc");

    for (name, bytes) in [
        ("unknown field", unknown),
        ("duplicated field", duplicated),
        ("non-minimal varint", nonminimal),
    ] {
        let mut chain = SnapshotChain::new();
        assert!(
            !chain
                .push(page(&identity, bytes.len() as u64, 0, &bytes, true, &[]))
                .unwrap()
        );
        let error = chain.finish::<ServiceExport>("export").unwrap_err();
        assert!(error.contains("canonically"), "{name}: {error}");
    }
}

#[test]
fn test_comment_text_keeps_one_line() {
    assert_eq!(comment_text("a\nb\rc"), "a b c");
    assert_eq!(comment_text("plain"), "plain");
}

#[test]
fn test_virtual_service_descriptor_round_trips_through_update_input() {
    let parsed = document::parse::<VirtualServiceDocument>(FULL_SERVICE).unwrap();
    let message = parsed.into_message("vs-a").unwrap();

    let mut malformed = message.clone();
    malformed.reals = None;
    assert!(VirtualServiceDocument::from_message(malformed).is_err());

    let mut empty = message.clone();
    empty.reals.as_mut().unwrap().members.clear();
    for message in [message, empty] {
        let rebuilt = VirtualServiceDocument::from_message(message.clone()).unwrap();
        let yaml = serde_yaml::to_string(&rebuilt).unwrap();
        assert!(yaml.contains("incarnation: Cgs="), "{yaml}");
        assert_eq!(rebuilt.into_message("vs-a").unwrap(), message);

        let strict = document::parse::<VirtualServiceDocument>(&yaml).unwrap();
        assert_eq!(strict.into_message("vs-a").unwrap(), message);
    }
}

#[test]
fn test_module_config_descriptor_round_trips_through_update_input() {
    const DOCUMENT: &str = "\
services:
  members:
    - service: {name: a, incarnation: Cg==}
      membership_revision: AQ==
    - service: {name: b, incarnation: Cw==}
      membership_revision: AQ==
metadata: fixture
";
    let parsed = document::parse::<ModuleConfigDocument>(DOCUMENT).unwrap();
    let message = parsed.into_message("cfg").unwrap();

    let mut malformed = message.clone();
    malformed.services = None;
    assert!(ModuleConfigDocument::from_message(malformed).is_err());

    let mut empty = message.clone();
    empty.services.as_mut().unwrap().members.clear();
    for message in [message, empty] {
        let rebuilt = ModuleConfigDocument::from_message(message.clone()).unwrap();
        let yaml = serde_yaml::to_string(&rebuilt).unwrap();
        assert_eq!(rebuilt.into_message("cfg").unwrap(), message);

        let strict = document::parse::<ModuleConfigDocument>(&yaml).unwrap();
        assert_eq!(strict.into_message("cfg").unwrap(), message);
    }
}

#[test]
fn test_virtual_service_from_message_refuses_unknown_enum_values() {
    let parsed = document::parse::<VirtualServiceDocument>(FULL_SERVICE).unwrap();
    let mut message = parsed.into_message("vs-a").unwrap();
    message.scheduler = Some(99);
    let error = VirtualServiceDocument::from_message(message).unwrap_err();
    assert!(error.contains("scheduler"), "{error}");
}

#[test]
fn test_address_text_renders_host_addresses_as_text() {
    assert_eq!(address_text(&[10, 0, 0, 1]), "10.0.0.1");
    assert_eq!(
        address_text(&[0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1]),
        "2001:db8::1"
    );
    // A value that is not a host address keeps its bytes visible.
    assert_eq!(address_text(&[1, 2, 3]), "AQID");
}

#[test]
fn test_v2_surface_groups_operations_under_their_object() {
    use clap::Parser;

    let cases: &[(&[&str], &str)] = &[
        (&["v2", "prepare-create", "virtual-service", "vs-a"], "prepare-create"),
        (
            &[
                "v2", "vs", "create", "--name", "vs-a", "--file", "f.yaml", "--permit", "AA==",
            ],
            "create-virtual-service",
        ),
        (
            &["v2", "vs", "retire", "--name", "vs-a", "--expected-token", "AQ=="],
            "retire-virtual-service",
        ),
        (&["v2", "vs", "get", "--name", "vs-a"], "get-virtual-service"),
        (&["v2", "vs", "status", "--name", "vs-a"], "get-virtual-service-status"),
        (
            &[
                "v2",
                "vs",
                "set-real-state",
                "--name",
                "vs-a",
                "--expected-token",
                "AA==",
                "--file",
                "f.yaml",
            ],
            "update-real-server-state",
        ),
        (
            &[
                "v2",
                "vs",
                "set-real-weight",
                "--name",
                "vs-a",
                "--expected-token",
                "AA==",
                "--file",
                "f.yaml",
            ],
            "update-real-server-weight",
        ),
        (
            &[
                "v2",
                "vs",
                "resize-sessions",
                "--name",
                "vs-a",
                "--expected-token",
                "AA==",
                "--new-slots",
                "128",
            ],
            "resize-virtual-service-sessions",
        ),
        (&["v2", "vs", "list-sessions", "--name", "vs-a"], "list-sessions"),
        (&["v2", "service", "get", "--name", "svc"], "get-service"),
        (&["v2", "service", "status", "--name", "svc"], "get-service-status"),
        (&["v2", "module-config", "list"], "list-module-configs"),
        (&["v2", "module-config", "get", "--name", "cfg"], "get-module-config"),
        (
            &["v2", "module-config", "status", "--name", "cfg"],
            "get-module-config-status",
        ),
    ];

    for (argv, want) in cases {
        let parsed = V2Cmd::try_parse_from(*argv).unwrap_or_else(|err| panic!("{argv:?}: {err}"));
        assert_eq!(parsed.command.action_name(), *want, "{argv:?}");
    }

    let refused: &[&[&str]] = &[
        &["v2", "prepare-create", "service", "svc"],
        &["v2", "service", "create", "--name", "svc", "--permit", "AQ=="],
        &["v2", "service", "update", "--name", "svc", "--expected-token", "AQ=="],
        &["v2", "service", "delete", "--name", "svc", "--expected-token", "AQ=="],
        &["v2", "get-virtual-service", "--name", "vs-a"],
        &["v2", "list-sessions", "--name", "vs-a"],
        &["v2", "prepare-create", "--kind", "virtual-service", "--name", "vs-a"],
    ];
    for argv in refused {
        assert!(V2Cmd::try_parse_from(*argv).is_err(), "{argv:?} was accepted");
    }
}

#[test]
fn test_list_services_filter_pairs_its_two_flags() {
    use clap::Parser;

    // O05: the filter is optional, but when it is present both F40 identity
    // fields are required, and clap is the only place that rule lives.
    let unfiltered = V2Cmd::try_parse_from(["v2", "vs", "list"]).expect("an unfiltered list");
    assert_eq!(unfiltered.command.action_name(), "list-virtual-services");

    for argv in [
        ["v2", "vs", "list", "--parent", "svc"],
        ["v2", "vs", "list", "--parent-incarnation", "AA=="],
    ] {
        assert!(V2Cmd::try_parse_from(argv).is_err(), "{argv:?} was accepted");
    }

    let filtered = V2Cmd::try_parse_from(["v2", "vs", "list", "--parent", "svc", "--parent-incarnation", "AA=="])
        .expect("a fully specified filter");
    assert_eq!(filtered.command.action_name(), "list-virtual-services");
}

#[test]
fn test_write_input_rejects_a_read_only_field() {
    use std::io::Write;

    let mut file = tempfile::NamedTempFile::new().unwrap();
    writeln!(file, "{FULL_SERVICE}actual_slots: 65536").unwrap();

    let error = read_document::<VirtualServiceDocument>(file.path()).unwrap_err();
    assert!(error.contains("unknown field actual_slots"), "{error}");

    let mut valid = tempfile::NamedTempFile::new().unwrap();
    valid.write_all(FULL_SERVICE.as_bytes()).unwrap();
    assert!(read_document::<VirtualServiceDocument>(valid.path()).is_ok());
}

#[test]
fn test_pagination_refuses_an_unusable_continuation() {
    assert_eq!(continuation(true, b"", "session"), Ok(None));

    let error = continuation(true, b"cursor", "session").unwrap_err();
    assert!(error.contains("complete session page still carries"), "{error}");
    let error = continuation(false, b"", "object").unwrap_err();
    assert!(error.contains("incomplete object page has no continuation"), "{error}");

    // The hint keeps the wording of each list and the canonical cursor.
    assert_eq!(
        list_hint("session", "bmV4dA=="),
        "more sessions available: rerun with --cursor=bmV4dA=="
    );
    assert_eq!(
        list_hint("object", "bmV4dA=="),
        "more objects available: rerun with --cursor=bmV4dA=="
    );

    // The cursor is handed over canonically encoded, never empty.
    assert_eq!(
        continuation(false, b"next", "session").unwrap(),
        Some("bmV4dA==".to_owned())
    );
    assert_eq!(
        continuation(false, b"next", "object").unwrap(),
        Some("bmV4dA==".to_owned())
    );

    // Positive control: an explicit complete end with no cursor is a finished
    // page, so it carries no hint.
    assert_eq!(
        status_continuation(
            &pb::PageEnd {
                complete: true,
                next_cursor: Vec::new(),
            },
            "vs0",
            None,
        ),
        Ok(None)
    );

    // Positive control: an incomplete page with a cursor continues, and the
    // hint names what the rerun needs.
    let hint = status_continuation(
        &pb::PageEnd {
            complete: false,
            next_cursor: vec![0x01, 0x02],
        },
        "vs0",
        None,
    )
    .unwrap()
    .expect("an incomplete status page continues");
    assert_eq!(hint, "more available: rerun with --cursor=AQI= --name=vs0");

    let error = status_continuation(
        &pb::PageEnd {
            complete: true,
            next_cursor: vec![0x01, 0x02],
        },
        "vs0",
        None,
    )
    .unwrap_err();
    assert!(error.contains("complete status page still carries"), "{error}");
    let error = status_continuation(
        &pb::PageEnd {
            complete: false,
            next_cursor: Vec::new(),
        },
        "vs0",
        None,
    )
    .unwrap_err();
    assert!(error.contains("incomplete status page has no continuation"), "{error}");
}

#[test]
fn test_status_hint_keeps_the_name_and_the_pin() {
    // The rerun has to name the object and keep the pinned incarnation: without
    // the pin the same command answers about the current incarnation instead.
    let unpinned = status_hint("abc", "vs0", None);
    assert!(unpinned.contains("--cursor=abc"), "{unpinned}");
    assert!(unpinned.contains("--name=vs0"), "{unpinned}");
    assert!(!unpinned.contains("--incarnation"), "{unpinned}");

    let pinned = status_hint("abc", "vs0", Some(&[7]));
    assert!(pinned.contains("--name=vs0"), "{pinned}");
    assert!(pinned.contains("--incarnation=Bw=="), "{pinned}");

    // F01 allows a name that starts with `-`, so the value is glued to the flag
    // instead of being read as another flag.
    let hyphen = status_hint("abc", "-web", None);
    assert!(hyphen.contains("--name=-web"), "{hyphen}");
}

#[test]
fn test_references_reject_a_null_identity() {
    // Section 16/F40/O09: a required name and incarnation reject null, and the
    // quoted name stays the literal it is.
    for parent in [
        "parent:\n  name: null\n  incarnation: AA==",
        "parent:\n  name: p\n  incarnation: null",
    ] {
        let text = format!("key:\n  vip: 10.0.0.1\n{parent}\nsession_timeouts: {{}}\n");
        let error = document::parse::<VirtualServiceDocument>(&text).unwrap_err();
        assert!(
            error.contains("a required string must not be null"),
            "{parent}: {error}"
        );
    }

    let targets = "targets:\n  - real:\n      destination: 10.0.0.1\n      incarnation: null\n    enabled: true\n";
    let error = document::parse::<StateTargetsDocument>(targets).unwrap_err();
    assert!(error.contains("a required string must not be null"), "{error}");

    let text =
        "key:\n  vip: 10.0.0.1\nparent:\n  name: \"null\"\n  incarnation: AA==\nreals: {}\nsession_timeouts: {}\n";
    let parsed = document::parse::<VirtualServiceDocument>(text).unwrap();
    assert_eq!(parsed.parent.name, "null");
    assert_eq!(parsed.parent.incarnation, "AA==");
}

#[test]
fn test_references_reject_a_number_and_a_boolean() {
    // The contract asks for a string in a name and an incarnation. The request
    // carries only text, so a number or a boolean is refused while the document
    // still has the type.
    for (field, parent) in [
        ("parent.name", "parent:\n  name: 123\n  incarnation: AA=="),
        ("parent.name", "parent:\n  name: true\n  incarnation: AA=="),
        ("parent.incarnation", "parent:\n  name: p\n  incarnation: 123"),
    ] {
        let text = format!("key:\n  vip: 10.0.0.1\n{parent}\nsession_timeouts: {{}}\n");
        let error = document::parse::<VirtualServiceDocument>(&text).unwrap_err();
        assert!(error.contains(&format!("{field}: invalid type")), "{parent}: {error}");
    }

    let targets = "targets:\n  - real:\n      destination: 10.0.0.1\n      incarnation: true\n    enabled: true\n";
    let error = document::parse::<StateTargetsDocument>(targets).unwrap_err();
    assert!(error.contains("real.incarnation: invalid type"), "{error}");

    // A quoted number is a name, as a quoted null is.
    let text =
        "key:\n  vip: 10.0.0.1\nparent:\n  name: \"123\"\n  incarnation: AA==\nreals: {}\nsession_timeouts: {}\n";
    let parsed = document::parse::<VirtualServiceDocument>(text).unwrap();
    assert_eq!("123", parsed.parent.name);
}

#[test]
fn test_sessions_keep_absent_ports_apart_from_zero() {
    let record = |client_port: Option<u32>, vip_port: Option<u32>| pb::SessionRecord {
        key: Some(pb::SessionKey {
            protocol: pb::Transport::Tcp as i32,
            client: vec![10, 0, 0, 1],
            vip: vec![10, 0, 0, 2],
            client_port,
            vip_port,
        }),
        expires_at_ms: 7,
        ..Default::default()
    };

    let portless = session_row(&record(None, None));
    assert_eq!(portless.client_port, None);
    assert_eq!(portless.vip_port, None);
    assert_eq!(port_text(portless.client_port), "-");

    // A present zero is a port, not the absence of one.
    let zero = session_row(&record(Some(0), Some(0)));
    assert_eq!(zero.client_port, Some(0));
    assert_eq!(port_text(zero.client_port), "0");

    let specific = session_row(&record(Some(1234), Some(80)));
    assert_eq!(port_text(specific.client_port), "1234");
    assert_eq!(port_text(specific.vip_port), "80");

    // The rendered row keeps that distinction in its column order.
    assert!(session_row_text(&portless).starts_with("tcp\t10.0.0.1\t-\t10.0.0.2\t-\t\t7\t"));
    assert!(session_row_text(&zero).starts_with("tcp\t10.0.0.1\t0\t10.0.0.2\t0\t\t7\t"));
    assert!(session_row_text(&specific).starts_with("tcp\t10.0.0.1\t1234\t10.0.0.2\t80\t\t7\t"));
    let row = session_row(&valid_record(1));
    assert!(session_row_text(&row).ends_with("\t8080\tCQ==\tAQ==\tfront"));
    let json = serde_json::to_value(row).unwrap();
    assert_eq!(json["real_port"], 8080);
    assert_eq!(json["real_incarnation"], "CQ==");
    assert_eq!(json["layer_id"], "AQ==");
    assert_eq!(json["layer_role"], "front");

    // The serialized rows keep the same distinction: absent is null.
    let json = serde_json::to_value(&portless).unwrap();
    assert!(json["client_port"].is_null(), "{json}");
    assert!(json["vip_port"].is_null(), "{json}");
    let json = serde_json::to_value(&zero).unwrap();
    assert_eq!(json["client_port"], 0);
    assert_eq!(json["vip_port"], 0);
}

#[test]
fn test_sessions_report_the_page_clock() {
    let page = pb::SessionPage {
        now_ms: 1_234_567_890,
        clock_domain: vec![0xde, 0xad],
        ..Default::default()
    };
    assert_eq!(session_clock(&page), "now_ms=1234567890 clock_domain=3q0=");

    // An empty domain is still canonical base64, not a missing field.
    let page = pb::SessionPage { now_ms: 0, ..Default::default() };
    assert_eq!(session_clock(&page), "now_ms=0 clock_domain=");
}

#[test]
fn test_parent_filter_is_optional_but_whole() {
    // O05: the filter is optional, but one parent is selected by the name and
    // the incarnation together.
    assert_eq!(parent_filter(None, None), Ok(None));

    let filter = parent_filter(Some("parent"), Some("Cg==")).unwrap().unwrap();
    assert_eq!(filter.name, "parent");
    assert_eq!(filter.incarnation, vec![0x0a]);

    let error = parent_filter(Some("parent"), None).unwrap_err();
    assert_eq!(error, "--parent needs --parent-incarnation");
    let error = parent_filter(None, Some("Cg==")).unwrap_err();
    assert_eq!(error, "--parent-incarnation needs --parent");

    let error = parent_filter(Some("parent"), Some("not base64")).unwrap_err();
    assert!(error.contains("parent-incarnation"), "{error}");
    let error = parent_filter(Some("parent"), Some("")).unwrap_err();
    assert!(error.contains("must not be empty"), "{error}");

    // The name half is held to F01, like every other name the CLI puts on the
    // wire: an empty or oversized filter selects nothing.
    let error = parent_filter(Some(""), Some("Cg==")).unwrap_err();
    assert!(error.contains("parent filter carries an empty name"), "{error}");
    let error = parent_filter(Some(&"a".repeat(256)), Some("Cg==")).unwrap_err();
    assert!(error.contains("256-byte name"), "{error}");
    let error = parent_filter(Some("parent name"), Some("Cg==")).unwrap_err();
    assert!(error.contains("[A-Za-z0-9_.-]"), "{error}");
}

#[test]
fn test_an_explicitly_empty_cursor_is_refused() {
    // An absent flag starts the listing; an empty value is a scripted variable
    // that was never set, and treating it as a start would loop over page one.
    assert_eq!(cursor(&None), Ok(Vec::new()));
    assert_eq!(cursor(&Some("Cg==".to_owned())), Ok(vec![0x0a]));
    let error = cursor(&Some(String::new())).unwrap_err();
    assert!(error.contains("cursor is empty"), "{error}");
}

#[test]
fn test_a_response_without_a_page_is_an_error() {
    // `output::empty` is suppressed off a terminal and under `--format json`,
    // so a missing page would otherwise exit zero with nothing on any channel.
    assert!(
        inventory(None, pb::Kind::VirtualService, None)
            .unwrap_err()
            .contains("carries no page")
    );
    assert!(sessions(None, "vs0").unwrap_err().contains("carries no page"));
    assert!(
        virtual_service_status(None, "vs0", None)
            .unwrap_err()
            .contains("carries no page")
    );
    assert!(publication_status(None, "svc").unwrap_err().contains("carries no page"));
}

fn list_cmd(parent: Option<&str>, incarnation: Option<&str>) -> ListVirtualServicesCmd {
    ListVirtualServicesCmd {
        parent: parent.map(str::to_owned),
        parent_incarnation: incarnation.map(str::to_owned),
        cursor: None,
        limit: 0,
    }
}

#[test]
fn test_list_virtual_services_request_carries_the_whole_filter_or_none() {
    // O05: the filter is optional, and a page of all virtual services is the
    // default request.
    let request = list_virtual_services_request(&list_cmd(None, None)).unwrap();
    assert_eq!(request.parent, None);
    assert_eq!(request.limit, 0);

    let request = list_virtual_services_request(&list_cmd(Some("parent"), Some("Cg=="))).unwrap();
    let parent = request.parent.unwrap();
    assert_eq!(parent.name, "parent");
    assert_eq!(parent.incarnation, vec![0x0a]);

    // The call site cannot send half a filter, even if one reached it.
    for (name, incarnation) in [(Some("parent"), None), (None, Some("Cg=="))] {
        assert!(list_virtual_services_request(&list_cmd(name, incarnation)).is_err());
    }
}

#[test]
fn test_status_request_pins_only_a_well_formed_incarnation() {
    let cmd = |incarnation: Option<&str>| VirtualServiceStatusCmd {
        name: "vs0".to_owned(),
        cursor: None,
        limit: 0,
        incarnation: incarnation.map(str::to_owned),
    };

    let request = virtual_service_status_request(&cmd(None)).unwrap();
    assert_eq!(request.name, "vs0");
    assert_eq!(request.incarnation, None);

    let request = virtual_service_status_request(&cmd(Some("Cg=="))).unwrap();
    assert_eq!(request.incarnation, Some(vec![0x0a]));

    // An empty or oversized pin would select an identity no page can carry.
    for value in ["", "not base64", &"A".repeat(400)] {
        assert!(virtual_service_status_request(&cmd(Some(value))).is_err(), "{value:?}");
    }
    assert_eq!(request_identity("incarnation", "Cg=="), Ok(vec![0x0a]));
    // The width is inclusive: a full 256-byte identity is a valid pin.
    assert_eq!(
        request_identity("incarnation", &encode_bytes(&[0x2a; 256])),
        Ok(vec![0x2a; 256])
    );
}

#[test]
fn test_read_builders_accept_a_usable_name() {
    // The negative cases alone would pass a builder that rejects every name, so
    // each builder is also held to the request it should build.
    let sessions = sessions_request(&SessionsCmd {
        name: "vs0".to_owned(),
        cursor: None,
        limit: 7,
    })
    .unwrap();
    assert_eq!(sessions.name, "vs0");
    assert_eq!(sessions.limit, 7);

    let service = service_status_request(&ServiceStatusCmd {
        name: "svc0".to_owned(),
        cursor: None,
        limit: 8,
    })
    .unwrap();
    assert_eq!(service.name, "svc0");
    assert_eq!(service.limit, 8);

    let module_config = module_config_status_request(&ModuleConfigStatusCmd {
        name: "mc0".to_owned(),
        cursor: None,
        limit: 9,
    })
    .unwrap();
    assert_eq!(module_config.name, "mc0");
    assert_eq!(module_config.limit, 9);
}

#[test]
fn test_timeouts_container_absent_null_or_empty_means_defaults() {
    // F18: absent, null and `{}` all mean every child absent, and an explicit
    // zero is a value rather than an absence.
    let head = "key:\n  vip: 10.0.0.1\nparent: {name: parent, incarnation: Cg==}\nreals: {}\n";
    for body in ["", "session_timeouts: null\n", "session_timeouts: {}\n"] {
        let text = format!("{head}{body}");
        let parsed = document::parse::<VirtualServiceDocument>(&text).unwrap_or_else(|err| panic!("{body:?}: {err}"));
        let message = parsed.into_message("vs").unwrap();
        let timeouts = message
            .session_timeouts
            .expect("the request still carries the container");
        for (name, child) in [
            ("tcp", timeouts.tcp),
            ("tcp_established", timeouts.tcp_established),
            ("tcp_syn", timeouts.tcp_syn),
            ("tcp_time_wait", timeouts.tcp_time_wait),
            ("udp", timeouts.udp),
            ("other", timeouts.other),
        ] {
            assert_eq!(child, None, "{body:?}: {name}");
        }
    }

    let text = format!("{head}session_timeouts:\n  tcp: 0\n  udp: 60000\n");
    let parsed = document::parse::<VirtualServiceDocument>(&text).unwrap();
    let timeouts = parsed.into_message("vs").unwrap().session_timeouts.unwrap();
    assert_eq!(timeouts.tcp, Some(0));
    assert_eq!(timeouts.udp, Some(60000));

    for body in ["session_timeouts: 5\n", "session_timeouts: [1, 2]\n"] {
        let text = format!("{head}{body}");
        assert!(document::parse::<VirtualServiceDocument>(&text).is_err(), "{body:?}");
    }

    // This field is the only one with its own deserializer, so an unknown
    // child must still be refused rather than dropped by the strict parser.
    for value in ["1", "0x10"] {
        let text = format!("{head}session_timeouts:\n  future: {value}\n");
        let error = document::parse::<VirtualServiceDocument>(&text).unwrap_err();
        assert!(error.contains("unknown field session_timeouts.future"), "{error}");
    }
}

#[test]
fn test_module_config_document_has_no_session_timeouts() {
    // A v2 module-config document has no such field, so a strict write input
    // rejects it instead of accepting a document that means something else.
    let text = "services: {}\nsession_timeouts: {}\n";
    let error = document::parse::<ModuleConfigDocument>(text).unwrap_err();
    assert!(error.contains("session_timeouts"), "{error}");
}

#[test]
fn test_metadata_rejects_a_boolean_and_a_number() {
    // F39 and C01: metadata is a strict string. A YAML boolean or number is
    // refused here, because the request carries only text and the server could
    // no longer see the type the document had.
    for scalar in ["true", "123"] {
        for text in [
            SERVICE.replace("metadata: fixture", &format!("metadata: {scalar}")),
            SERVICE.replace("metadata: first", &format!("metadata: {scalar}")),
        ] {
            let error = document::parse::<VirtualServiceDocument>(&text).unwrap_err();
            assert!(
                error.contains("metadata") && error.contains("invalid type"),
                "{scalar}: {error}"
            );
        }
        let text = format!("services: {{}}\nmetadata: {scalar}\n");
        let error = document::parse::<ModuleConfigDocument>(&text).unwrap_err();
        assert!(
            error.contains("metadata") && error.contains("invalid type"),
            "{scalar}: {error}"
        );
    }
}

#[test]
fn test_metadata_null_empty_and_quoted_number_are_valid() {
    // F39: a textual null and an empty string are accepted, and a quoted
    // number is text.
    for (scalar, expected) in [("null", ""), ("''", ""), ("\"10\"", "10")] {
        let text = SERVICE.replace("metadata: fixture", &format!("metadata: {scalar}"));
        let parsed = document::parse::<VirtualServiceDocument>(&text).unwrap();
        assert_eq!(expected, parsed.metadata, "{scalar}");

        let text = SERVICE.replace("metadata: first", &format!("metadata: {scalar}"));
        let parsed = document::parse::<VirtualServiceDocument>(&text).unwrap();
        assert_eq!(expected, parsed.reals[0].metadata, "real {scalar}");

        let text = format!("services: {{}}\nmetadata: {scalar}\n");
        let parsed = document::parse::<ModuleConfigDocument>(&text).unwrap();
        assert_eq!(expected, parsed.metadata, "module config {scalar}");
    }
}

#[test]
fn test_a_read_name_is_an_f01_identity() {
    assert_eq!(request_name("name", "vs0"), Ok(()));
    let error = request_name("name", "").unwrap_err();
    assert!(error.contains("must not be empty"), "{error}");
    // F01 is inclusive: 255 bytes is a valid name, 256 is not.
    assert_eq!(request_name("name", &"a".repeat(255)), Ok(()));
    let error = request_name("name", &"a".repeat(256)).unwrap_err();
    assert!(error.contains("at most 255 bytes"), "{error}");
    let error = request_name("name", "a b").unwrap_err();
    assert!(error.contains("[A-Za-z0-9_.-]"), "{error}");

    // The status request refuses an unusable name before it reaches the wire,
    // so the failure is invalid input rather than a response about an object
    // that never existed.
    let cmd = VirtualServiceStatusCmd {
        name: "a b".to_owned(),
        cursor: None,
        limit: 0,
        incarnation: None,
    };
    let error = virtual_service_status_request(&cmd).unwrap_err();
    assert!(error.contains("[A-Za-z0-9_.-]"), "{error}");

    // Every read whose name reaches a hint line is covered, not just one: a
    // guard that is never executed can be removed without a red test.
    let sessions = SessionsCmd {
        name: "a b".to_owned(),
        cursor: None,
        limit: 0,
    };
    let error = sessions_request(&sessions).unwrap_err();
    assert!(error.contains("[A-Za-z0-9_.-]"), "{error}");

    let service = ServiceStatusCmd {
        name: "a b".to_owned(),
        cursor: None,
        limit: 0,
    };
    let error = service_status_request(&service).unwrap_err();
    assert!(error.contains("[A-Za-z0-9_.-]"), "{error}");

    let mut module_config = ModuleConfigStatusCmd {
        name: "a b".to_owned(),
        cursor: None,
        limit: 0,
    };
    let error = module_config_status_request(&module_config).unwrap_err();
    assert!(error.contains("[A-Za-z0-9_.-]"), "{error}");
    module_config.name = "a".repeat(79);
    let request = module_config_status_request(&module_config).unwrap();
    assert_eq!(module_config.name, request.name);
    module_config.name.push('b');
    module_config_status_request(&module_config).unwrap_err();
}

#[test]
fn test_page_identity_is_checked_before_rendering() {
    let vs = pb::ObjectRef {
        name: "vs0".to_owned(),
        incarnation: vec![1],
    };
    assert_eq!(page_object(Some(&vs), "vs0", None, "session"), Ok(&vs));
    assert_eq!(page_object(Some(&vs), "vs0", Some(&[1]), "session"), Ok(&vs));

    let error = page_object(Some(&vs), "vs1", None, "session").unwrap_err();
    assert!(error.contains("names another object than vs1"), "{error}");
    let error = page_object(None, "vs0", None, "session").unwrap_err();
    assert!(error.contains("no object identity"), "{error}");
    let empty = pb::ObjectRef {
        name: "vs0".to_owned(),
        incarnation: Vec::new(),
    };
    let error = page_object(Some(&empty), "vs0", None, "session").unwrap_err();
    assert!(error.contains("empty object incarnation"), "{error}");

    // The status request can pin an incarnation, so a page for another one is
    // not the answer.
    let error = page_object(Some(&vs), "vs0", Some(&[2]), "virtual service status").unwrap_err();
    assert!(error.contains("another incarnation"), "{error}");

    // Response identities use the contract's 1..256 opaque-byte domain.
    let oversized = pb::ObjectRef {
        name: "vs0".to_owned(),
        incarnation: vec![7; 257],
    };
    let error = page_object(Some(&oversized), "vs0", None, "session").unwrap_err();
    assert!(error.contains("257 bytes"), "{error}");

    // 256 bytes is the largest accepted identity, so the boundary is closed
    // from both sides.
    let longest = pb::ObjectRef {
        name: "vs0".to_owned(),
        incarnation: vec![7; 256],
    };
    assert_eq!(page_object(Some(&longest), "vs0", None, "session"), Ok(&longest));

    let page = pb::SessionPage {
        vs: Some(vs),
        chain_id: vec![2],
        clock_domain: vec![3],
        ..Default::default()
    };
    assert_eq!(session_page_identity(&page, "vs0"), Ok(()));

    let no_chain = pb::SessionPage { chain_id: Vec::new(), ..page.clone() };
    let error = session_page_identity(&no_chain, "vs0").unwrap_err();
    assert!(error.contains("empty chain identity"), "{error}");
    let long_chain = pb::SessionPage {
        chain_id: vec![7; 257],
        ..page.clone()
    };
    let error = session_page_identity(&long_chain, "vs0").unwrap_err();
    assert!(error.contains("257 bytes"), "{error}");
    let no_clock = pb::SessionPage {
        clock_domain: Vec::new(),
        ..page.clone()
    };
    let error = session_page_identity(&no_clock, "vs0").unwrap_err();
    assert!(error.contains("empty clock domain"), "{error}");

    let longest_chain = pb::SessionPage {
        chain_id: vec![7; 256],
        ..page.clone()
    };
    assert_eq!(session_page_identity(&longest_chain, "vs0"), Ok(()));
    let longest_clock = pb::SessionPage {
        clock_domain: vec![7; 256],
        ..page.clone()
    };
    assert_eq!(session_page_identity(&longest_clock, "vs0"), Ok(()));
    let long_clock = pb::SessionPage { clock_domain: vec![7; 257], ..page };
    let error = session_page_identity(&long_clock, "vs0").unwrap_err();
    assert!(error.contains("257 bytes"), "{error}");
}

#[test]
fn test_renderers_refuse_a_page_for_another_object() {
    // The identity gate runs before the renderer writes anything, so a page
    // naming another object is refused instead of shown as the answer. The
    // accepting path is covered by the test below.
    let reference = pb::ObjectRef {
        name: "vs0".to_owned(),
        incarnation: vec![1],
    };
    let page = pb::SessionPage {
        vs: Some(reference.clone()),
        chain_id: vec![2],
        clock_domain: vec![3],
        complete: true,
        ..Default::default()
    };
    let error = sessions(Some(page), "vs1").unwrap_err();
    assert!(error.contains("names another object than vs1"), "{error}");

    let status = pb::VsStatusPage {
        vs: Some(reference.clone()),
        ..Default::default()
    };
    let error = virtual_service_status(Some(status.clone()), "vs1", None).unwrap_err();
    assert!(error.contains("names another object than vs1"), "{error}");
    // The renderer passes the pinned incarnation through to the gate.
    let error = virtual_service_status(Some(status), "vs0", Some(&[9])).unwrap_err();
    assert!(error.contains("another incarnation"), "{error}");

    let publication = pb::PublicationStatusPage {
        object: Some(reference),
        ..Default::default()
    };
    let error = publication_status(Some(publication), "svc1").unwrap_err();
    assert!(error.contains("names another object than svc1"), "{error}");
}

#[test]
fn test_inventory_hint_repeats_the_filter_values() {
    // A filtered page continues under the same parent: the rerun needs the
    // values, because the incarnation is opaque and not kept by hand.
    let parent = pb::ObjectRef {
        name: "svc0".to_owned(),
        incarnation: vec![0x0a],
    };
    let filtered = inventory_hint("abc", Some(&parent));
    assert!(filtered.contains("--cursor=abc"), "{filtered}");
    assert!(filtered.contains("--parent=svc0"), "{filtered}");
    assert!(filtered.contains("--parent-incarnation=Cg=="), "{filtered}");

    let unfiltered = inventory_hint("abc", None);
    assert!(unfiltered.contains("--cursor=abc"), "{unfiltered}");
    assert!(!unfiltered.contains("--parent"), "{unfiltered}");
}

#[test]
fn test_inventory_rows_refuse_a_member_without_an_identity() {
    // F01/F41: a row carries a name and a 1..256-byte incarnation, so a page
    // with a blank identity is refused instead of printed as a blank column.
    let page = pb::InventoryPage {
        membership_revision: vec![3],
        retiring: Vec::new(),
        members: vec![
            pb::ObjectRef {
                name: "vs0".to_owned(),
                incarnation: vec![1],
            },
            pb::ObjectRef {
                name: "vs1".to_owned(),
                incarnation: vec![2],
            },
        ],
        complete: true,
        next_cursor: Vec::new(),
    };
    let rows = inventory_rows(&page).expect("both members are usable");
    assert_eq!(rows.len(), 2);
    assert_eq!(rows[1].name, "vs1");
    assert_eq!(rows[1].incarnation, "Ag==");

    let mut unnamed = page.clone();
    unnamed.members[1].name = String::new();
    let Err(error) = inventory_rows(&unnamed) else {
        panic!("an unnamed member was accepted");
    };
    assert!(error.contains("position 2"), "{error}");

    let mut blank = page.clone();
    blank.members[1].incarnation = Vec::new();
    let Err(error) = inventory_rows(&blank) else {
        panic!("a member without an incarnation was accepted");
    };
    assert!(error.contains("empty object 2 incarnation"), "{error}");

    let mut oversized = page.clone();
    oversized.members[0].incarnation = vec![7; 257];
    let Err(error) = inventory_rows(&oversized) else {
        panic!("an oversized incarnation was accepted");
    };
    assert!(error.contains("over-long object 1 incarnation"), "{error}");

    // 256 bytes is the largest accepted identity.
    let mut longest = page;
    longest.members[0].incarnation = vec![7; 256];
    assert_eq!(inventory_rows(&longest).expect("256 bytes is valid").len(), 2);
}

#[test]
fn test_renderers_accept_a_page_for_the_requested_object() {
    // The accepting path writes through the global output backend, so install
    // one once for the suite: the gate must return Ok instead of refusing a
    // page that names the requested object.
    init_output();

    let reference = pb::ObjectRef {
        name: "vs0".to_owned(),
        incarnation: vec![1],
    };
    assert_eq!(
        sessions(
            Some(pb::SessionPage {
                vs: Some(reference.clone()),
                chain_id: vec![2],
                clock_domain: vec![3],
                complete: true,
                ..Default::default()
            }),
            "vs0"
        ),
        Ok(())
    );
    assert_eq!(
        virtual_service_status(
            Some(pb::VsStatusPage {
                vs: Some(reference.clone()),
                parent: Some(pb::ObjectRef {
                    name: "parent".to_owned(),
                    incarnation: vec![4],
                }),
                accepted_token: vec![5],
                end: Some(pb::PageEnd {
                    complete: true,
                    next_cursor: Vec::new(),
                }),
                ..Default::default()
            }),
            "vs0",
            None
        ),
        Ok(())
    );
    assert_eq!(
        publication_status(
            Some(pb::PublicationStatusPage {
                object: Some(reference),
                accepted_token: vec![5],
                target_publication: vec![6],
                end: Some(pb::PageEnd {
                    complete: true,
                    next_cursor: Vec::new(),
                }),
                ..Default::default()
            }),
            "vs0"
        ),
        Ok(())
    );
}

#[test]
fn test_session_hint_names_the_service_it_continues() {
    let hint = session_hint("abc", "vs0");
    assert!(hint.contains("--cursor=abc"), "{hint}");
    assert!(hint.contains("--name=vs0"), "{hint}");

    // A hyphen-leading F01 name stays one value for the rerun.
    let hyphen = session_hint("abc", "-web");
    assert!(hyphen.contains("--name=-web"), "{hyphen}");
}

/// One record that carries every identity F33 requires.
fn valid_record(index: u8) -> pb::SessionRecord {
    pb::SessionRecord {
        key: Some(pb::SessionKey {
            protocol: pb::Transport::Tcp as i32,
            client: vec![10, 0, 0, index],
            vip: vec![192, 0, 2, 10],
            client_port: Some(1000),
            vip_port: Some(80),
        }),
        real: Some(pb::RealRef {
            key: Some(pb::RealKey {
                destination_address: vec![10, 0, 0, 200],
                port: Some(8080),
            }),
            incarnation: vec![9],
        }),
        expires_at_ms: 42,
        layer_id: vec![1],
        layer_role: pb::LayerRole::Front as i32,
    }
}

#[test]
fn test_session_record_requires_its_identities() {
    assert_eq!(session_record_identity(&valid_record(1), 1), Ok(()));

    // Portless records omit both ports instead of inventing zero.
    let mut portless = valid_record(1);
    let key = portless.key.as_mut().unwrap();
    key.client_port = None;
    key.vip_port = None;
    assert_eq!(session_record_identity(&portless, 1), Ok(()));

    // 16-byte addresses are the other accepted family, all of them together.
    let mut v6 = valid_record(1);
    v6.key.as_mut().unwrap().client = vec![0xfe; 16];
    v6.key.as_mut().unwrap().vip = vec![0xfd; 16];
    v6.real.as_mut().unwrap().key.as_mut().unwrap().destination_address = vec![0xfc; 16];
    assert_eq!(session_record_identity(&v6, 1), Ok(()));

    // The flow endpoints are one family: a 4-byte client with a 16-byte VIP is
    // not a row the contract describes.
    let mut mixed_client = valid_record(1);
    mixed_client.key.as_mut().unwrap().client = vec![10, 0, 0, 1];
    mixed_client.key.as_mut().unwrap().vip = vec![0xfd; 16];
    let error = session_record_identity(&mixed_client, 1).unwrap_err();
    assert!(error.contains("mixes address families"), "{error}");

    // F02/F03: ports are 16-bit values, so a wider one is a malformed record.
    let mut wide_client_port = valid_record(1);
    wide_client_port.key.as_mut().unwrap().client_port = Some(70_000);
    let error = session_record_identity(&wide_client_port, 1).unwrap_err();
    assert!(error.contains("port outside 0..65535"), "{error}");

    let mut wide_real_port = valid_record(1);
    wide_real_port.real.as_mut().unwrap().key.as_mut().unwrap().port = Some(u32::MAX);
    let error = session_record_identity(&wide_real_port, 1).unwrap_err();
    assert!(error.contains("real port outside 0..65535"), "{error}");

    // 65535 is the largest port the domain allows.
    let mut widest = valid_record(1);
    widest.key.as_mut().unwrap().client_port = Some(65_535);
    widest.key.as_mut().unwrap().vip_port = Some(65_535);
    widest.real.as_mut().unwrap().key.as_mut().unwrap().port = Some(65_535);
    assert_eq!(session_record_identity(&widest, 1), Ok(()));

    // The real is the outer destination, so its family is independent of the
    // inner flow: an IPv6 real behind an IPv4 VIP is a supported row.
    let mut outer_v6 = valid_record(1);
    outer_v6
        .real
        .as_mut()
        .unwrap()
        .key
        .as_mut()
        .unwrap()
        .destination_address = vec![0xfc; 16];
    assert_eq!(session_record_identity(&outer_v6, 1), Ok(()));

    // Each defect must name the record and the field.
    let mut no_key = valid_record(1);
    no_key.key = None;
    let mut bad_protocol = valid_record(1);
    bad_protocol.key.as_mut().unwrap().protocol = pb::Transport::Unspecified as i32;
    let mut short_client = valid_record(1);
    short_client.key.as_mut().unwrap().client = vec![10, 0, 0];
    let mut long_vip = valid_record(1);
    long_vip.key.as_mut().unwrap().vip = vec![192, 0, 2, 10, 1];
    let mut one_port = valid_record(1);
    one_port.key.as_mut().unwrap().vip_port = None;
    let mut no_real = valid_record(1);
    no_real.real = None;
    let mut no_real_key = valid_record(1);
    no_real_key.real.as_mut().unwrap().key = None;
    let mut bad_real_address = valid_record(1);
    bad_real_address
        .real
        .as_mut()
        .unwrap()
        .key
        .as_mut()
        .unwrap()
        .destination_address = vec![10, 0];
    let mut empty_incarnation = valid_record(1);
    empty_incarnation.real.as_mut().unwrap().incarnation = Vec::new();
    let mut long_incarnation = valid_record(1);
    long_incarnation.real.as_mut().unwrap().incarnation = vec![7; 257];
    let mut empty_layer = valid_record(1);
    empty_layer.layer_id = Vec::new();
    let mut long_layer = valid_record(1);
    long_layer.layer_id = vec![7; 257];
    let mut no_role = valid_record(1);
    no_role.layer_role = pb::LayerRole::Unspecified as i32;
    let mut unknown_role = valid_record(1);
    unknown_role.layer_role = 7;

    let cases: [(pb::SessionRecord, &str); 13] = [
        (no_key, "record 1 carries no flow key"),
        (bad_protocol, "no TCP or UDP transport"),
        (short_client, "3-byte client address"),
        (long_vip, "5-byte virtual address"),
        (one_port, "one transport port without the other"),
        (no_real, "record 1 carries no real"),
        (no_real_key, "carries no real key"),
        (bad_real_address, "2-byte real address"),
        (empty_incarnation, "empty record 1 real incarnation"),
        (long_incarnation, "over-long record 1 real incarnation"),
        (empty_layer, "empty record 1 layer identity"),
        (long_layer, "over-long record 1 layer identity"),
        (no_role, "no front or back layer role"),
    ];
    for (record, expected) in cases {
        let error = session_record_identity(&record, 1).unwrap_err();
        assert!(error.contains(expected), "{expected:?} not in {error:?}");
    }

    let error = session_record_identity(&unknown_role, 1).unwrap_err();
    assert!(error.contains("no front or back layer role"), "{error}");

    // The layer identity is bounded from both sides, like every other one.
    let mut longest_layer = valid_record(1);
    longest_layer.layer_id = vec![7; 256];
    assert_eq!(session_record_identity(&longest_layer, 1), Ok(()));
}

#[test]
fn test_session_rows_refuse_a_page_whose_second_record_is_bad() {
    // The gate is a pre-pass: a page is either fully usable or not rendered at
    // all, so one bad record refuses the whole page.
    let page = pb::SessionPage {
        vs: Some(pb::ObjectRef {
            name: "vs0".to_owned(),
            incarnation: vec![1],
        }),
        chain_id: vec![2],
        clock_domain: vec![3],
        complete: true,
        records: vec![valid_record(1), valid_record(2)],
        ..Default::default()
    };
    assert_eq!(session_rows(&page).unwrap().len(), 2);

    let mut bad_second = page.clone();
    bad_second.records[1].layer_id = Vec::new();
    let Err(error) = session_rows(&bad_second) else {
        panic!("a page with a bad second record was accepted");
    };
    assert!(error.contains("record 2"), "{error}");
    assert!(error.contains("layer identity"), "{error}");

    // The first record being bad is refused too, and names itself.
    let mut bad_first = page;
    bad_first.records[0].real = None;
    let Err(error) = session_rows(&bad_first) else {
        panic!("a page with a bad first record was accepted");
    };
    assert!(error.contains("record 1"), "{error}");
}

#[test]
fn test_status_pages_require_the_identities_they_print() {
    init_output();

    let reference = pb::ObjectRef {
        name: "vs0".to_owned(),
        incarnation: vec![1],
    };
    let page = pb::VsStatusPage {
        vs: Some(reference.clone()),
        parent: Some(pb::ObjectRef {
            name: "parent".to_owned(),
            incarnation: vec![4],
        }),
        accepted_token: vec![5],
        end: Some(pb::PageEnd {
            complete: true,
            next_cursor: Vec::new(),
        }),
        ..Default::default()
    };
    assert_eq!(virtual_service_status(Some(page.clone()), "vs0", None), Ok(()));

    // O16: a returned group may carry no port, and a portless group is whole.
    let valid_real = pb::VsStatusPage {
        reals: vec![pb::RealRuntime {
            real: Some(pb::RealRef {
                key: Some(pb::RealKey {
                    destination_address: vec![10, 0, 0, 200],
                    port: None,
                }),
                incarnation: vec![9],
            }),
            ..Default::default()
        }],
        ..page.clone()
    };
    assert_eq!(virtual_service_status(Some(valid_real), "vs0", None), Ok(()));

    // O16: a group that is present but names no real is refused instead of
    // counted.
    let no_real_identity = pb::VsStatusPage {
        reals: vec![pb::RealRuntime { real: None, ..Default::default() }],
        ..page.clone()
    };
    let error = virtual_service_status(Some(no_real_identity), "vs0", None).unwrap_err();
    assert!(error.contains("real group 1 carries no identity"), "{error}");

    let no_real_incarnation = pb::VsStatusPage {
        reals: vec![pb::RealRuntime {
            real: Some(pb::RealRef {
                key: Some(pb::RealKey {
                    destination_address: vec![10, 0, 0, 200],
                    port: Some(8080),
                }),
                incarnation: Vec::new(),
            }),
            ..Default::default()
        }],
        ..page.clone()
    };
    let error = virtual_service_status(Some(no_real_incarnation), "vs0", None).unwrap_err();
    assert!(error.contains("empty real group 1 incarnation"), "{error}");

    let no_real_key = pb::VsStatusPage {
        reals: vec![pb::RealRuntime {
            real: Some(pb::RealRef { key: None, incarnation: vec![9] }),
            ..Default::default()
        }],
        ..page.clone()
    };
    let error = virtual_service_status(Some(no_real_key), "vs0", None).unwrap_err();
    assert!(error.contains("real group 1 carries no key"), "{error}");

    // A page with no page end states neither completion nor continuation, so
    // it is refused rather than printed as incomplete with no way onward.
    let no_end = pb::VsStatusPage { end: None, ..page.clone() };
    let error = virtual_service_status(Some(no_end), "vs0", None).unwrap_err();
    assert!(error.contains("no page end"), "{error}");

    let no_token = pb::VsStatusPage {
        accepted_token: Vec::new(),
        ..page.clone()
    };
    let error = virtual_service_status(Some(no_token), "vs0", None).unwrap_err();
    assert!(error.contains("empty accepted token"), "{error}");

    // A pin alone does not prove the incarnation is gone: a pinned page with
    // no cleanup observation reads like a live service whose token is missing,
    // so it is refused before output and names the real reason.
    let pinned_live = pb::VsStatusPage {
        accepted_token: Vec::new(),
        ..page.clone()
    };
    let error = virtual_service_status(Some(pinned_live), "vs0", Some(&[1])).unwrap_err();
    assert!(error.contains("page context is not established"), "{error}");

    // A genuine retained-cleanup page reports an observable cleanup group of
    // the pinned deleted incarnation.
    let retained = pb::CleanupStatus {
        availability: pb::Availability::Available as i32,
        phase: pb::CleanupPhase::Expiry as i32,
        ..Default::default()
    };
    let cleanup = pb::VsStatusPage {
        accepted_token: Vec::new(),
        vs_state: Some(pb::VsRuntime {
            cleanup: Some(retained.clone()),
            ..Default::default()
        }),
        ..page.clone()
    };
    assert_eq!(virtual_service_status(Some(cleanup.clone()), "vs0", Some(&[1])), Ok(()));
    assert!(retained_cleanup(&cleanup, Some(&[1])));
    assert_eq!(
        runtime_text(cleanup.vs_state.as_ref(), retained_cleanup(&cleanup, Some(&[1]))),
        "readiness=- front_slots=- back_slots=-"
    );

    // The exemption covers an absent token, not an unbounded one: a token the
    // page does carry is still checked against 1..256 bytes.
    let oversized_token = pb::VsStatusPage {
        accepted_token: vec![1; 300],
        ..cleanup.clone()
    };
    let error = virtual_service_status(Some(oversized_token), "vs0", Some(&[1])).unwrap_err();
    assert!(error.contains("over-long accepted token"), "{error}");

    // A readable observation is not the pin: a current-name request has no
    // deleted incarnation to address, so the page is refused.
    assert!(!retained_cleanup(&cleanup, None));
    let error = virtual_service_status(Some(cleanup.clone()), "vs0", None).unwrap_err();
    assert!(error.contains("empty accepted token"), "{error}");

    // An available group with an unstated or unknown phase still admits a live
    // page, so it cannot carry the absent token of a deleted incarnation. The
    // same response with a valid token stands, and its runtime belongs to
    // another observation group, so those numbers stay unblanked.
    // Every phase the rule admits is pinned: dropping one arm of the matches!
    // would otherwise refuse a real pending-cleanup page with a green suite.
    for phase in [
        pb::CleanupPhase::Expiry as i32,
        pb::CleanupPhase::ReaderSafety as i32,
        pb::CleanupPhase::Reclamation as i32,
    ] {
        let pending = pb::VsStatusPage {
            vs_state: Some(pb::VsRuntime {
                cleanup: Some(pb::CleanupStatus { phase, ..retained.clone() }),
                ..Default::default()
            }),
            ..cleanup.clone()
        };
        assert!(retained_cleanup(&pending, Some(&[1])), "phase {phase}");
        assert_eq!(
            virtual_service_status(Some(pending), "vs0", Some(&[1])),
            Ok(()),
            "phase {phase}"
        );
    }

    for phase in [pb::CleanupPhase::Unspecified as i32, 99] {
        let unconfirmed = pb::VsStatusPage {
            vs_state: Some(pb::VsRuntime {
                cleanup: Some(pb::CleanupStatus { phase, ..retained.clone() }),
                readiness: vec![pb::ReadinessGroup::default()],
                front_slots: 5,
                back_slots: Some(0),
                ..Default::default()
            }),
            ..cleanup.clone()
        };
        assert!(!retained_cleanup(&unconfirmed, Some(&[1])));
        let error = virtual_service_status(Some(unconfirmed.clone()), "vs0", Some(&[1])).unwrap_err();
        assert!(error.contains("page context is not established"), "{error}");

        let with_token = pb::VsStatusPage {
            accepted_token: vec![5],
            ..unconfirmed
        };
        assert!(!retained_cleanup(&with_token, Some(&[1])));
        assert_eq!(
            runtime_text(with_token.vs_state.as_ref(), retained_cleanup(&with_token, Some(&[1]))),
            "readiness=1 front_slots=5 back_slots=0"
        );
        assert_eq!(virtual_service_status(Some(with_token), "vs0", Some(&[1])), Ok(()));
    }

    // An unavailable cleanup group is not evidence either way, so an empty
    // token on such a page is refused as an unestablished context. An unknown
    // availability number is treated the same.
    for availability in [
        pb::Availability::Unspecified as i32,
        pb::Availability::Unavailable as i32,
        pb::Availability::NotApplicable as i32,
        99,
    ] {
        let unobserved = pb::VsStatusPage {
            vs_state: Some(pb::VsRuntime {
                cleanup: Some(pb::CleanupStatus { availability, ..retained.clone() }),
                ..Default::default()
            }),
            ..cleanup.clone()
        };
        assert!(!retained_cleanup(&unobserved, Some(&[1])));
        let error = virtual_service_status(Some(unobserved), "vs0", Some(&[1])).unwrap_err();
        assert!(error.contains("page context is not established"), "{error}");
    }

    // A token alone does not establish a live publication.
    let token_with_pending = pb::VsStatusPage {
        accepted_token: vec![5],
        vs_state: Some(pb::VsRuntime {
            cleanup: Some(pb::CleanupStatus {
                phase: pb::CleanupPhase::Expiry as i32,
                ..retained.clone()
            }),
            readiness: vec![pb::ReadinessGroup::default()],
            front_slots: 5,
            back_slots: Some(0),
            ..Default::default()
        }),
        ..cleanup.clone()
    };
    assert!(retained_cleanup(&token_with_pending, Some(&[1])));
    let mut live = token_with_pending.clone();
    live.vs_state.as_mut().unwrap().publication = vec![7];
    assert!(!retained_cleanup(&live, Some(&[1])));
    live.accepted_token.clear();
    assert!(virtual_service_status(Some(live), "vs0", Some(&[1])).is_err());
    assert_eq!(
        runtime_text(
            token_with_pending.vs_state.as_ref(),
            retained_cleanup(&token_with_pending, Some(&[1]))
        ),
        "readiness=- front_slots=- back_slots=-"
    );
    assert_eq!(
        virtual_service_status(Some(token_with_pending), "vs0", Some(&[1])),
        Ok(())
    );

    // The blanking follows the same predicate, so it needs the pin: without
    // one the page is the current incarnation and its numbers are observations,
    // even when the cleanup group names a pending phase.
    let unpinned_pending = pb::VsStatusPage {
        accepted_token: vec![5],
        vs_state: Some(pb::VsRuntime {
            cleanup: Some(pb::CleanupStatus {
                phase: pb::CleanupPhase::Expiry as i32,
                ..retained.clone()
            }),
            readiness: vec![pb::ReadinessGroup::default()],
            front_slots: 5,
            back_slots: Some(0),
            ..Default::default()
        }),
        ..page.clone()
    };
    assert!(!retained_cleanup(&unpinned_pending, None));
    assert_eq!(
        runtime_text(
            unpinned_pending.vs_state.as_ref(),
            retained_cleanup(&unpinned_pending, None)
        ),
        "readiness=1 front_slots=5 back_slots=0"
    );
    assert_eq!(virtual_service_status(Some(unpinned_pending), "vs0", None), Ok(()));

    // A valid token stands on its own: an unobservable cleanup group does not
    // invalidate the page, it only leaves the group unread.
    let token_with_unobserved = pb::VsStatusPage {
        accepted_token: vec![5],
        vs_state: Some(pb::VsRuntime {
            cleanup: Some(pb::CleanupStatus {
                availability: pb::Availability::Unavailable as i32,
                ..retained
            }),
            ..Default::default()
        }),
        ..cleanup
    };
    assert_eq!(
        virtual_service_status(Some(token_with_unobserved), "vs0", Some(&[1])),
        Ok(())
    );

    // F40: the parent is never absent, so the page is refused instead of
    // printed as `parent=`.
    let no_parent = pb::VsStatusPage { parent: None, ..page.clone() };
    let error = virtual_service_status(Some(no_parent), "vs0", None).unwrap_err();
    assert!(error.contains("no parent"), "{error}");

    let no_parent_name = pb::VsStatusPage {
        parent: Some(pb::ObjectRef {
            name: String::new(),
            incarnation: vec![4],
        }),
        ..page.clone()
    };
    let error = virtual_service_status(Some(no_parent_name), "vs0", None).unwrap_err();
    assert!(error.contains("parent carries an empty name"), "{error}");

    // A control byte in the parent name would forge a `key=value` line.
    let forged_parent = pb::VsStatusPage {
        parent: Some(pb::ObjectRef {
            name: "parent\nreals=0".to_owned(),
            incarnation: vec![4],
        }),
        ..page.clone()
    };
    let error = virtual_service_status(Some(forged_parent), "vs0", None).unwrap_err();
    assert!(error.contains("[A-Za-z0-9_.-]"), "{error}");

    let no_parent_incarnation = pb::VsStatusPage {
        parent: Some(pb::ObjectRef {
            name: "parent".to_owned(),
            incarnation: Vec::new(),
        }),
        ..page
    };
    let error = virtual_service_status(Some(no_parent_incarnation), "vs0", None).unwrap_err();
    assert!(error.contains("empty parent incarnation"), "{error}");

    let publication = pb::PublicationStatusPage {
        object: Some(reference),
        accepted_token: vec![5],
        target_publication: vec![6],
        end: Some(pb::PageEnd {
            complete: true,
            next_cursor: Vec::new(),
        }),
        ..Default::default()
    };
    assert_eq!(publication_status(Some(publication.clone()), "vs0"), Ok(()));
    let no_end = pb::PublicationStatusPage { end: None, ..publication.clone() };
    let error = publication_status(Some(no_end), "vs0").unwrap_err();
    assert!(error.contains("no page end"), "{error}");

    let no_target = pb::PublicationStatusPage {
        target_publication: Vec::new(),
        ..publication.clone()
    };
    let error = publication_status(Some(no_target), "vs0").unwrap_err();
    assert!(error.contains("no target publication"), "{error}");

    // The target publication belongs to the page, not to the cohort, so a page
    // whose adoption does not apply still names one and is still refused
    // without.
    let not_applicable = pb::PublicationStatusPage {
        adoption: pb::Adoption::NotApplicable as i32,
        ..publication.clone()
    };
    assert_eq!(publication_status(Some(not_applicable), "vs0"), Ok(()));
    let not_applicable_no_target = pb::PublicationStatusPage {
        adoption: pb::Adoption::NotApplicable as i32,
        target_publication: Vec::new(),
        ..publication.clone()
    };
    let error = publication_status(Some(not_applicable_no_target), "vs0").unwrap_err();
    assert!(error.contains("no target publication"), "{error}");

    // O17 states no width for a publication identity, so a long one is a valid
    // page rather than a refused one.
    let long_target = pb::PublicationStatusPage {
        target_publication: vec![7; 400],
        ..publication
    };
    assert_eq!(publication_status(Some(long_target), "vs0"), Ok(()));
}

#[test]
fn test_accepted_export_reads_absent_timeouts_as_defaults() {
    // F18: the container absent means every child absent, exactly like `{}`.
    let export = pb::VirtualService {
        name: "vs0".to_owned(),
        key: Some(pb::VsKey {
            vip: vec![192, 0, 2, 10],
            protocol: None,
            port: None,
        }),
        parent: Some(pb::ObjectRef {
            name: "parent".to_owned(),
            incarnation: vec![1],
        }),
        reals: Some(pb::RealList::default()),
        session_timeouts: None,
        ..Default::default()
    };
    let mut missing = export.clone();
    missing.reals = None;
    assert!(VirtualServiceDocument::from_message(missing).is_err());
    let document = VirtualServiceDocument::from_message(export).expect("absent timeouts use defaults");
    assert!(document.reals.is_empty());
    assert_eq!(document.session_timeouts.tcp, None);
    assert_eq!(document.session_timeouts.other, None);
}

#[test]
fn test_runtime_text_separates_unknown_from_zero() {
    // Section 6: an unavailable observation is not a zero.
    assert_eq!(runtime_text(None, false), "readiness=- front_slots=- back_slots=-");

    // An observed zero is a value, not an absence.
    let idle = pb::VsRuntime {
        readiness: vec![pb::ReadinessGroup::default()],
        front_slots: 0,
        back_slots: Some(0),
        ..Default::default()
    };
    assert_eq!(
        runtime_text(Some(&idle), false),
        "readiness=1 front_slots=0 back_slots=0"
    );

    // A field the page does not report is unknown, not zero.
    let partial = pb::VsRuntime {
        readiness: vec![pb::ReadinessGroup::default()],
        front_slots: 7,
        back_slots: None,
        ..Default::default()
    };
    assert_eq!(
        runtime_text(Some(&partial), false),
        "readiness=1 front_slots=7 back_slots=-"
    );

    // The wire cannot say "zero readiness components", so an empty list is an
    // observation nobody made, not a count of zero.
    let no_readiness = pb::VsRuntime { front_slots: 3, ..Default::default() };
    assert_eq!(
        runtime_text(Some(&no_readiness), false),
        "readiness=- front_slots=3 back_slots=-"
    );

    // A retained-cleanup page has no live runtime: its slot counts are wire
    // defaults, so they are not reported as observations.
    let cleanup_only = pb::VsRuntime {
        // A producer may fill every field with a default; none of them is an
        // observation, because the page has no live runtime.
        readiness: vec![pb::ReadinessGroup::default()],
        cleanup: Some(pb::CleanupStatus {
            availability: pb::Availability::Available as i32,
            phase: pb::CleanupPhase::Expiry as i32,
            ..Default::default()
        }),
        front_slots: 5,
        back_slots: Some(0),
        ..Default::default()
    };
    assert_eq!(
        runtime_text(Some(&cleanup_only), true),
        "readiness=- front_slots=- back_slots=-"
    );
}

#[test]
fn test_cleanup_text_keeps_zero_apart_from_absence() {
    // retained_bytes is optional on the wire, so an explicit zero reports zero
    // and an absent value reports nothing.
    let explicit_zero = pb::VsRuntime {
        cleanup: Some(pb::CleanupStatus {
            availability: pb::Availability::Available as i32,
            phase: pb::CleanupPhase::Expiry as i32,
            retained_bytes: Some(0),
            provenance: vec![1],
        }),
        ..Default::default()
    };
    assert_eq!(
        cleanup_text(Some(&explicit_zero)),
        "cleanup=available cleanup_phase=expiry retained_bytes=0 provenance=AQ=="
    );

    let absent = pb::VsRuntime {
        cleanup: Some(pb::CleanupStatus {
            availability: pb::Availability::Available as i32,
            phase: pb::CleanupPhase::Expiry as i32,
            retained_bytes: None,
            provenance: vec![1],
        }),
        ..Default::default()
    };
    assert_eq!(
        cleanup_text(Some(&absent)),
        "cleanup=available cleanup_phase=expiry retained_bytes=- provenance=AQ=="
    );

    // A retained page keeps its availability and its size beside the blanked
    // runtime: that size is the retained work the surface exists to report.
    let retained = pb::VsRuntime {
        cleanup: Some(pb::CleanupStatus {
            availability: pb::Availability::Available as i32,
            phase: pb::CleanupPhase::Reclamation as i32,
            retained_bytes: Some(4096),
            provenance: vec![2, 3],
        }),
        ..Default::default()
    };
    assert_eq!(
        cleanup_text(Some(&retained)),
        "cleanup=available cleanup_phase=reclamation retained_bytes=4096 provenance=AgM="
    );
}

#[test]
fn test_cleanup_text_keeps_availability_and_blanks_unobservable_values() {
    // Section 6: an unobservable group is UNAVAILABLE, not a fabricated zero,
    // and its provenance is not an observation either. A producer may still
    // fill the fields with defaults, so they must not be printed.
    for (availability, name) in [
        (pb::Availability::Unavailable as i32, "unavailable"),
        (pb::Availability::NotApplicable as i32, "not-applicable"),
        (pb::Availability::Unspecified as i32, "unspecified"),
        (99, "unspecified"),
    ] {
        let state = pb::VsRuntime {
            cleanup: Some(pb::CleanupStatus {
                availability,
                phase: pb::CleanupPhase::Expiry as i32,
                retained_bytes: Some(4096),
                provenance: vec![7],
            }),
            ..Default::default()
        };
        assert_eq!(
            cleanup_text(Some(&state)),
            format!("cleanup={name} cleanup_phase=- retained_bytes=- provenance=-"),
            "availability {availability}"
        );
    }

    // Section 6: the three pending waits are told apart by name.
    for (phase, name) in [
        (pb::CleanupPhase::Expiry, "expiry"),
        (pb::CleanupPhase::ReaderSafety, "reader-safety"),
        (pb::CleanupPhase::Reclamation, "reclamation"),
    ] {
        let state = pb::VsRuntime {
            cleanup: Some(pb::CleanupStatus {
                availability: pb::Availability::Available as i32,
                phase: phase as i32,
                retained_bytes: Some(1),
                provenance: Vec::new(),
            }),
            ..Default::default()
        };
        assert!(
            cleanup_text(Some(&state)).contains(&format!("cleanup_phase={name}")),
            "{name}"
        );
    }

    // An unnamed or unknown number is not one of the three, so it gets no name.
    // Only the phase is unnamed: the group is available, so its size and its
    // provenance are still observations.
    for phase in [pb::CleanupPhase::Unspecified as i32, 99] {
        let state = pb::VsRuntime {
            cleanup: Some(pb::CleanupStatus {
                availability: pb::Availability::Available as i32,
                phase,
                retained_bytes: Some(1),
                provenance: vec![7],
            }),
            ..Default::default()
        };
        assert_eq!(
            cleanup_text(Some(&state)),
            "cleanup=available cleanup_phase=- retained_bytes=1 provenance=Bw==",
            "phase {phase}"
        );
    }

    // An absent group and an absent runtime observed nothing at all.
    assert_eq!(
        cleanup_text(Some(&pb::VsRuntime::default())),
        "cleanup=- cleanup_phase=- retained_bytes=- provenance=-"
    );
    assert_eq!(
        cleanup_text(None),
        "cleanup=- cleanup_phase=- retained_bytes=- provenance=-"
    );
}

#[test]
fn test_inventory_names_obey_f01() {
    // F01: exactly [A-Za-z0-9_.-], 1..255 ASCII bytes.
    for name in ["a", "SVC.example.", "vs_0-1", &"a".repeat(255)] {
        assert_eq!(
            name_identity(name, "inventory page at position 1"),
            Ok(()),
            "{name:?} must be accepted"
        );
    }
    for name in ["", "vs 0", "vs0/1", "vs\u{00e9}"] {
        assert!(
            name_identity(name, "inventory page at position 1").is_err(),
            "{name:?} must be refused"
        );
    }
    let error = name_identity(&"a".repeat(256), "inventory page at position 3").unwrap_err();
    assert!(error.contains("256-byte name"), "{error}");
    assert!(error.contains("position 3"), "{error}");
    let error = name_identity("vs 0", "inventory page at position 2").unwrap_err();
    assert!(error.contains("[A-Za-z0-9_.-]"), "{error}");
}

#[test]
fn test_snapshot_chain_bounds_both_accepted_identities() {
    // F28 gives a returned incarnation and a returned token 1..256 bytes each,
    // and F30 requires both on every page. The two fields are checked apart, so
    // a page that names one of them badly cannot assemble a document.
    let export = vs_export();
    let bytes = export.encode_to_vec();
    let total = bytes.len() as u64;

    for length in [1usize, 256] {
        let identity = pb::AcceptedVersion {
            incarnation: vec![7; length],
            token: vec![8; length],
        };
        let mut chain = SnapshotChain::new();
        assert!(
            chain.push(page(&identity, total, 0, &bytes, true, &[])).is_ok(),
            "a {length}-byte identity is inside the domain"
        );
    }

    for length in [0usize, 257] {
        let identity = pb::AcceptedVersion {
            incarnation: vec![7; length],
            token: vec![8],
        };
        let mut chain = SnapshotChain::new();
        let error = chain.push(page(&identity, total, 0, &bytes, true, &[])).unwrap_err();
        assert!(error.contains("accepted incarnation"), "{error}");

        let identity = pb::AcceptedVersion {
            incarnation: vec![7],
            token: vec![8; length],
        };
        let mut chain = SnapshotChain::new();
        let error = chain.push(page(&identity, total, 0, &bytes, true, &[])).unwrap_err();
        assert!(error.contains("accepted token"), "{error}");
    }
}

#[test]
fn test_the_inventory_requests_carry_the_requested_limit() {
    // A page size the caller asked for has to reach the wire: sending the
    // default instead pages at the server's size and looks like a working run.
    let cmd = ListCmd { cursor: None, limit: 500 };
    assert_eq!(list_services_request(&cmd).unwrap().limit, 500);
    assert_eq!(list_module_configs_request(&cmd).unwrap().limit, 500);

    let virtual_services = ListVirtualServicesCmd {
        parent: None,
        parent_incarnation: None,
        cursor: None,
        limit: 500,
    };
    assert_eq!(list_virtual_services_request(&virtual_services).unwrap().limit, 500);
}

#[test]
fn test_an_empty_provenance_prints_nothing_after_the_separator() {
    // The line reports an absent provenance as nothing after the `=`, which is
    // what the README promises; inventing a `-` here would read as an
    // observation the page never made.
    let state = pb::VsRuntime {
        cleanup: Some(pb::CleanupStatus {
            availability: pb::Availability::Available as i32,
            phase: pb::CleanupPhase::Expiry as i32,
            retained_bytes: Some(0),
            provenance: Vec::new(),
        }),
        ..Default::default()
    };
    assert_eq!(
        cleanup_text(Some(&state)),
        "cleanup=available cleanup_phase=expiry retained_bytes=0 provenance="
    );
}

#[test]
fn test_an_accepted_export_is_held_to_the_same_domains_as_a_page() {
    // The export re-emits a write document, so a value the writer could never
    // send must not read back: the identities and the port are the ones a
    // status page refuses too.
    let export =
        |parent_name: &str, parent_incarnation: Vec<u8>, port: Option<u32>, address: Vec<u8>| pb::VirtualService {
            name: "vs0".to_owned(),
            key: Some(pb::VsKey {
                vip: vec![192, 0, 2, 10],
                protocol: None,
                port: None,
            }),
            parent: Some(pb::ObjectRef {
                name: parent_name.to_owned(),
                incarnation: parent_incarnation,
            }),
            reals: Some(pb::RealList {
                members: vec![pb::Real {
                    key: Some(pb::RealKey { destination_address: address, port }),
                    initial_weight: None,
                    metadata: None,
                }],
            }),
            ..Default::default()
        };

    let whole = export("parent", vec![1], Some(65535), vec![192, 0, 2, 20]);
    let document = VirtualServiceDocument::from_message(whole).expect("a whole export reads back");
    assert_eq!(document.parent.incarnation, "AQ==");
    assert_eq!(document.reals[0].port, Some(65535));

    let at_the_limit = export("parent", vec![7; 256], None, vec![192, 0, 2, 20]);
    assert!(
        VirtualServiceDocument::from_message(at_the_limit).is_ok(),
        "256 bytes is inside the domain"
    );

    let error =
        VirtualServiceDocument::from_message(export("parent", Vec::new(), None, vec![192, 0, 2, 20])).unwrap_err();
    assert!(error.contains("empty parent incarnation"), "{error}");

    let error =
        VirtualServiceDocument::from_message(export("parent", vec![7; 257], None, vec![192, 0, 2, 20])).unwrap_err();
    assert!(error.contains("257-byte parent incarnation"), "{error}");

    let error = VirtualServiceDocument::from_message(export("", vec![1], None, vec![192, 0, 2, 20])).unwrap_err();
    assert!(error.contains("empty name"), "{error}");

    let error =
        VirtualServiceDocument::from_message(export("bad name", vec![1], None, vec![192, 0, 2, 20])).unwrap_err();
    assert!(error.contains("[A-Za-z0-9_.-]"), "{error}");

    let error =
        VirtualServiceDocument::from_message(export("parent", vec![1], Some(65536), vec![192, 0, 2, 20])).unwrap_err();
    assert!(error.contains("port outside 0..65535"), "{error}");

    let error = VirtualServiceDocument::from_message(export("parent", vec![1], None, vec![192, 0, 2])).unwrap_err();
    assert!(error.contains("3-byte address"), "{error}");
}

#[test]
fn test_service_policy_modes() {
    use super::v2::policy_mode;
    assert_eq!(policy_mode(None).unwrap(), "unbound");
    let mut binding = pb::PolicyBinding {
        deny_all: Some(true),
        ..Default::default()
    };
    assert_eq!(policy_mode(Some(&binding)).unwrap(), "deny_all");
    binding.rules.push(Default::default());
    assert!(policy_mode(Some(&binding)).is_err());
    binding.deny_all = None;
    assert_eq!(policy_mode(Some(&binding)).unwrap(), "rules");
}
