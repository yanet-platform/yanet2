//! Wire-shape tests of the v2 command surface.
//!
//! They pin the request the CLI builds from a document, so a change to a field
//! name or an enum mapping fails here instead of at the first real call.

use prost::Message;

use super::v2::{
    AcceptedReal, EncapsulationDocument, ListCmd, ListVirtualServicesCmd, ModuleConfigDocument, ModuleConfigStatusCmd,
    SchedulerDocument, ServiceDocument, ServiceExport, ServiceStatusCmd, SessionsCmd, SnapshotChain,
    StateTargetsDocument, TransportDocument, V2Cmd, VirtualServiceDocument, VirtualServiceStatusCmd, VsExport,
    WeightTargetsDocument, address_text, cleanup_text, comment_text, continuation, cursor, decode_bytes, encode_bytes,
    inventory, inventory_hint, inventory_rows, list_hint, list_module_configs_request, list_services_request,
    list_virtual_services_request, module_config_status_request, name_identity, page_object, parent_filter, port_text,
    publication_status, publication_text, read_document, request_identity, request_name, retained_cleanup,
    runtime_text, service_status_request, session_clock, session_hint, session_page_identity, session_record_identity,
    session_row, session_row_text, session_rows, sessions, sessions_request, status_continuation, status_hint,
    virtual_service_status, virtual_service_status_request,
};
use crate::{document, l3bpb_v2 as pb};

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
    let (parsed, warnings) = document::parse::<VirtualServiceDocument>(SERVICE, false).unwrap();
    assert!(warnings.is_empty(), "{warnings:?}");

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
    assert_eq!(reals[0].metadata.as_deref(), Some("first"));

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
session_timeouts: {}
";
    let (parsed, _) = document::parse::<VirtualServiceDocument>(minimal, false).unwrap();
    let message = parsed.into_message("vs-b").unwrap();

    assert_eq!(message.key.unwrap().vip.len(), 16);
    assert_eq!(message.scheduler, None);
    assert_eq!(message.encapsulation, None);
    assert_eq!(message.source_base_ipv4, None);
    assert_eq!(message.max_session_slots, None);
    assert_eq!(message.reals.unwrap().members.len(), 0);
}

#[test]
fn test_service_document_rejects_unknown_field_in_strict_mode() {
    let extended = format!("{SERVICE}future: VALUE");
    let error = document::parse::<VirtualServiceDocument>(&extended, true).unwrap_err();
    assert!(error.contains("future"), "{error}");
}

#[test]
fn test_module_document_maps_bindings() {
    let document = "\
bindings:
  - name: vs-a
    incarnation: Cgs=
  - name: vs-b
    incarnation: DA==
metadata: fixture
";
    let (parsed, _) = document::parse::<ModuleConfigDocument>(document, false).unwrap();
    let message = parsed.into_message("module-a").unwrap();

    assert_eq!(message.name, "module-a");
    let members = message.bindings.unwrap().members;
    assert_eq!(members.len(), 2);
    assert_eq!(members[1].incarnation, vec![0x0c]);
    assert_eq!(message.metadata.as_deref(), Some("fixture"));
}

#[test]
fn test_service_policy_selects_one_branch() {
    let (deny, _) =
        document::parse::<ServiceDocument>("source: AP8=\nkey: Cg==\nrevision: Ag==\ndeny_all: true\n", false).unwrap();
    let policy = deny.into_message().unwrap();
    assert_eq!(policy.source, vec![0x00, 0xff]);
    assert_eq!(policy.key, vec![0x0a]);
    assert_eq!(policy.revision, vec![0x02]);
    assert!(matches!(
        policy.policy,
        Some(crate::l3bpb_v2::policy_binding::Policy::DenyAll(()))
    ));

    let (rules, _) = document::parse::<ServiceDocument>("source: AA==\nkey: Cg==\nrevision: Ag==\n", false).unwrap();
    let error = rules.into_message().unwrap_err();
    assert!(error.contains("deny_all"), "{error}");

    let (malformed, _) =
        document::parse::<ServiceDocument>("source: zzzzz\nkey: Cg==\nrevision: Ag==\ndeny_all: true\n", false)
            .unwrap();
    let error = malformed.into_message().unwrap_err();
    assert!(error.contains("source must be base64 encoded"), "{error}");
}

