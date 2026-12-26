//! Wire and document contracts of the L3B v2 command surface.

use core::assert_matches;

use super::*;

fn service_bytes(document: &VirtualServiceDocument, name: &str) -> Vec<u8> {
    let mut b = FlatBufferBuilder::new();
    let root = document.pack(&mut b, name).unwrap();
    b.finish_minimal(root);
    b.finished_data().to_vec()
}

fn config_bytes(document: &ModuleConfigDocument, name: &str) -> Vec<u8> {
    let mut b = FlatBufferBuilder::new();
    let root = document.pack(&mut b, name).unwrap();
    b.finish_minimal(root);
    b.finished_data().to_vec()
}

fn version<'a>(b: &mut FlatBufferBuilder<'a>, incarnation: &[u8], token: &[u8]) -> WIPOffset<fb::AcceptedVersion<'a>> {
    let args = fb::AcceptedVersionArgs {
        incarnation: Some(b.create_vector(incarnation)),
        token: Some(b.create_vector(token)),
    };
    fb::AcceptedVersion::create(b, &args)
}

#[test]
fn test_mutation_receipt_requires_both_bounded_identities() {
    init_output();
    assert_eq!(accepted("create", None).unwrap_err().code(), tonic::Code::DataLoss);
    for (incarnation, token) in [(0, 1), (1, 0), (257, 1), (1, 257), (1, 256), (256, 1)] {
        let mut b = FlatBufferBuilder::new();
        let root = version(&mut b, &vec![1; incarnation], &vec![2; token]);
        b.finish_minimal(root);
        let receipt = flatbuffers::root::<fb::AcceptedVersion>(b.finished_data()).unwrap();
        let result = accepted("create", Some(receipt));
        if incarnation <= 256 && token <= 256 && incarnation != 0 && token != 0 {
            result.unwrap();
        } else {
            let error = result.unwrap_err();
            assert_eq!(tonic::Code::DataLoss, error.code());
            assert!(error.message().contains("may have applied"));
        }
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
    let (parsed, warnings) = document::parse::<VirtualServiceDocument>(SERVICE, false).unwrap();
    assert!(warnings.is_empty(), "{warnings:?}");

    let raw = service_bytes(&parsed, "vs-a");
    let message = flatbuffers::root::<fb::VirtualService>(&raw).unwrap();

    assert_eq!(message.name(), Some("vs-a"));
    let key = message.key().unwrap();
    assert_eq!(bytes(key.vip()), &[192, 0, 2, 10]);
    assert_eq!(key.protocol(), Some(fb::Transport::Tcp));
    assert_eq!(key.port(), Some(80));
    assert_eq!(bytes(message.parent().unwrap().incarnation()), &[0x0a, 0x0b]);

    let reals = message.reals().unwrap().members().unwrap();
    assert_eq!(reals.len(), 1);
    assert_eq!(bytes(reals.get(0).key().unwrap().destination_address()), &[10, 0, 0, 1]);
    assert_eq!(reals.get(0).key().unwrap().port(), Some(8080));
    assert_eq!(reals.get(0).initial_weight(), Some(100));
    assert_eq!(reals.get(0).metadata(), Some("first"));

    let timeouts = message.session_timeouts().unwrap();
    assert_eq!(timeouts.tcp(), Some(60000));
    assert_eq!(timeouts.udp(), None);
    assert_eq!(message.scheduler(), Some(fb::Scheduler::Wlc));
    assert_eq!(message.encapsulation(), Some(fb::Encapsulation::Ipip));
    assert_eq!(message.max_session_slots(), Some(65536));
}

#[test]
fn test_service_document_keeps_absent_optionals_absent() {
    let minimal = "\
key:
  vip: 2001:db8::1
parent: {name: parent, incarnation: Cg==}
reals: {members: []}
session_timeouts: {}
";
    let omitted = minimal.replace("reals: {members: []}\n", "");
    assert!(document::parse::<VirtualServiceDocument>(&omitted, false).is_err());
    let (parsed, _) = document::parse::<VirtualServiceDocument>(minimal, false).unwrap();
    let raw = service_bytes(&parsed, "vs-b");
    let message = flatbuffers::root::<fb::VirtualService>(&raw).unwrap();

    assert_eq!(bytes(message.key().unwrap().vip()).len(), 16);
    assert_eq!(message.scheduler(), None);
    assert_eq!(message.encapsulation(), None);
    assert!(message.source_base_ipv4().is_none());
    assert_eq!(message.max_session_slots(), None);
    assert_eq!(message.reals().unwrap().members().unwrap().len(), 0);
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
services:
  members:
  - service: {name: vs-a, incarnation: Cgs=}
    membership_revision: AQ==
  - service: {name: vs-b, incarnation: DA==}
    membership_revision: AQ==
metadata: fixture
";
    let (parsed, _) = document::parse::<ModuleConfigDocument>(document, false).unwrap();
    let raw = config_bytes(&parsed, "module-a");
    let message = flatbuffers::root::<fb::ModuleConfig>(&raw).unwrap();

    assert_eq!(message.name(), Some("module-a"));
    let members = message.services().unwrap().members().unwrap();
    assert_eq!(members.len(), 2);
    assert_eq!(bytes(members.get(1).service().unwrap().incarnation()), &[0x0c]);
    assert_eq!(message.metadata(), Some("fixture"));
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

    assert!(document::parse::<StateTargetsDocument>(&state.replace("enabled: false", "weight: 0"), true).is_err());
}

#[test]
fn test_base64_helpers_accept_padded_and_url_safe_input() {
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
    let (named, _) = document::parse::<VirtualServiceDocument>(FULL_SERVICE, true).unwrap();
    let (numbered, _) = document::parse::<VirtualServiceDocument>(&numeric, true).unwrap();
    assert_eq!(service_bytes(&named, "vs"), service_bytes(&numbered, "vs"));
}

#[test]
fn test_virtual_service_rejects_invalid_enum_numbers() {
    for name in [": udp", ": wlc", ": gre"] {
        for value in ["0", "99", "\"1\"", "1.0", "true"] {
            let input = FULL_SERVICE.replace(name, &format!(": {value}"));
            core::assert_matches!(document::parse::<VirtualServiceDocument>(&input, true), Err(_));
        }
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

#[test]
fn test_comment_text_keeps_one_line() {
    assert_eq!(comment_text("a\nb\rc"), "a b c");
    assert_eq!(comment_text("plain"), "plain");
}

#[test]
fn test_virtual_service_descriptor_round_trips_through_update_input() {
    let (parsed, _) = document::parse::<VirtualServiceDocument>(FULL_SERVICE, false).unwrap();
    let raw = service_bytes(&parsed, "vs-a");
    let message = flatbuffers::root::<fb::VirtualService>(&raw).unwrap();

    let rebuilt = VirtualServiceDocument::from_message(message).unwrap();
    let yaml = serde_yaml::to_string(&rebuilt).unwrap();
    assert!(yaml.contains("incarnation: Cgs="), "{yaml}");
    assert_eq!(service_bytes(&rebuilt, "vs-a"), raw);

    let (strict, warnings) = document::parse::<VirtualServiceDocument>(&yaml, true).unwrap();
    assert!(warnings.is_empty(), "{warnings:?}");
    assert_eq!(service_bytes(&strict, "vs-a"), raw);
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
    let (parsed, _) = document::parse::<ModuleConfigDocument>(DOCUMENT, false).unwrap();
    let raw = config_bytes(&parsed, "cfg");
    let message = flatbuffers::root::<fb::ModuleConfig>(&raw).unwrap();

    let rebuilt = ModuleConfigDocument::from_message(message).unwrap();
    let yaml = serde_yaml::to_string(&rebuilt).unwrap();
    assert_eq!(config_bytes(&rebuilt, "cfg"), raw);

    let (strict, _) = document::parse::<ModuleConfigDocument>(&yaml, true).unwrap();
    assert_eq!(config_bytes(&strict, "cfg"), raw);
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
            &["v2", "vs", "retire", "--name", "vs-a", "--expected-token", "AA=="],
            "retire-virtual-service",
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

    assert_matches!(continuation(false, &[1; 1025], "status"), Err(_));
    for (complete, cursor) in [(true, &[][..]), (false, &[1u8, 2]), (false, &[]), (true, &[1, 2])] {
        let mut b = FlatBufferBuilder::new();
        let args = fb::PageEndArgs {
            complete,
            next_cursor: Some(b.create_vector(cursor)),
        };
        let root = fb::PageEnd::create(&mut b, &args);
        b.finish_minimal(root);
        let end = flatbuffers::root::<fb::PageEnd>(b.finished_data()).unwrap();
        let hint = status_continuation(end, "vs0", None);
        if complete != cursor.is_empty() {
            assert_matches!(hint, Err(_));
        } else if complete {
            assert_eq!(hint, Ok(None));
        } else {
            assert_eq!(hint, Ok(Some(status_hint("AQI=", "vs0", None))));
        }
    }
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

    let text = "key:\n  vip: 10.0.0.1\nparent:\n  name: \"null\"\n  incarnation: AA==\nreals: {members: []}\nsession_timeouts: {}\n";
    let (parsed, warnings) = document::parse::<VirtualServiceDocument>(text, true).unwrap();
    assert!(warnings.is_empty(), "{warnings:?}");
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
        let error = document::parse::<VirtualServiceDocument>(&text, true).unwrap_err();
        assert!(error.contains(&format!("{field}: invalid type")), "{parent}: {error}");
    }

    let targets = "targets:\n  - real:\n      destination: 10.0.0.1\n      incarnation: true\n    enabled: true\n";
    let error = document::parse::<StateTargetsDocument>(targets, true).unwrap_err();
    assert!(error.contains("real.incarnation: invalid type"), "{error}");

    // A quoted number is a name, as a quoted null is.
    let text = "key:\n  vip: 10.0.0.1\nparent:\n  name: \"123\"\n  incarnation: AA==\nreals: {members: []}\nsession_timeouts: {}\n";
    let (parsed, warnings) = document::parse::<VirtualServiceDocument>(text, true).unwrap();
    assert!(warnings.is_empty(), "{warnings:?}");
    assert_eq!("123", parsed.parent.name);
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
    assert_eq!(cursor(&Some(encode_bytes(&[7; 1024]))).unwrap().len(), 1024);
    assert_matches!(cursor(&Some(encode_bytes(&[7; 1025]))), Err(_));
    let error = cursor(&Some(String::new())).unwrap_err();
    assert!(error.contains("cursor is empty"), "{error}");
}

#[test]
fn test_a_response_without_a_page_is_an_error() {
    // `output::empty` is suppressed off a terminal and under `--format json`,
    // so a missing page would otherwise exit zero with nothing on any channel.
    assert!(
        inventory(None, fb::Kind::Service, None)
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

#[test]
fn test_timeouts_container_absent_null_or_empty_means_defaults() {
    // F18: absent, null and `{}` all mean every child absent, and an explicit
    // zero is a value rather than an absence.
    let head = "key:\n  vip: 10.0.0.1\nparent: {name: parent, incarnation: Cg==}\nreals: {members: []}\n";
    for body in ["", "session_timeouts: null\n", "session_timeouts: {}\n"] {
        let text = format!("{head}{body}");
        let (parsed, warnings) =
            document::parse::<VirtualServiceDocument>(&text, true).unwrap_or_else(|err| panic!("{body:?}: {err}"));
        assert!(warnings.is_empty(), "{body:?}: {warnings:?}");
        let raw = service_bytes(&parsed, "vs");
        let message = flatbuffers::root::<fb::VirtualService>(&raw).unwrap();
        let timeouts = message
            .session_timeouts()
            .expect("the request still carries the container");
        for (name, child) in [
            ("tcp", timeouts.tcp()),
            ("tcp_established", timeouts.tcp_established()),
            ("tcp_syn", timeouts.tcp_syn()),
            ("tcp_time_wait", timeouts.tcp_time_wait()),
            ("udp", timeouts.udp()),
            ("other", timeouts.other()),
        ] {
            assert_eq!(child, None, "{body:?}: {name}");
        }
    }

    let text = format!("{head}session_timeouts:\n  tcp: 0\n  udp: 60000\n");
    let (parsed, _) = document::parse::<VirtualServiceDocument>(&text, true).unwrap();
    let raw = service_bytes(&parsed, "vs");
    let timeouts = flatbuffers::root::<fb::VirtualService>(&raw)
        .unwrap()
        .session_timeouts()
        .unwrap();
    assert_eq!(timeouts.tcp(), Some(0));
    assert_eq!(timeouts.udp(), Some(60000));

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
    let text = "services: {members: []}\nsession_timeouts: {}\n";
    let error = document::parse::<ModuleConfigDocument>(text, true).unwrap_err();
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
            let error = document::parse::<VirtualServiceDocument>(&text, true).unwrap_err();
            assert!(
                error.contains("metadata") && error.contains("invalid type"),
                "{scalar}: {error}"
            );
        }
        let text = format!("services: {{members: []}}\nmetadata: {scalar}\n");
        let error = document::parse::<ModuleConfigDocument>(&text, true).unwrap_err();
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
    for (scalar, expected) in [("null", None), ("''", Some("")), ("\"10\"", Some("10"))] {
        let text = SERVICE.replace("metadata: fixture", &format!("metadata: {scalar}"));
        let (parsed, warnings) = document::parse::<VirtualServiceDocument>(&text, true).unwrap();
        assert!(warnings.is_empty(), "{scalar}: {warnings:?}");
        assert_eq!(expected, parsed.metadata.as_deref(), "{scalar}");

        let text = SERVICE.replace("metadata: first", &format!("metadata: {scalar}"));
        let (parsed, _) = document::parse::<VirtualServiceDocument>(&text, true).unwrap();
        assert_eq!(expected, parsed.reals[0].metadata.as_deref(), "real {scalar}");

        let text = format!("services: {{members: []}}\nmetadata: {scalar}\n");
        let (parsed, _) = document::parse::<ModuleConfigDocument>(&text, true).unwrap();
        assert_eq!(expected, parsed.metadata.as_deref(), "module config {scalar}");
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
}

#[test]
fn test_inventory_hint_repeats_the_filter_values() {
    // A filtered page continues under the same parent: the rerun needs the
    // values, because the incarnation is opaque and not kept by hand.
    let parent = ParentFilter {
        name: "svc0",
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
fn test_session_hint_names_the_service_it_continues() {
    let hint = session_hint("abc", "vs0");
    assert!(hint.contains("--cursor=abc"), "{hint}");
    assert!(hint.contains("--name=vs0"), "{hint}");

    // A hyphen-leading F01 name stays one value for the rerun.
    let hyphen = session_hint("abc", "-web");
    assert!(hyphen.contains("--name=-web"), "{hyphen}");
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

#[derive(Clone, Copy)]
struct Chunk<'a> {
    accepted: Option<(&'a [u8], &'a [u8])>,
    encoding_version: u32,
    total: u64,
    offset: u64,
    data: &'a [u8],
    complete: bool,
    next: &'a [u8],
}

impl<'a> Chunk<'a> {
    fn whole(data: &'a [u8]) -> Self {
        Self {
            accepted: Some((&[1], &[2])),
            encoding_version: 2,
            total: data.len() as u64,
            offset: 0,
            data,
            complete: true,
            next: &[],
        }
    }

    fn push(self, chain: &mut SnapshotChain) -> Result<bool, String> {
        let mut b = FlatBufferBuilder::new();
        let args = fb::SnapshotPageArgs {
            accepted: self
                .accepted
                .map(|(incarnation, token)| version(&mut b, incarnation, token)),
            encoding_version: self.encoding_version,
            total_bytes: self.total,
            offset: self.offset,
            chunk: Some(b.create_vector(self.data)),
            complete: self.complete,
            next_cursor: Some(b.create_vector(self.next)),
        };
        let page = fb::SnapshotPage::create(&mut b, &args);
        b.finish_minimal(page);
        chain.push(flatbuffers::root::<fb::SnapshotPage>(b.finished_data()).unwrap())
    }
}

// A future service export can have a valid name followed by an unknown slot.
fn service_snapshot(extended: bool) -> Vec<u8> {
    let mut b = FlatBufferBuilder::new();
    let name = b.create_string("dns");
    let start = b.start_table();
    b.push_slot_always(fb::ServiceExport::VT_NAME, name);
    if extended {
        b.push_slot_always(fb::ServiceExport::VT_NAME + 2, 42u32);
    }
    let body = b.end_table(start);
    let root = fb::Snapshot::create(
        &mut b,
        &fb::SnapshotArgs {
            body_type: fb::Export::ServiceExport,
            body: Some(body.as_union_value()),
        },
    );
    b.finish_minimal(root);
    b.finished_data().to_vec()
}

#[test]
fn test_snapshot_chain_assembles_two_pages() {
    let body = service_snapshot(false);
    let mut chain = SnapshotChain::with_limit(body.len() as u32);
    let whole = Chunk::whole(&body);
    assert_matches!(chain.finish(), Err(_));
    let first = Chunk {
        data: &body[..3],
        complete: false,
        next: &[42],
        ..whole
    };
    assert_eq!(first.push(&mut chain), Ok(true));
    assert_eq!(chain.next_cursor, [42]);
    assert_matches!(chain.finish(), Err(_));
    let last = Chunk { data: &body[3..], offset: 3, ..whole };
    assert_eq!(last.push(&mut chain), Ok(false));
    let (version, snapshot) = chain.finish().unwrap();
    assert_eq!(version.incarnation, "AQ==");
    assert_eq!(version.token, "Ag==");
    assert_eq!(snapshot.body_as_service_export().unwrap().name(), "dns");
    assert!(snapshot.body_as_vs_export().is_none());
    assert_matches!(last.push(&mut chain), Err(_));
}

#[test]
fn test_snapshot_chain_refuses_a_broken_chain() {
    let whole = Chunk::whole(&[4, 5, 6]);
    let first = Chunk {
        data: &[4],
        complete: false,
        next: &[8],
        ..whole
    };
    let last = Chunk { data: &[5, 6], offset: 1, ..whole };
    for broken in [
        Chunk { accepted: None, ..last },
        Chunk { accepted: Some((&[], &[2])), ..last },
        Chunk { accepted: Some((&[1], &[])), ..last },
        Chunk { accepted: Some((&[7], &[2])), ..last },
        Chunk { accepted: Some((&[1], &[7])), ..last },
        Chunk { encoding_version: 1, ..last },
        Chunk { total: 4, ..last },
        Chunk { offset: 0, ..last },
        Chunk { offset: 2, ..last },
        Chunk { offset: u64::MAX, ..last },
        Chunk { data: &[5, 6, 7], ..last },
        Chunk { data: &[5], ..last },
        Chunk { next: &[9], ..last },
        Chunk { complete: false, ..last },
        Chunk { complete: false, next: &[9], ..last },
        Chunk {
            complete: false,
            data: &[],
            next: &[9],
            ..last
        },
        Chunk {
            complete: false,
            data: &[5],
            next: &[],
            ..last
        },
        Chunk {
            complete: false,
            data: &[5],
            next: &[9; 1025],
            ..last
        },
    ] {
        let mut chain = SnapshotChain::with_limit(10);
        assert_eq!(first.push(&mut chain), Ok(true));
        assert_matches!(broken.push(&mut chain), Err(_));
        assert_eq!(last.push(&mut chain), Ok(false));
    }
}

#[test]
fn test_snapshot_chain_respects_the_configured_export_limit() {
    let first = Chunk {
        total: u64::from(DEFAULT_EXPORT_BYTES) + 1,
        complete: false,
        next: &[1],
        ..Chunk::whole(&[42])
    };
    assert_matches!(first.push(&mut SnapshotChain::with_limit(DEFAULT_EXPORT_BYTES)), Err(_));
    assert_eq!(Ok(true), first.push(&mut SnapshotChain::with_limit(8 << 20)));
}

#[test]
fn test_snapshot_chain_bounds_pages_and_both_identities() {
    let whole = Chunk::whole(&[1, 2]);
    for invalid in [&[][..], &[1; 257]] {
        for identity in [(invalid, &[2][..]), (&[1][..], invalid)] {
            let chunk = Chunk { accepted: Some(identity), ..whole };
            assert_matches!(chunk.push(&mut SnapshotChain::with_limit(2)), Err(_));
        }
    }
    let valid = Chunk {
        accepted: Some((&[1; 256], &[2; 256])),
        ..whole
    };
    assert_eq!(valid.push(&mut SnapshotChain::with_limit(2)), Ok(false));
    assert_matches!(whole.push(&mut SnapshotChain::with_limit(1)), Err(_));
    let mut chain = SnapshotChain::with_limit(DEFAULT_EXPORT_BYTES);
    let first = Chunk {
        data: &[1],
        complete: false,
        next: &[7; 1024],
        ..whole
    };
    assert_eq!(first.push(&mut chain), Ok(true));
    chain.pages = 65536;
    let last = Chunk { data: &[2], offset: 1, ..whole };
    assert_matches!(last.push(&mut chain), Err(_));
    chain.pages -= 1;
    assert_eq!(last.push(&mut chain), Ok(false));
}

#[test]
fn test_snapshot_rejects_malformed_and_unknown_nested_fields() {
    for body in [vec![], vec![0; 4], service_snapshot(true)] {
        let mut chain = SnapshotChain::with_limit(DEFAULT_EXPORT_BYTES);
        assert_eq!(Chunk::whole(&body).push(&mut chain), Ok(false));
        assert_matches!(chain.finish(), Err(_));
    }
    // PageEnd is extensible. Its reader accepts and ignores an extra slot.
    let mut b = FlatBufferBuilder::new();
    let start = b.start_table();
    b.push_slot_always(fb::PageEnd::VT_COMPLETE, true);
    b.push_slot_always(fb::PageEnd::VT_NEXT_CURSOR + 2, 42u32);
    let root = b.end_table(start);
    b.finish_minimal(root);
    let end = flatbuffers::root::<fb::PageEnd>(b.finished_data()).unwrap();
    assert!(end.complete());
}

#[test]
fn test_accepted_descriptor_checks_enum_and_parent_domains() {
    for (name, incarnation, scheduler, has_reals) in [
        ("ok", &[1][..], fb::Scheduler::Wlc, true),
        ("", &[1], fb::Scheduler::Wlc, true),
        ("bad name", &[1], fb::Scheduler::Wlc, true),
        ("ok", &[], fb::Scheduler::Wlc, true),
        ("ok", &[1; 257], fb::Scheduler::Wlc, true),
        ("ok", &[1], fb::Scheduler(99), true),
        ("ok", &[1], fb::Scheduler::Wlc, false),
    ] {
        let mut b = FlatBufferBuilder::new();
        let args = fb::VsKeyArgs {
            vip: Some(b.create_vector(&[192u8, 0, 2, 1])),
            ..Default::default()
        };
        let key = fb::VsKey::create(&mut b, &args);
        let reals = fb::RealList::create(&mut b, &fb::RealListArgs::default());
        let args = fb::VirtualServiceArgs {
            key: Some(key),
            parent: Some(object_ref(&mut b, name, incarnation)),
            reals: has_reals.then_some(reals),
            scheduler: Some(scheduler),
            ..Default::default()
        };
        let root = fb::VirtualService::create(&mut b, &args);
        b.finish_minimal(root);
        let vs = flatbuffers::root::<fb::VirtualService>(b.finished_data()).unwrap();
        let parsed = VirtualServiceDocument::from_message(vs);
        if name == "ok" && incarnation.len() == 1 && scheduler == fb::Scheduler::Wlc && has_reals {
            let doc = parsed.unwrap();
            assert!(doc.reals.is_empty());
            assert_eq!(None, doc.session_timeouts.tcp);
            assert_eq!(None, doc.session_timeouts.udp);
            assert_eq!(None, doc.session_timeouts.other);
        } else {
            assert_matches!(parsed, Err(_));
        }
    }
}

#[test]
fn test_inventory_and_requested_object_identities() {
    for (name, incarnation, valid) in [
        ("svc", &[1][..], true),
        ("svc", &[1; 256], true),
        ("svc", &[1; 257], false),
        ("svc", &[], false),
        ("", &[1], false),
        ("bad name", &[1], false),
    ] {
        let mut b = FlatBufferBuilder::new();
        let first = object_ref(&mut b, "first", &[1]);
        let second = object_ref(&mut b, name, incarnation);
        let token = Some(b.create_vector(&[1u8]));
        let [first, second] = [first, second].map(|r| {
            fb::ObjectSummary::create(
                &mut b,
                &fb::ObjectSummaryArgs {
                    ref_: Some(r),
                    token,
                    ..Default::default()
                },
            )
        });
        let args = fb::InventoryPageArgs {
            membership_revision: token,
            members: Some(b.create_vector(&[first, second])),
            complete: true,
            next_cursor: None,
        };
        let root = fb::InventoryPage::create(&mut b, &args);
        b.finish_minimal(root);
        let page = flatbuffers::root::<fb::InventoryPage>(b.finished_data()).unwrap();
        let object = page.members().unwrap().get(1).ref_();
        if valid {
            let rows = inventory_rows(page).unwrap();
            assert_eq!(2, rows.len());
            assert_eq!(name, rows[1].name);
            assert_eq!(encode_bytes(incarnation), rows[1].incarnation);
            page_object(object, "svc", Some(incarnation), "status").unwrap();
            assert_matches!(page_object(object, "svc", Some(&[2]), "status"), Err(_));
            assert_matches!(page_object(object, "other", None, "status"), Err(_));
        } else {
            assert!(inventory_rows(page).err().unwrap().contains('2'));
            assert_matches!(page_object(object, "svc", None, "status"), Err(_));
        }
    }
}

/// Builds two session records so a defect can be isolated to either row.
fn session_fixture(cases: [&str; 2], port: Option<u32>) -> Vec<u8> {
    let mut b = FlatBufferBuilder::new();
    let mut records = Vec::new();
    for issue in cases {
        let mut flow = fb::SessionKeyArgs {
            protocol: fb::Transport::Tcp,
            client: Some(b.create_vector(&[10u8, 0, 0, 1])),
            vip: Some(b.create_vector(&[192u8, 0, 2, 1])),
            client_port: port,
            vip_port: port,
        };
        let mut key = fb::RealKeyArgs {
            destination_address: Some(b.create_vector(&[1u8; 16])),
            port,
        };
        let mut incarnation = Some(b.create_vector(&[3u8]));
        let mut layer_id = Some(b.create_vector(&[4u8]));
        let mut layer_role = fb::LayerRole::Back;
        match issue {
            "ipv6" => {
                flow.client = Some(b.create_vector(&[0xfeu8; 16]));
                flow.vip = Some(b.create_vector(&[0xfdu8; 16]));
            }
            "longest layer" => layer_id = Some(b.create_vector(&[4u8; 256])),
            "unspecified transport" => flow.protocol = fb::Transport::Unspecified,
            "transport" => flow.protocol = fb::Transport(99),
            "client" => flow.client = None,
            "short client" => flow.client = Some(b.create_vector(&[1u8; 3])),
            "vip" => flow.vip = None,
            "long vip" => flow.vip = Some(b.create_vector(&[1u8; 5])),
            "family" => flow.vip = Some(b.create_vector(&[1u8; 16])),
            "unpaired" => flow.client_port = None,
            "missing vip port" => flow.vip_port = None,
            "client port" => flow.client_port = Some(65536),
            "port" => flow.vip_port = Some(65536),
            "address" => key.destination_address = None,
            "short address" => key.destination_address = Some(b.create_vector(&[1u8; 2])),
            "real port" => key.port = Some(65536),
            "incarnation" => incarnation = None,
            "long incarnation" => incarnation = Some(b.create_vector(&[3u8; 257])),
            "layer" => layer_id = None,
            "long layer" => layer_id = Some(b.create_vector(&[4u8; 257])),
            "unspecified role" => layer_role = fb::LayerRole::Unspecified,
            "role" => layer_role = fb::LayerRole(99),
            _ => {}
        }
        let key = (issue != "real key").then(|| fb::RealKey::create(&mut b, &key));
        let real = (issue != "real").then(|| fb::RealRef::create(&mut b, &fb::RealRefArgs { key, incarnation }));
        let key = (issue != "flow").then(|| fb::SessionKey::create(&mut b, &flow));
        records.push(fb::SessionRecord::create(
            &mut b,
            &fb::SessionRecordArgs {
                key,
                real,
                layer_id,
                layer_role,
                expires_at_ms: 42,
            },
        ));
    }
    let args = fb::SessionPageArgs {
        vs: Some(object_ref(&mut b, "vs", &[1])),
        chain_id: Some(b.create_vector(&[2u8])),
        clock_domain: Some(b.create_vector(&[3u8])),
        now_ms: 0,
        records: Some(b.create_vector(&records)),
        complete: true,
        next_cursor: None,
    };
    let root = fb::SessionPage::create(&mut b, &args);
    b.finish_minimal(root);
    b.finished_data().to_vec()
}

#[test]
fn test_sessions_keep_absent_ports_apart_from_zero() {
    for (port, text) in [(None, "-"), (Some(0), "0"), (Some(65535), "65535")] {
        let raw = session_fixture(["ipv6", "longest layer"], port);
        let page = flatbuffers::root::<fb::SessionPage>(&raw).unwrap();
        session_page_identity(&page, "vs").unwrap();
        assert_matches!(sessions(Some(page), "other"), Err(_));
        let rows = session_rows(&page).unwrap();
        assert_eq!(2, rows.len());
        let row = &rows[1];
        assert_eq!((port, port, port), (row.client_port, row.vip_port, row.real_port));
        let line = session_row_text(row);
        assert!(
            line.starts_with(&format!("tcp\t10.0.0.1\t{text}\t192.0.2.1\t{text}\t")),
            "{line}"
        );
        assert!(line.contains(&format!("\t42\t{text}\tAw==\t")), "{line}");
        let data = serde_json::to_value(row).unwrap();
        for field in ["client_port", "vip_port", "real_port"] {
            assert_eq!(Some(&serde_json::json!(port)), data.get(field));
        }
        assert_eq!("Aw==", data["real_incarnation"]);
        assert_eq!("back", data["layer_role"]);
        assert_eq!(encode_bytes(&[4; 256]), data["layer_id"]);
        assert_eq!("now_ms=0 clock_domain=Aw==", session_clock(&page));
    }
}

#[test]
fn test_session_rows_refuse_a_page_with_a_bad_record() {
    for fault in [
        "flow",
        "unspecified transport",
        "transport",
        "client",
        "short client",
        "vip",
        "long vip",
        "family",
        "unpaired",
        "missing vip port",
        "client port",
        "port",
        "real",
        "real key",
        "address",
        "short address",
        "real port",
        "incarnation",
        "long incarnation",
        "layer",
        "long layer",
        "unspecified role",
        "role",
    ] {
        let raw = session_fixture(["", fault], Some(0));
        let page = flatbuffers::root::<fb::SessionPage>(&raw).unwrap();
        assert!(session_rows(&page).err().unwrap().contains("record 2"), "{fault}");
    }
    let raw = session_fixture(["real", ""], None);
    let page = flatbuffers::root::<fb::SessionPage>(&raw).unwrap();
    assert!(session_rows(&page).err().unwrap().contains("record 1"));
}

#[test]
fn test_session_page_requires_bounded_chain_and_clock_identities() {
    init_output();
    for (chain, clock, valid) in [
        (&[1u8; 256][..], &[0xde, 0xad][..], true),
        (&[1], &[2; 256], true),
        (&[], &[2], false),
        (&[1; 257], &[2], false),
        (&[1], &[], false),
        (&[1], &[2; 257], false),
    ] {
        let mut b = FlatBufferBuilder::new();
        let args = fb::SessionPageArgs {
            vs: Some(object_ref(&mut b, "vs", &[1])),
            chain_id: Some(b.create_vector(chain)),
            clock_domain: Some(b.create_vector(clock)),
            now_ms: 1_234_567_890,
            complete: true,
            ..Default::default()
        };
        let root = fb::SessionPage::create(&mut b, &args);
        b.finish_minimal(root);
        let page = flatbuffers::root::<fb::SessionPage>(b.finished_data()).unwrap();
        assert_eq!(
            format!("now_ms=1234567890 clock_domain={}", encode_bytes(clock)),
            session_clock(&page)
        );
        if valid {
            sessions(Some(page), "vs").unwrap();
        } else {
            assert_matches!(sessions(Some(page), "vs"), Err(_));
        }
    }
}

#[test]
fn test_runtime_counts_observed_readiness_groups() {
    let mut b = FlatBufferBuilder::new();
    let group = fb::ReadinessGroup::create(&mut b, &fb::ReadinessGroupArgs::default());
    let args = fb::VsRuntimeArgs {
        readiness: Some(b.create_vector(&[group])),
        front_slots: 5,
        back_slots: Some(0),
        ..Default::default()
    };
    let root = fb::VsRuntime::create(&mut b, &args);
    b.finish_minimal(root);
    let state = flatbuffers::root::<fb::VsRuntime>(b.finished_data()).unwrap();
    assert_eq!(
        "readiness=1 front_slots=5 back_slots=0",
        runtime_text(Some(state), false)
    );
    assert_eq!(
        "readiness=- front_slots=- back_slots=-",
        runtime_text(Some(state), true)
    );
}

#[test]
fn test_runtime_and_cleanup_keep_zero_apart_from_absence() {
    let blank = "readiness=- front_slots=- back_slots=-";
    assert_eq!(blank, runtime_text(None, false));
    assert_eq!(
        "cleanup=- cleanup_phase=- retained_bytes=- provenance=-",
        cleanup_text(None)
    );
    for (availability, name) in [
        (fb::Availability::Available, "available"),
        (fb::Availability::Unavailable, "unavailable"),
        (fb::Availability::NotApplicable, "not-applicable"),
        (fb::Availability::Unspecified, "unspecified"),
        (fb::Availability(99), "unspecified"),
    ] {
        for value in [None, Some(0u32), Some(42)] {
            let mut b = FlatBufferBuilder::new();
            let args = fb::CleanupStatusArgs {
                availability,
                phase: fb::CleanupPhase::Expiry,
                retained_bytes: value.map(u64::from),
                provenance: None,
            };
            let cleanup = fb::CleanupStatus::create(&mut b, &args);
            let root = fb::VsRuntime::create(
                &mut b,
                &fb::VsRuntimeArgs {
                    cleanup: Some(cleanup),
                    back_slots: value,
                    ..Default::default()
                },
            );
            b.finish_minimal(root);
            let state = flatbuffers::root::<fb::VsRuntime>(b.finished_data()).unwrap();
            assert_eq!(blank, runtime_text(Some(state), true));
            let text = value.map_or_else(|| "-".to_owned(), |v| v.to_string());
            assert_eq!(
                format!("readiness=- front_slots=0 back_slots={text}"),
                runtime_text(Some(state), false)
            );
            let observed = cleanup_text(Some(state));
            if availability == fb::Availability::Available {
                assert_eq!(
                    format!("cleanup=available cleanup_phase=expiry retained_bytes={text} provenance="),
                    observed
                );
            } else {
                assert_eq!(
                    format!("cleanup={name} cleanup_phase=- retained_bytes=- provenance=-"),
                    observed
                );
            }
        }
    }
}

#[test]
fn test_unknown_cleanup_phase_keeps_observed_bytes_and_provenance() {
    for phase in [fb::CleanupPhase::Unspecified, fb::CleanupPhase(99)] {
        let mut b = FlatBufferBuilder::new();
        let args = fb::CleanupStatusArgs {
            availability: fb::Availability::Available,
            phase,
            retained_bytes: Some(4096),
            provenance: Some(b.create_vector(&[7u8])),
        };
        let args = fb::VsRuntimeArgs {
            cleanup: Some(fb::CleanupStatus::create(&mut b, &args)),
            ..Default::default()
        };
        let root = fb::VsRuntime::create(&mut b, &args);
        b.finish_minimal(root);
        let state = flatbuffers::root::<fb::VsRuntime>(b.finished_data()).unwrap();
        assert_eq!(
            "cleanup=available cleanup_phase=- retained_bytes=4096 provenance=Bw==",
            cleanup_text(Some(state))
        );
    }
}

#[test]
fn test_status_pages_require_the_identities_they_print() {
    init_output();
    for issue in [
        "",
        "ref",
        "incarnation",
        "token",
        "oversized",
        "parent",
        "parent name",
        "empty parent",
        "newline in parent",
        "parent incarnation",
        "real",
        "key",
        "address",
        "port",
        "real incarnation",
        "end",
        "cursor",
    ] {
        let mut b = FlatBufferBuilder::new();
        let vs = (issue != "ref").then(|| object_ref(&mut b, "vs", if issue == "incarnation" { &[] } else { &[1] }));
        let parent = (issue != "parent").then(|| {
            object_ref(
                &mut b,
                match issue {
                    "parent name" => "bad name",
                    "empty parent" => "",
                    "newline in parent" => "parent\nreals=0",
                    _ => "svc",
                },
                if issue == "parent incarnation" { &[] } else { &[2] },
            )
        });
        let key = fb::RealKeyArgs {
            destination_address: (issue != "address").then(|| b.create_vector(&[1u8; 4])),
            port: (issue == "port").then_some(65536),
        };
        let args = fb::RealRefArgs {
            key: (issue != "key").then(|| fb::RealKey::create(&mut b, &key)),
            incarnation: (issue != "real incarnation").then(|| b.create_vector(&[4u8])),
        };
        let real = (issue != "real").then(|| fb::RealRef::create(&mut b, &args));
        let real = fb::RealRuntime::create(&mut b, &fb::RealRuntimeArgs { real, ..Default::default() });
        let end = (issue != "end").then(|| {
            fb::PageEnd::create(
                &mut b,
                &fb::PageEndArgs {
                    complete: issue != "cursor",
                    next_cursor: None,
                },
            )
        });
        let args = fb::VsStatusPageArgs {
            vs,
            parent,
            accepted_token: match issue {
                "token" => None,
                "oversized" => Some(b.create_vector(&[1u8; 257])),
                _ => Some(b.create_vector(&[3u8])),
            },
            reals: Some(b.create_vector(&[real])),
            end,
            ..Default::default()
        };
        let root = fb::VsStatusPage::create(&mut b, &args);
        b.finish_minimal(root);
        let page = flatbuffers::root::<fb::VsStatusPage>(b.finished_data()).unwrap();
        if issue.is_empty() {
            virtual_service_status(Some(page), "vs", Some(&[1])).unwrap();
            assert_matches!(virtual_service_status(Some(page), "other", None), Err(_));
            assert_matches!(virtual_service_status(Some(page), "vs", Some(&[9])), Err(_));
        } else {
            assert_matches!(virtual_service_status(Some(page), "vs", None), Err(_), "{issue}");
        }
    }
}

#[test]
fn test_publication_pages_require_a_target_and_an_accepted_token() {
    init_output();
    for (issue, adoption) in [
        ("", fb::Adoption::Adopted),
        ("object", fb::Adoption::Adopted),
        ("token", fb::Adoption::Adopted),
        ("target", fb::Adoption::Adopted),
        ("end", fb::Adoption::Adopted),
        ("", fb::Adoption::NotApplicable),
        ("target", fb::Adoption::NotApplicable),
    ] {
        let mut b = FlatBufferBuilder::new();
        let args = fb::PublicationStatusPageArgs {
            object: (issue != "object").then(|| object_ref(&mut b, "svc", &[1])),
            accepted_token: (issue != "token").then(|| b.create_vector(&[2u8])),
            target_publication: (issue != "target").then(|| b.create_vector(&[3u8; 257])),
            adoption,
            end: (issue != "end")
                .then(|| fb::PageEnd::create(&mut b, &fb::PageEndArgs { complete: true, next_cursor: None })),
            ..Default::default()
        };
        let root = fb::PublicationStatusPage::create(&mut b, &args);
        b.finish_minimal(root);
        let page = flatbuffers::root::<fb::PublicationStatusPage>(b.finished_data()).unwrap();
        if issue.is_empty() {
            publication_status(Some(page), "svc").unwrap();
            assert_matches!(publication_status(Some(page), "other"), Err(_));
        } else {
            assert_matches!(publication_status(Some(page), "svc"), Err(_), "{issue}");
        }
    }
}

#[test]
fn test_inventory_requests_carry_the_requested_limit_cursor_and_filter() {
    let cmd = ListCmd {
        cursor: Some("AQ==".to_owned()),
        limit: 500,
    };
    let mut b = FlatBufferBuilder::new();
    let root = list_services_request(&mut b, &cmd).unwrap();
    b.finish_minimal(root);
    let request = flatbuffers::root::<fb::ListServicesRequest>(b.finished_data()).unwrap();
    assert_eq!(request.limit(), 500);
    assert_eq!(bytes(request.cursor()), &[1]);
    b.reset();
    let root = list_module_configs_request(&mut b, &cmd).unwrap();
    b.finish_minimal(root);
    let request = flatbuffers::root::<fb::ListModuleConfigsRequest>(b.finished_data()).unwrap();
    assert_eq!(request.limit(), 500);
    assert_eq!(bytes(request.cursor()), &[1]);
    for filter in [None, Some("parent")] {
        b.reset();
        let cmd = ListVirtualServicesCmd {
            parent: filter.map(str::to_owned),
            parent_incarnation: filter.map(|_| "Cg==".to_owned()),
            cursor: Some("AQ==".to_owned()),
            limit: 500,
        };
        let parent = parent_filter(cmd.parent.as_deref(), cmd.parent_incarnation.as_deref()).unwrap();
        let root = list_virtual_services_request(&mut b, &cmd, parent.as_ref()).unwrap();
        b.finish_minimal(root);
        let request = flatbuffers::root::<fb::ListVirtualServicesRequest>(b.finished_data()).unwrap();
        assert_eq!(request.limit(), 500);
        assert_eq!(bytes(request.cursor()), &[1]);
        assert_eq!(request.parent().and_then(|object| object.name()), filter);
        if let Some(parent) = request.parent() {
            assert_eq!(bytes(parent.incarnation()), &[10]);
        }
    }
}

#[test]
fn test_read_builders_accept_a_usable_name() {
    let mut b = FlatBufferBuilder::new();
    let cmd = SessionsCmd::try_parse_from(["list-sessions", "--name", "vs0", "--limit", "7"]).unwrap();
    let root = sessions_request(&mut b, &cmd).unwrap();
    b.finish_minimal(root);
    let request = flatbuffers::root::<fb::ListSessionsRequest>(b.finished_data()).unwrap();
    assert_eq!((Some("vs0"), 7), (request.name(), request.limit()));

    b.reset();
    let cmd = ServiceStatusCmd::try_parse_from(["status", "--name", "svc0", "--limit", "8"]).unwrap();
    let root = service_status_request(&mut b, &cmd).unwrap();
    b.finish_minimal(root);
    let request = flatbuffers::root::<fb::GetServiceStatusRequest>(b.finished_data()).unwrap();
    assert_eq!((Some("svc0"), 8), (request.name(), request.limit()));

    b.reset();
    let cmd = ModuleConfigStatusCmd::try_parse_from(["status", "--name", "mc0", "--limit", "9"]).unwrap();
    let root = module_config_status_request(&mut b, &cmd).unwrap();
    b.finish_minimal(root);
    let request = flatbuffers::root::<fb::GetModuleConfigStatusRequest>(b.finished_data()).unwrap();
    assert_eq!((Some("mc0"), 9), (request.name(), request.limit()));
}

#[test]
fn test_status_request_pins_only_a_well_formed_incarnation() {
    for pin in [None, Some("Cg==")] {
        let cmd = VirtualServiceStatusCmd {
            name: "vs".to_owned(),
            cursor: None,
            limit: 0,
            incarnation: pin.map(str::to_owned),
        };
        let incarnation = cmd
            .incarnation
            .as_deref()
            .map(|value| request_identity("incarnation", value))
            .transpose()
            .unwrap();
        let mut b = FlatBufferBuilder::new();
        let root = virtual_service_status_request(&mut b, &cmd, incarnation.as_deref()).unwrap();
        b.finish_minimal(root);
        let request = flatbuffers::root::<fb::GetVirtualServiceStatusRequest>(b.finished_data()).unwrap();
        assert_eq!(request.name(), Some("vs"));
        assert_eq!(
            request.incarnation().map(|value| value.bytes()),
            pin.map(|_| &[10u8][..])
        );
    }
    for value in ["", "not base64", &encode_bytes(&[1; 257])] {
        assert_matches!(request_identity("incarnation", value), Err(_));
    }
    assert_eq!(
        request_identity("incarnation", &encode_bytes(&[1; 256])).unwrap(),
        vec![1; 256]
    );
}

#[test]
fn test_accepted_export_checks_real_addresses_and_ports() {
    for (address, port, valid) in [
        (&[192u8, 0, 2, 20][..], Some(65535), true),
        (&[192, 0, 2, 20], Some(65536), false),
        (&[192, 0, 2], None, false),
    ] {
        let mut b = FlatBufferBuilder::new();
        let args = fb::RealKeyArgs {
            destination_address: Some(b.create_vector(address)),
            port,
        };
        let key = fb::RealKey::create(&mut b, &args);
        let real = fb::Real::create(&mut b, &fb::RealArgs { key: Some(key), ..Default::default() });
        let args = fb::RealListArgs {
            members: Some(b.create_vector(&[real])),
        };
        let reals = fb::RealList::create(&mut b, &args);
        let args = fb::VsKeyArgs {
            vip: Some(b.create_vector(&[192u8, 0, 2, 10])),
            ..Default::default()
        };
        let key = fb::VsKey::create(&mut b, &args);
        let args = fb::VirtualServiceArgs {
            key: Some(key),
            parent: Some(object_ref(&mut b, "parent", &[7; 256])),
            reals: Some(reals),
            ..Default::default()
        };
        let root = fb::VirtualService::create(&mut b, &args);
        b.finish_minimal(root);
        let vs = flatbuffers::root::<fb::VirtualService>(b.finished_data()).unwrap();
        let document = VirtualServiceDocument::from_message(vs);
        if valid {
            assert_eq!(document.unwrap().reals[0].port, port);
        } else {
            assert_matches!(document, Err(_));
        }
    }
}

#[test]
fn test_tunnel_unsupported_documents() {
    let gre = SERVICE.replace("encapsulation: ipip", "encapsulation: gre");
    document::parse::<VirtualServiceDocument>(&gre, true).unwrap();
    for document in [
        gre.replace("encapsulation: gre", "encapsulation: nat"),
        format!("{gre}gre_key: 42"),
        format!("{gre}gre_checksum: true"),
        format!("{gre}gre_sequence: 1"),
    ] {
        assert!(document::parse::<VirtualServiceDocument>(&document, true).is_err());
    }
}