#[test]
fn test_target_documents_map_real_references() {
    let state = "\
targets:
  - real: {destination: 10.0.0.1, port: 8080, incarnation: Cg==}
    enabled: false
";
    let (parsed, _) = document::parse::<StateTargetsDocument>(state, false).unwrap();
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
    let (parsed, _) = document::parse::<WeightTargetsDocument>(weight, false).unwrap();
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
    let (parsed, _) = document::parse::<VirtualServiceDocument>(FULL_SERVICE, false).unwrap();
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
    let policy = pb::PolicyBinding {
        source: vec![1],
        key: vec![2],
        revision: vec![3],
        policy: Some(pb::policy_binding::Policy::DenyAll(())),
    };
    let out_of_order = [
        ServiceExport {
            name: String::new(),
            policy: Some(policy),
        }
        .encode_to_vec(),
        ServiceExport { name: "svc".to_owned(), policy: None }.encode_to_vec(),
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

    let mut unknown = ServiceExport { name: "svc".to_owned(), policy: None }.encode_to_vec();
    unknown.extend_from_slice(&[0x50, 0x00]);

    // A duplicated field decodes last-wins and re-encodes once.
    let duplicated = [
        ServiceExport { name: "a".to_owned(), policy: None }.encode_to_vec(),
        ServiceExport { name: "b".to_owned(), policy: None }.encode_to_vec(),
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
    let (parsed, _) = document::parse::<VirtualServiceDocument>(FULL_SERVICE, false).unwrap();
    let message = parsed.into_message("vs-a").unwrap();

    let rebuilt = VirtualServiceDocument::from_message(message.clone()).unwrap();
    let yaml = serde_yaml::to_string(&rebuilt).unwrap();
    assert!(yaml.contains("incarnation: Cgs="), "{yaml}");
    assert_eq!(rebuilt.into_message("vs-a").unwrap(), message);

    let (strict, warnings) = document::parse::<VirtualServiceDocument>(&yaml, true).unwrap();
    assert!(warnings.is_empty(), "{warnings:?}");
    assert_eq!(strict.into_message("vs-a").unwrap(), message);
}

#[test]
fn test_module_config_descriptor_round_trips_through_update_input() {
    const DOCUMENT: &str = "\
bindings:
  - name: a
    incarnation: Cg==
  - name: b
    incarnation: Cw==
metadata: fixture
";
    let (parsed, _) = document::parse::<ModuleConfigDocument>(DOCUMENT, false).unwrap();
    let message = parsed.into_message("cfg").unwrap();

    let rebuilt = ModuleConfigDocument::from_message(message.clone()).unwrap();
    let yaml = serde_yaml::to_string(&rebuilt).unwrap();
    assert_eq!(rebuilt.into_message("cfg").unwrap(), message);

    let (strict, _) = document::parse::<ModuleConfigDocument>(&yaml, true).unwrap();
    assert_eq!(strict.into_message("cfg").unwrap(), message);
}

#[test]
fn test_service_descriptor_round_trips_empty_policy() {
    let (parsed, _) =
        document::parse::<ServiceDocument>("source: AP8=\nkey: Cg==\nrevision: Ag==\ndeny_all: true\n", false).unwrap();
    let policy = parsed.into_message().unwrap();

    let rebuilt = ServiceDocument::from_message(policy.clone()).unwrap();
    let yaml = serde_yaml::to_string(&rebuilt).unwrap();
    assert_eq!(rebuilt.into_message().unwrap(), policy);

    let (strict, _) = document::parse::<ServiceDocument>(&yaml, true).unwrap();
    assert_eq!(strict.into_message().unwrap(), policy);

    let rules = pb::PolicyBinding {
        source: Vec::new(),
        key: Vec::new(),
        revision: Vec::new(),
        policy: Some(pb::policy_binding::Policy::Rules(pb::NativeRules::default())),
    };
    let error = ServiceDocument::from_message(rules).unwrap_err();
    assert!(error.contains("rules"), "{error}");
}

#[test]
fn test_virtual_service_from_message_refuses_unknown_enum_values() {
    let (parsed, _) = document::parse::<VirtualServiceDocument>(FULL_SERVICE, false).unwrap();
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

/// A service document with both policy branches exercised: an IPv4 host rule
/// with a counter and a port interval, and an IPv6 catch-all pass rule.
const SERVICE_RULES: &str = "\
source: AP8=
key: Cg==
revision: Ag==
rules:
  - counter: web
    actions:
      - kind: ACTION_KIND_COUNT
      - kind: ACTION_KIND_PASS
    sources4: [10.0.0.0/8]
    destinations4: [0.0.0.0/0]
    proto_ranges: [{from: 6, to: 6}]
    dst_port_ranges: [{from: 80, to: 80}]
  - counter: v6-any
    actions: [{}]
    sources6: ['2001:db8::/32']
    destinations6: ['::/0']
";

#[test]
fn test_service_rules_round_trip_without_loss() {
    let (parsed, _) = document::parse::<ServiceDocument>(SERVICE_RULES, true).unwrap();
    let policy = parsed.into_message().unwrap();

    let rules = match policy.policy.as_ref() {
        Some(crate::l3bpb_v2::policy_binding::Policy::Rules(native)) => &native.rules,
        other => panic!("not a rules policy: {other:?}"),
    };
    assert_eq!(rules.len(), 2);
    assert_eq!(rules[0].counter, "web");
    assert_eq!(rules[0].actions.len(), 2);
    // Native networks keep their masked form and family.
    assert_eq!(rules[0].sources4[0].to_string(), "10.0.0.0/8");
    assert_eq!(rules[1].sources6[0].to_string(), "2001:db8::/32");
    assert_eq!(rules[1].actions.len(), 1);
    assert_eq!(rules[1].actions[0].kind, 0);

    let rebuilt = ServiceDocument::from_message(policy.clone()).unwrap();
    let yaml = serde_yaml::to_string(&rebuilt).unwrap();
    let (strict, warnings) = document::parse::<ServiceDocument>(&yaml, true).unwrap();
    assert!(warnings.is_empty(), "{warnings:?}");
    assert_eq!(strict.into_message().unwrap(), policy);
}

#[test]
fn test_service_rules_reject_content_outside_the_subset() {
    let head = "source: AA==\nkey: Cg==\nrevision: Ag==\n";
    let cases: &[(&str, &str, &str)] = &[
        ("an empty list", "rules: []", "rules must not be empty"),
        (
            "a missing counter",
            "rules:\n  - actions: [{}]",
            "counter must be 1..127 bytes without NUL",
        ),
        (
            "a repeated counter",
            "rules:\n  - counter: a\n    actions: [{}]\n  - counter: a\n    actions: [{}]",
            "repeats an earlier rule",
        ),
        (
            "an unsupported action",
            "rules:\n  - counter: a\n    actions: [{kind: ACTION_KIND_LOG}]",
            "is not part of a service policy",
        ),
        (
            "an unsupported action by number",
            "rules:\n  - counter: a\n    actions: [{kind: 4}]",
            "is not part of a service policy",
        ),
        (
            "a device set",
            "rules:\n  - counter: a\n    actions: [{}]\n    devices: [{name: eth0}]",
            "devices is not part of a service policy",
        ),
        (
            "a vlan range",
            "rules:\n  - counter: a\n    actions: [{}]\n    vlan_ranges: [{from: 1, to: 2}]",
            "vlan_ranges is not part of a service policy",
        ),
        (
            "one family side",
            "rules:\n  - counter: a\n    actions: [{}]\n    sources4: [10.0.0.0/8]",
            "sources4 and destinations4 are either both empty or both stated",
        ),
        (
            "restrictions without networks",
            "rules:\n  - counter: a\n    actions: [{}]\n    proto_ranges: [{from: 6, to: 6}]",
            "a rule without networks cannot carry",
        ),
        (
            "an unknown fragment kind",
            "rules:\n  - counter: a\n    actions: [{}]\n    fragment: {kind: 9}",
            "fragment kind 9 is not Any, None or Frag",
        ),
        (
            "a reversed port interval",
            "rules:\n  - counter: a\n    actions: [{}]\n    sources4: [10.0.0.0/8]\n    destinations4: [0.0.0.0/0]\n    dst_port_ranges: [{from: 90, to: 80}]",
            "dst_port_ranges[0] is not an ordered 0..65535 interval",
        ),
        (
            "a port range above the domain",
            "rules:\n  - counter: a\n    actions: [{}]\n    sources4: [10.0.0.0/8]\n    destinations4: [0.0.0.0/0]\n    src_port_ranges: [{from: 1, to: 70000}]",
            "src_port_ranges[0] is not an ordered 0..65535 interval",
        ),
        (
            "a reversed protocol interval",
            "rules:\n  - counter: a\n    actions: [{}]\n    sources4: [10.0.0.0/8]\n    destinations4: [0.0.0.0/0]\n    proto_ranges: [{from: 17, to: 6}]",
            "proto_ranges[0] is not an ordered 0..65535 interval",
        ),
        (
            "port restrictions without networks",
            "rules:\n  - counter: a\n    actions: [{}]\n    dst_port_ranges: [{from: 80, to: 80}]",
            "a rule without networks cannot carry",
        ),
        (
            "fragment restrictions without networks",
            "rules:\n  - counter: a\n    actions: [{}]\n    fragment: {kind: 1}",
            "a rule without networks cannot carry",
        ),
        (
            "one IPv6 family side",
            "rules:\n  - counter: a\n    actions: [{}]\n    sources6: ['2001:db8::/32']",
            "sources6 and destinations6 are either both empty or both stated",
        ),
        (
            "a non-contiguous IPv4 mask",
            "rules:\n  - counter: a\n    actions: [{}]\n    sources4: [10.1.2.3/255.0.255.0]\n    destinations4: [0.0.0.0/0]",
            "an IPv4 mask is not a contiguous prefix",
        ),
        (
            "a holey IPv6 mask",
            "rules:\n  - counter: a\n    actions: [{}]\n    sources6: ['2001:db8::/ffff:0:ffff::']\n    destinations6: ['::/0']",
            "an IPv6 mask is not a bi-contiguous prefix",
        ),
        (
            "nine actions",
            "rules:\n  - counter: a\n    actions: [{}, {}, {}, {}, {}, {}, {}, {}, {}]",
            "at most 8 actions",
        ),
        (
            "both policy branches",
            "deny_all: true\nrules: [{counter: a, actions: [{}]}]",
            "selects one branch",
        ),
        ("deny_all false", "deny_all: false", "false is not a policy choice"),
    ];

    for (name, body, want) in cases {
        let text = format!("{head}{body}\n");
        let (parsed, _) = document::parse::<ServiceDocument>(&text, true).unwrap_or_else(|err| panic!("{name}: {err}"));
        let error = parsed.into_message().unwrap_err();
        assert!(error.contains(want), "{name}: {error}");
    }
}

#[test]
fn test_service_rules_counter_bounds() {
    let head = "source: AA==\nkey: Cg==\nrevision: Ag==\n";
    let counter = |length: usize| {
        format!(
            "{head}rules:\n  - counter: {}\n    actions: [{{}}]\n",
            "a".repeat(length)
        )
    };

    let (parsed, _) = document::parse::<ServiceDocument>(&counter(127), true).unwrap();
    assert!(parsed.into_message().is_ok());

    let (parsed, _) = document::parse::<ServiceDocument>(&counter(128), true).unwrap();
    let error = parsed.into_message().unwrap_err();
    assert!(error.contains("counter must be 1..127 bytes without NUL"), "{error}");

    // A NUL inside the counter is rejected even though the length fits.
    let text = format!("{head}rules:\n  - counter: \"a\\0b\"\n    actions: [{{}}]\n");
    let (parsed, _) = document::parse::<ServiceDocument>(&text, true).unwrap();
    let error = parsed.into_message().unwrap_err();
    assert!(error.contains("counter must be 1..127 bytes without NUL"), "{error}");
}

#[test]
fn test_service_rules_accept_their_whole_subset() {
    // The accept side, where over-strictness would be as wrong as
    // over-acceptance: null lists, `actions: [{kind: null}]`, an explicit
    // Any fragment, a bi-contiguous IPv6 mask that is not a global prefix,
    // and a complete family with a constrained port side.
    let text = "\
source: AA==
key: Cg==
revision: Ag==
rules:
  - counter: a
    actions: null
    sources4: [10.0.0.0/8]
    destinations4: [0.0.0.0/0]
    dst_port_ranges: [{from: 80, to: 80}]
    fragment: {kind: 0}
  - counter: b
    actions: [{kind: null}]
    sources6: ['2001:db8::/ffff:ffff:0:0:ffff:ffff:0:0']
    destinations6: ['::/0']
";
    let (parsed, _) = document::parse::<ServiceDocument>(text, true).unwrap();
    let policy = parsed.into_message().unwrap();
    let rules = match policy.policy.as_ref() {
        Some(crate::l3bpb_v2::policy_binding::Policy::Rules(native)) => &native.rules,
        other => panic!("not a rules policy: {other:?}"),
    };
    assert!(rules[0].actions.is_empty());
    assert_eq!(rules[0].fragment.as_ref().map(|fragment| fragment.kind), Some(0));
    assert_eq!(rules[1].actions[0].kind, 0);

    let rebuilt = ServiceDocument::from_message(policy.clone()).unwrap();
    let yaml = serde_yaml::to_string(&rebuilt).unwrap();
    let (strict, warnings) = document::parse::<ServiceDocument>(&yaml, true).unwrap();
    assert!(warnings.is_empty(), "{warnings:?}");
    assert_eq!(strict.into_message().unwrap(), policy);
}

#[test]
fn test_service_rules_accept_explicit_null_everywhere() {
    // Section 14 normalizes absent, null and `[]` alike for every list and for
    // `fragment`, and reads a null range endpoint as 0. The strict parser is
    // the production input path, so this is the writer's real entry.
    let text = "\
source: AA==
key: Cg==
revision: Ag==
rules:
  - counter: lists
    actions: null
    devices: null
    vlan_ranges: null
    sources4: null
    sources6: null
    destinations4: null
    destinations6: null
    proto_ranges: null
    src_port_ranges: null
    dst_port_ranges: null
    fragment: null
  - counter: endpoints
    actions: [{kind: null}]
    sources4: [10.0.0.0/8]
    destinations4: [0.0.0.0/0]
    proto_ranges: [{from: null, to: null}]
    dst_port_ranges: [{from: null, to: null}]
    fragment: {kind: null}
";
    let (parsed, warnings) = document::parse::<ServiceDocument>(text, true).unwrap();
    assert!(warnings.is_empty(), "{warnings:?}");
    let policy = parsed.into_message().unwrap();
    let rules = match policy.policy.as_ref() {
        Some(crate::l3bpb_v2::policy_binding::Policy::Rules(native)) => &native.rules,
        other => panic!("not a rules policy: {other:?}"),
    };

    let lists = &rules[0];
    assert!(lists.actions.is_empty());
    assert!(lists.devices.is_empty());
    assert!(lists.vlan_ranges.is_empty());
    assert!(lists.sources4.is_empty() && lists.destinations4.is_empty());
    assert!(lists.sources6.is_empty() && lists.destinations6.is_empty());
    assert!(lists.proto_ranges.is_empty());
    assert!(lists.src_port_ranges.is_empty() && lists.dst_port_ranges.is_empty());
    assert!(lists.fragment.is_none());

    let endpoints = &rules[1];
    assert_eq!(endpoints.actions[0].kind, 0);
    assert_eq!(endpoints.proto_ranges[0].from, 0);
    assert_eq!(endpoints.proto_ranges[0].to, 0);
    assert_eq!(endpoints.dst_port_ranges[0].from, 0);
    assert_eq!(endpoints.dst_port_ranges[0].to, 0);
    assert_eq!(endpoints.fragment.as_ref().map(|fragment| fragment.kind), Some(0));

    // A null list is empty on the wire, so the export drops it and re-reading
    // restores the same message rather than a different one.
    let rebuilt = ServiceDocument::from_message(policy.clone()).unwrap();
    let yaml = serde_yaml::to_string(&rebuilt).unwrap();
    let (strict, warnings) = document::parse::<ServiceDocument>(&yaml, true).unwrap();
    assert!(warnings.is_empty(), "{warnings:?}");
    assert_eq!(strict.into_message().unwrap(), policy);
}

#[test]
fn test_service_rules_reject_a_null_counter() {
    // Section 14: a missing, null or empty counter rejects. Only the null
    // literal is new here; the name stays expressible when quoted.
    let head = "source: AA==\nkey: Cg==\nrevision: Ag==\n";
    for body in [
        "counter: null",
        "counter: Null",
        "counter: NULL",
        "counter: ~",
        "counter:",
    ] {
        let text = format!("{head}rules:\n  - {body}\n    actions: [{{}}]\n");
        let error = document::parse::<ServiceDocument>(&text, true).unwrap_err();
        assert!(error.contains("a required string must not be null"), "{body}: {error}");
    }

    let text = format!("{head}rules:\n  - counter: \"null\"\n    actions: [{{}}]\n");
    let (parsed, _) = document::parse::<ServiceDocument>(&text, true).unwrap();
    let policy = parsed.into_message().unwrap();
    let rules = match policy.policy.as_ref() {
        Some(crate::l3bpb_v2::policy_binding::Policy::Rules(native)) => &native.rules,
        other => panic!("not a rules policy: {other:?}"),
    };
    assert_eq!(rules[0].counter, "null");
}

#[test]
fn test_service_identities_reject_a_null_literal() {
    // Section 14 rejects a null identity. Quoted, `null` stays the name it is,
    // and its base64 is a real identity rather than a decoding accident.
    for field in ["source", "key", "revision"] {
        let mut lines = Vec::new();
        for name in ["source", "key", "revision"] {
            lines.push(if name == field {
                format!("{name}: null")
            } else {
                format!("{name}: AA==")
            });
        }
        lines.push("deny_all: true".to_owned());
        let document = lines.join("\n") + "\n";
        let error = document::parse::<ServiceDocument>(&document, true).unwrap_err();
        assert!(error.contains("a required string must not be null"), "{field}: {error}");
    }

    let text = "source: \"null\"\nkey: \"null\"\nrevision: \"null\"\ndeny_all: true\n";
    let (parsed, warnings) = document::parse::<ServiceDocument>(text, true).unwrap();
    assert!(warnings.is_empty(), "{warnings:?}");
    let policy = parsed.into_message().unwrap();
    let quoted = vec![0x9e, 0xe9, 0x65];
    assert_eq!(policy.source, quoted);
    assert_eq!(policy.key, quoted);
    assert_eq!(policy.revision, quoted);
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
        let error = document::parse::<VirtualServiceDocument>(&text, true).unwrap_err();
        assert!(
            error.contains("a required string must not be null"),
            "{parent}: {error}"
        );
    }

    let targets = "targets:\n  - real:\n      destination: 10.0.0.1\n      incarnation: null\n    enabled: true\n";
    let error = document::parse::<StateTargetsDocument>(targets, true).unwrap_err();
    assert!(error.contains("a required string must not be null"), "{error}");

    let text = "key:\n  vip: 10.0.0.1\nparent:\n  name: \"null\"\n  incarnation: AA==\nsession_timeouts: {}\n";
    let (parsed, warnings) = document::parse::<VirtualServiceDocument>(text, true).unwrap();
    assert!(warnings.is_empty(), "{warnings:?}");
    assert_eq!(parsed.parent.name, "null");
    assert_eq!(parsed.parent.incarnation, "AA==");
}

#[test]
fn test_service_rules_reject_an_empty_network() {
    // A network without address or mask is not a wildcard, and the contract
    // requires both nested messages.
    let text = "\
source: AA==
key: Cg==
revision: Ag==
rules:
  - counter: a
    actions: [{}]
    sources4: [{}]
    destinations4: [0.0.0.0/0]
";
    // The compact native grammar is a string, so an empty map never reaches
    // the mask checks: it is refused while the document is decoded.
    let error = document::parse::<ServiceDocument>(text, true).unwrap_err();
    assert!(error.contains("sources4[0]"), "{error}");
}

#[test]
fn test_service_export_refuses_a_network_it_cannot_render() {
    // A rule accepted elsewhere may carry a network without a mask; the
    // shared adapter would render it as the literal `invalid`, so the export
    // refuses instead of emitting a document this CLI cannot read back.
    let rule = crate::aclpb_v1::Rule {
        counter: "a".to_owned(),
        actions: vec![crate::aclpb_v1::Action { kind: 0 }],
        sources4: vec![commonpb::pb::IPv4Network {
            addr: Some(commonpb::pb::IPv4Address { addr: 0x0a00_0001 }),
            mask: None,
        }],
        destinations4: vec![commonpb::pb::IPv4Network {
            addr: Some(commonpb::pb::IPv4Address { addr: 0 }),
            mask: Some(commonpb::pb::IPv4Address { addr: 0 }),
        }],
        ..Default::default()
    };
    let policy = pb::PolicyBinding {
        source: vec![0x01],
        key: vec![0x02],
        revision: vec![0x03],
        policy: Some(pb::policy_binding::Policy::Rules(pb::NativeRules { rules: vec![rule] })),
    };

    let error = ServiceDocument::from_message(policy).unwrap_err();
    assert!(error.contains("cannot be rendered and read back"), "{error}");

    // The same refusal for an address-less network and for IPv6.
    let zero4 = || commonpb::pb::IPv4Network {
        addr: Some(commonpb::pb::IPv4Address { addr: 0 }),
        mask: Some(commonpb::pb::IPv4Address { addr: 0 }),
    };
    let zero6 = || commonpb::pb::IPv6Network {
        addr: Some(commonpb::pb::IPv6Address { hi: 0, lo: 0 }),
        mask: Some(commonpb::pb::IPv6Address { hi: 0, lo: 0 }),
    };
    let cases = [
        crate::aclpb_v1::Rule {
            counter: "a".to_owned(),
            actions: vec![crate::aclpb_v1::Action { kind: 0 }],
            sources4: vec![commonpb::pb::IPv4Network {
                addr: None,
                mask: Some(commonpb::pb::IPv4Address { addr: 0 }),
            }],
            destinations4: vec![zero4()],
            ..Default::default()
        },
        crate::aclpb_v1::Rule {
            counter: "a".to_owned(),
            actions: vec![crate::aclpb_v1::Action { kind: 0 }],
            sources6: vec![commonpb::pb::IPv6Network {
                addr: Some(commonpb::pb::IPv6Address { hi: 0, lo: 1 }),
                mask: None,
            }],
            destinations6: vec![zero6()],
            ..Default::default()
        },
    ];
    for rule in cases {
        let policy = pb::PolicyBinding {
            source: vec![0x01],
            key: vec![0x02],
            revision: vec![0x03],
            policy: Some(pb::policy_binding::Policy::Rules(pb::NativeRules { rules: vec![rule] })),
        };
        let error = ServiceDocument::from_message(policy).unwrap_err();
        assert!(error.contains("cannot be rendered and read back"), "{error}");
    }
}

#[test]
fn test_service_rules_reject_unknown_rule_keys() {
    let text = "source: AA==\nkey: Cg==\nrevision: Ag==\n\
rules:\n  - counter: a\n    actions: [{}]\n    fwtable_name_v4: state\n";
    let error = document::parse::<ServiceDocument>(text, true).unwrap_err();
    assert!(error.contains("unknown field"), "{error}");

    // A textual key rejects even when its value is null.
    let text = "source: AA==\nkey: Cg==\nrevision: Ag==\n\nrules:\n  - counter: a\n    actions: [{}]\n    fwtable_name_v4: null\n";
    let error = document::parse::<ServiceDocument>(text, true).unwrap_err();
    assert!(error.contains("unknown field"), "{error}");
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
    assert_eq!(session_row_text(&portless), "tcp\t10.0.0.1\t-\t10.0.0.2\t-\t\t7");
    assert_eq!(session_row_text(&zero), "tcp\t10.0.0.1\t0\t10.0.0.2\t0\t\t7");
    assert_eq!(session_row_text(&specific), "tcp\t10.0.0.1\t1234\t10.0.0.2\t80\t\t7");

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
    assert!(inventory(None, None).unwrap_err().contains("carries no page"));
    assert!(sessions(None, "vs0").unwrap_err().contains("carries no page"));
    assert!(
        virtual_service_status("get-virtual-service-status", None, "vs0", None)
            .unwrap_err()
            .contains("carries no page")
    );
    assert!(
        publication_status("get-service-status", None, "svc")
            .unwrap_err()
            .contains("carries no page")
    );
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
    let head = "key:\n  vip: 10.0.0.1\nparent: {name: parent, incarnation: Cg==}\n";
    for body in ["", "session_timeouts: null\n", "session_timeouts: {}\n"] {
        let text = format!("{head}{body}");
        let (parsed, warnings) =
            document::parse::<VirtualServiceDocument>(&text, true).unwrap_or_else(|err| panic!("{body:?}: {err}"));
        assert!(warnings.is_empty(), "{body:?}: {warnings:?}");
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
    let (parsed, _) = document::parse::<VirtualServiceDocument>(&text, true).unwrap();
    let timeouts = parsed.into_message("vs").unwrap().session_timeouts.unwrap();
    assert_eq!(timeouts.tcp, Some(0));
    assert_eq!(timeouts.udp, Some(60000));

    for body in ["session_timeouts: 5\n", "session_timeouts: [1, 2]\n"] {
        let text = format!("{head}{body}");
        assert!(
            document::parse::<VirtualServiceDocument>(&text, true).is_err(),
            "{body:?}"
        );
    }

    // This field is the only one with its own deserializer, so an unknown
    // child must still be refused rather than dropped by the strict parser.
    let text = format!("{head}session_timeouts:\n  future: 1\n");
    assert!(document::parse::<VirtualServiceDocument>(&text, true).is_err());
}

#[test]
fn test_module_config_document_has_no_session_timeouts() {
    // A v2 module-config document has no such field, so a strict write input
    // rejects it instead of accepting a document that means something else.
    let text = "bindings: []\nsession_timeouts: {}\n";
    let error = document::parse::<ModuleConfigDocument>(text, true).unwrap_err();
    assert!(error.contains("session_timeouts"), "{error}");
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

    let module_config = ModuleConfigStatusCmd {
        name: "a b".to_owned(),
        cursor: None,
        limit: 0,
    };
    let error = module_config_status_request(&module_config).unwrap_err();
    assert!(error.contains("[A-Za-z0-9_.-]"), "{error}");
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
    let error = virtual_service_status("get-virtual-service-status", Some(status.clone()), "vs1", None).unwrap_err();
    assert!(error.contains("names another object than vs1"), "{error}");
    // The renderer passes the pinned incarnation through to the gate.
    let error = virtual_service_status("get-virtual-service-status", Some(status), "vs0", Some(&[9])).unwrap_err();
    assert!(error.contains("another incarnation"), "{error}");

    let publication = pb::PublicationStatusPage {
        object: Some(reference),
        ..Default::default()
    };
    let error = publication_status("get-service-status", Some(publication), "svc1").unwrap_err();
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
            "get-virtual-service-status",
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
            "get-service-status",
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
    assert_eq!(
        virtual_service_status("get-virtual-service-status", Some(page.clone()), "vs0", None),
        Ok(())
    );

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
    assert_eq!(
        virtual_service_status("get-virtual-service-status", Some(valid_real), "vs0", None),
        Ok(())
    );

    // O16: a group that is present but names no real is refused instead of
    // counted.
    let no_real_identity = pb::VsStatusPage {
        reals: vec![pb::RealRuntime { real: None, ..Default::default() }],
        ..page.clone()
    };
    let error = virtual_service_status("get-virtual-service-status", Some(no_real_identity), "vs0", None).unwrap_err();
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
    let error =
        virtual_service_status("get-virtual-service-status", Some(no_real_incarnation), "vs0", None).unwrap_err();
    assert!(error.contains("empty real group 1 incarnation"), "{error}");

    let no_real_key = pb::VsStatusPage {
        reals: vec![pb::RealRuntime {
            real: Some(pb::RealRef { key: None, incarnation: vec![9] }),
            ..Default::default()
        }],
        ..page.clone()
    };
    let error = virtual_service_status("get-virtual-service-status", Some(no_real_key), "vs0", None).unwrap_err();
    assert!(error.contains("real group 1 carries no key"), "{error}");

    // A page with no page end states neither completion nor continuation, so
    // it is refused rather than printed as incomplete with no way onward.
    let no_end = pb::VsStatusPage { end: None, ..page.clone() };
    let error = virtual_service_status("get-virtual-service-status", Some(no_end), "vs0", None).unwrap_err();
    assert!(error.contains("no page end"), "{error}");

    let no_token = pb::VsStatusPage {
        accepted_token: Vec::new(),
        ..page.clone()
    };
    let error = virtual_service_status("get-virtual-service-status", Some(no_token), "vs0", None).unwrap_err();
    assert!(error.contains("empty accepted token"), "{error}");

    // A pin alone does not prove the incarnation is gone: a pinned page with
    // no cleanup observation reads like a live service whose token is missing,
    // so it is refused before output and names the real reason.
    let pinned_live = pb::VsStatusPage {
        accepted_token: Vec::new(),
        ..page.clone()
    };
    let error = virtual_service_status("get-virtual-service-status", Some(pinned_live), "vs0", Some(&[1])).unwrap_err();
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
    assert_eq!(
        virtual_service_status("get-virtual-service-status", Some(cleanup.clone()), "vs0", Some(&[1])),
        Ok(())
    );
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
    let error =
        virtual_service_status("get-virtual-service-status", Some(oversized_token), "vs0", Some(&[1])).unwrap_err();
    assert!(error.contains("over-long accepted token"), "{error}");

    // A readable observation is not the pin: a current-name request has no
    // deleted incarnation to address, so the page is refused.
    assert!(!retained_cleanup(&cleanup, None));
    let error = virtual_service_status("get-virtual-service-status", Some(cleanup.clone()), "vs0", None).unwrap_err();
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
            virtual_service_status("get-virtual-service-status", Some(pending), "vs0", Some(&[1])),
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
        let error = virtual_service_status(
            "get-virtual-service-status",
            Some(unconfirmed.clone()),
            "vs0",
            Some(&[1]),
        )
        .unwrap_err();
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
        assert_eq!(
            virtual_service_status("get-virtual-service-status", Some(with_token), "vs0", Some(&[1])),
            Ok(())
        );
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
        let error =
            virtual_service_status("get-virtual-service-status", Some(unobserved), "vs0", Some(&[1])).unwrap_err();
        assert!(error.contains("page context is not established"), "{error}");
    }

    // A page that carries a token and reports pending cleanup is still a page
    // about retained work, so its runtime is blanked: the predicate reads the
    // cleanup group, not the token. Without this case the two halves of the
    // rule could drift apart unnoticed.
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
    assert_eq!(
        runtime_text(
            token_with_pending.vs_state.as_ref(),
            retained_cleanup(&token_with_pending, Some(&[1]))
        ),
        "readiness=- front_slots=- back_slots=-"
    );
    assert_eq!(
        virtual_service_status(
            "get-virtual-service-status",
            Some(token_with_pending),
            "vs0",
            Some(&[1])
        ),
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
    assert_eq!(
        virtual_service_status("get-virtual-service-status", Some(unpinned_pending), "vs0", None),
        Ok(())
    );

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
        virtual_service_status(
            "get-virtual-service-status",
            Some(token_with_unobserved),
            "vs0",
            Some(&[1])
        ),
        Ok(())
    );

    // F40: the parent is never absent, so the page is refused instead of
    // printed as `parent=`.
    let no_parent = pb::VsStatusPage { parent: None, ..page.clone() };
    let error = virtual_service_status("get-virtual-service-status", Some(no_parent), "vs0", None).unwrap_err();
    assert!(error.contains("no parent"), "{error}");

    let no_parent_name = pb::VsStatusPage {
        parent: Some(pb::ObjectRef {
            name: String::new(),
            incarnation: vec![4],
        }),
        ..page.clone()
    };
    let error = virtual_service_status("get-virtual-service-status", Some(no_parent_name), "vs0", None).unwrap_err();
    assert!(error.contains("parent carries an empty name"), "{error}");

    // A control byte in the parent name would forge a `key=value` line.
    let forged_parent = pb::VsStatusPage {
        parent: Some(pb::ObjectRef {
            name: "parent\nreals=0".to_owned(),
            incarnation: vec![4],
        }),
        ..page.clone()
    };
    let error = virtual_service_status("get-virtual-service-status", Some(forged_parent), "vs0", None).unwrap_err();
    assert!(error.contains("[A-Za-z0-9_.-]"), "{error}");

    let no_parent_incarnation = pb::VsStatusPage {
        parent: Some(pb::ObjectRef {
            name: "parent".to_owned(),
            incarnation: Vec::new(),
        }),
        ..page
    };
    let error =
        virtual_service_status("get-virtual-service-status", Some(no_parent_incarnation), "vs0", None).unwrap_err();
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
    assert_eq!(
        publication_status("get-service-status", Some(publication.clone()), "vs0"),
        Ok(())
    );
    let no_end = pb::PublicationStatusPage { end: None, ..publication.clone() };
    let error = publication_status("get-service-status", Some(no_end), "vs0").unwrap_err();
    assert!(error.contains("no page end"), "{error}");

    let no_target = pb::PublicationStatusPage {
        target_publication: Vec::new(),
        ..publication.clone()
    };
    let error = publication_status("get-service-status", Some(no_target), "vs0").unwrap_err();
    assert!(error.contains("no target publication"), "{error}");

    // The target publication belongs to the page, not to the cohort, so a page
    // whose adoption does not apply still names one and is still refused
    // without.
    let not_applicable = pb::PublicationStatusPage {
        adoption: pb::Adoption::NotApplicable as i32,
        ..publication.clone()
    };
    assert_eq!(
        publication_status("get-service-status", Some(not_applicable), "vs0"),
        Ok(())
    );
    let not_applicable_no_target = pb::PublicationStatusPage {
        adoption: pb::Adoption::NotApplicable as i32,
        target_publication: Vec::new(),
        ..publication.clone()
    };
    let error = publication_status("get-service-status", Some(not_applicable_no_target), "vs0").unwrap_err();
    assert!(error.contains("no target publication"), "{error}");

    // O17 states no width for a publication identity, so a long one is a valid
    // page rather than a refused one.
    let long_target = pb::PublicationStatusPage {
        target_publication: vec![7; 400],
        ..publication
    };
    assert_eq!(
        publication_status("get-service-status", Some(long_target), "vs0"),
        Ok(())
    );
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
        reals: Some(pb::RealList { members: Vec::new() }),
        session_timeouts: None,
        ..Default::default()
    };
    let document = VirtualServiceDocument::from_message(export).expect("an absent container is not an error");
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
fn test_an_absent_policy_observation_is_not_the_token() {
    // The observed publication has no presence on the wire, so an empty value
    // reports that no observation was made. Filling it with the accepted token
    // would answer a different question.
    assert_eq!(publication_text(&[]), "-");
    assert_eq!(publication_text(&[5]), "BQ==");
    // No width bound is invented for an observation the contract leaves
    // unbounded, so a long publication is reported as it is.
    let long = vec![7u8; 300];
    assert_eq!(publication_text(&long), encode_bytes(&long));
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
