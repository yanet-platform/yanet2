//! The CLI reads the same fixed F30 snapshots checked by the Go exporter.
//!
//! The stand-in wraps the original bytes in a single page. Only the cases
//! that vary diagnostic identities build their own snapshots.

mod support;

use core::time::Duration;
use std::{fs, sync::Arc};

use flatbuffers::FlatBufferBuilder;
use support::{Page, fb, finish, hex, object, real};
use tokio::{process::Command, time::timeout};
use tonic::transport::{Server, server::TcpIncoming};

/// Two reals with the second explicitly disabled.
const VS_EXPORT: &str = "\
0c 00 00 00 08 00 0a 00 09 00 04 00 08 00 00 00
10 00 00 00 00 01 0a 00 10 00 0c 00 08 00 04 00
0a 00 00 00 0c 00 00 00 00 10 00 00 9c 00 00 00
02 00 00 00 4c 00 00 00 04 00 00 00 c6 ff ff ff
00 00 00 00 c8 00 00 00 04 00 00 00 14 ff ff ff
08 00 00 00 0c 00 00 00 03 00 00 00 b1 b2 b3 00
28 ff ff ff 91 1f 00 00 04 00 00 00 04 00 00 00
c6 33 64 07 00 00 0a 00 10 00 0c 00 08 00 07 00
0a 00 00 00 00 00 00 01 64 00 00 00 04 00 00 00
58 ff ff ff 08 00 00 00 0c 00 00 00 02 00 00 00
a1 a2 00 00 6c ff ff ff 90 1f 00 00 04 00 00 00
04 00 00 00 c0 00 02 14 00 00 00 00 0c 00 14 00
10 00 0c 00 08 00 04 00 0c 00 00 00 10 00 00 00
70 00 00 00 94 00 00 00 a4 00 00 00 7a ff ff ff
04 00 00 00 02 00 00 00 2c 00 00 00 04 00 00 00
b8 ff ff ff c8 00 00 00 04 00 00 00 c4 ff ff ff
91 1f 00 00 04 00 00 00 04 00 00 00 c6 33 64 07
00 00 00 00 dc ff ff ff 64 00 00 00 04 00 00 00
e8 ff ff ff 90 1f 00 00 04 00 00 00 04 00 00 00
c0 00 02 14 00 00 00 00 08 00 0c 00 08 00 04 00
08 00 00 00 08 00 00 00 0c 00 00 00 01 00 00 00
01 00 00 00 06 00 00 00 70 61 72 65 6e 74 00 00
00 00 06 00 08 00 04 00 06 00 00 00 04 00 00 00
04 00 00 00 c0 00 02 0a 00 00 00 00 03 00 00 00
76 73 30 00
";

/// The same service with no administrative decision for the second real.
const VS_EXPORT_UNKNOWN_ADMIN: &str = "\
0c 00 00 00 08 00 0a 00 09 00 04 00 08 00 00 00
10 00 00 00 00 01 0a 00 10 00 0c 00 08 00 04 00
0a 00 00 00 0c 00 00 00 00 10 00 00 98 00 00 00
02 00 00 00 48 00 00 00 04 00 00 00 08 ff ff ff
c8 00 00 00 04 00 00 00 14 ff ff ff 08 00 00 00
0c 00 00 00 03 00 00 00 b1 b2 b3 00 28 ff ff ff
91 1f 00 00 04 00 00 00 04 00 00 00 c6 33 64 07
00 00 0a 00 10 00 0c 00 08 00 07 00 0a 00 00 00
00 00 00 01 64 00 00 00 04 00 00 00 58 ff ff ff
08 00 00 00 0c 00 00 00 02 00 00 00 a1 a2 00 00
6c ff ff ff 90 1f 00 00 04 00 00 00 04 00 00 00
c0 00 02 14 00 00 00 00 0c 00 14 00 10 00 0c 00
08 00 04 00 0c 00 00 00 10 00 00 00 70 00 00 00
94 00 00 00 a4 00 00 00 7a ff ff ff 04 00 00 00
02 00 00 00 2c 00 00 00 04 00 00 00 b8 ff ff ff
c8 00 00 00 04 00 00 00 c4 ff ff ff 91 1f 00 00
04 00 00 00 04 00 00 00 c6 33 64 07 00 00 00 00
dc ff ff ff 64 00 00 00 04 00 00 00 e8 ff ff ff
90 1f 00 00 04 00 00 00 04 00 00 00 c0 00 02 14
00 00 00 00 08 00 0c 00 08 00 04 00 08 00 00 00
08 00 00 00 0c 00 00 00 01 00 00 00 01 00 00 00
06 00 00 00 70 61 72 65 6e 74 00 00 00 00 06 00
08 00 04 00 06 00 00 00 04 00 00 00 04 00 00 00
c0 00 02 0a 00 00 00 00 03 00 00 00 76 73 30 00
";

/// Bindings retain the order of the two virtual services.
const MODULE_CONFIG_EXPORT: &str = "\
0c 00 00 00 08 00 0c 00 0b 00 04 00 08 00 00 00
08 00 00 00 00 00 00 02 8e ff ff ff 10 00 00 00
0c 00 10 00 0c 00 08 00 00 00 04 00 0c 00 00 00
0c 00 00 00 5c 00 00 00 d4 00 00 00 b2 ff ff ff
04 00 00 00 02 00 00 00 24 00 00 00 04 00 00 00
68 ff ff ff 08 00 00 00 0c 00 00 00 02 00 00 00
02 02 00 00 03 00 00 00 76 73 31 00 84 ff ff ff
08 00 00 00 0c 00 00 00 01 00 00 00 01 00 00 00
03 00 00 00 76 73 30 00 00 00 06 00 08 00 04 00
06 00 00 00 04 00 00 00 02 00 00 00 38 00 00 00
04 00 00 00 bc ff ff ff 08 00 00 00 0c 00 00 00
01 00 00 00 03 00 00 00 d0 ff ff ff 08 00 00 00
0c 00 00 00 02 00 00 00 02 02 00 00 03 00 00 00
76 73 31 00 ec ff ff ff 08 00 00 00 14 00 00 00
01 00 00 00 03 00 00 00 08 00 0c 00 08 00 04 00
08 00 00 00 08 00 00 00 0c 00 00 00 01 00 00 00
01 00 00 00 03 00 00 00 76 73 30 00 03 00 00 00
6d 63 30 00
";

/// A service snapshot binds a name to its policy reference.
const SERVICE_EXPORT: &str = "\
0c 00 00 00 08 00 0c 00 0b 00 04 00 08 00 00 00
08 00 00 00 00 00 00 03 f4 ff ff ff 10 00 00 00
2c 00 00 00 08 00 0c 00 08 00 04 00 08 00 00 00
08 00 00 00 10 00 00 00 04 00 00 00 73 76 63 30
00 00 00 00 03 00 00 00 73 6c 62 00 04 00 00 00
73 76 63 30 00 00 00 00
";

#[derive(Clone)]
struct Observation {
    address: Vec<u8>,
    port: Option<u32>,
    incarnation: Vec<u8>,
    weight: u32,
    enabled: Option<bool>,
}

fn real_state(
    (address, port): (&[u8], Option<u32>),
    incarnation: &[u8],
    weight: u32,
    enabled: Option<bool>,
) -> Observation {
    Observation {
        address: address.to_vec(),
        port,
        incarnation: incarnation.to_vec(),
        weight,
        enabled,
    }
}

fn observations() -> [Observation; 2] {
    [
        real_state((&[192, 0, 2, 20], Some(8080)), &[0xa1, 0xa2], 100, Some(true)),
        real_state((&[198, 51, 100, 7], Some(8081)), &[0xb1, 0xb2, 0xb3], 200, Some(false)),
    ]
}

fn vs_export(states: &[Observation]) -> Vec<u8> {
    let mut b = FlatBufferBuilder::new();
    let args = fb::VsKeyArgs {
        vip: Some(b.create_vector(&[192u8, 0, 2, 10])),
        ..Default::default()
    };
    let key = fb::VsKey::create(&mut b, &args);
    let members = observations().map(|item| {
        let args = fb::RealKeyArgs {
            destination_address: Some(b.create_vector(&item.address)),
            port: item.port,
        };
        let key = fb::RealKey::create(&mut b, &args);
        fb::Real::create(
            &mut b,
            &fb::RealArgs {
                key: Some(key),
                initial_weight: Some(item.weight),
                assignment_id: None,
                initial_admin_enabled: None,
                metadata: None,
            },
        )
    });
    let args = fb::RealListArgs {
        members: Some(b.create_vector(&members)),
    };
    let reals = fb::RealList::create(&mut b, &args);
    let args = fb::VirtualServiceArgs {
        name: Some(b.create_string("vs0")),
        key: Some(key),
        parent: Some(object(&mut b, "parent", &[1])),
        reals: Some(reals),
        ..Default::default()
    };
    let vs = fb::VirtualService::create(&mut b, &args);
    let states: Vec<_> = states
        .iter()
        .map(|state| {
            let args = fb::AcceptedRealArgs {
                real: Some(real(&mut b, &state.address, state.port, &state.incarnation)),
                configured_weight: state.weight,
                admin_enabled: state.enabled,
            };
            fb::AcceptedReal::create(&mut b, &args)
        })
        .collect();
    let args = fb::VsExportArgs {
        vs: Some(vs),
        actual_slots: 4096,
        real_state: Some(b.create_vector(&states)),
    };
    let export = fb::VsExport::create(&mut b, &args);
    let args = fb::SnapshotArgs {
        body_type: fb::Export::VsExport,
        body: Some(export.as_union_value()),
    };
    let root = fb::Snapshot::create(&mut b, &args);
    finish(b, root)
}

fn response(kind: fb::Export, body: &[u8], encoding_version: u32) -> Vec<u8> {
    let mut b = FlatBufferBuilder::new();
    let args = fb::AcceptedVersionArgs {
        incarnation: Some(b.create_vector(&[1u8])),
        token: Some(b.create_vector(&[2u8])),
    };
    let accepted = fb::AcceptedVersion::create(&mut b, &args);
    let args = fb::SnapshotPageArgs {
        accepted: Some(accepted),
        encoding_version,
        total_bytes: body.len() as u64,
        chunk: Some(b.create_vector(body)),
        complete: true,
        ..Default::default()
    };
    let page = Some(fb::SnapshotPage::create(&mut b, &args));
    match kind {
        fb::Export::VsExport => {
            let root = fb::GetVirtualServiceResponse::create(&mut b, &fb::GetVirtualServiceResponseArgs { page });
            finish(b, root)
        }
        fb::Export::ModuleConfigExport => {
            let root = fb::GetModuleConfigResponse::create(&mut b, &fb::GetModuleConfigResponseArgs { page });
            finish(b, root)
        }
        fb::Export::ServiceExport => {
            let root = fb::GetServiceResponse::create(&mut b, &fb::GetServiceResponseArgs { page });
            finish(b, root)
        }
        _ => panic!("invalid fixture kind"),
    }
}

fn vs_response(body: &[u8]) -> Vec<u8> {
    response(fb::Export::VsExport, body, 2)
}

fn binary() -> std::ffi::OsString {
    std::env::var_os("L3B_CLI_BIN").unwrap_or_else(|| env!("CARGO_BIN_EXE_yanet-cli-l3b").into())
}

/// Names the file under test.
///
/// `L3B_CLI_BIN` selects the installed binary; without it the Cargo build runs.
/// The line goes to stderr, so a log says which one produced the evidence.
fn announce_binary() {
    eprintln!("l3b binary: {}", binary().to_string_lossy());
}

async fn run(config: &std::path::Path, endpoint: &str, args: &[&str]) -> std::process::Output {
    timeout(
        Duration::from_secs(10),
        Command::new(binary())
            .env_clear()
            .env("YANET_CONFIG", config)
            .args(["--endpoint", endpoint, "--auth", "none", "--format", "human"])
            .args(["v2"])
            .args(args)
            .kill_on_drop(true)
            .output(),
    )
    .await
    .expect("the CLI did not finish")
    .expect("the CLI did not run")
}

async fn serve_and_run(message: Vec<u8>, args: &[&str]) -> std::process::Output {
    let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
    let server = Server::builder()
        .add_service(Page(Arc::new(message)))
        .serve_with_incoming(incoming);

    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();

    let run = async { run(&config, &endpoint, args).await };

    tokio::select! {
        result = server => panic!("the stand-in stopped: {result:?}"),
        output = run => output,
    }
}

#[tokio::test]
async fn test_large_response_reaches_the_local_export_limit() {
    let message = vs_response(&vec![0; 5 << 20]);
    let output = serve_and_run(message, &["vs", "get", "--name", "vs0"]).await;
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(!output.status.success());
    assert!(stderr.contains("5242880") && stderr.contains("4194304"), "{stderr}");
}

#[tokio::test]
async fn test_the_reference_vs_export_reads_back_through_the_binary() {
    announce_binary();
    let output = serve_and_run(vs_response(&hex(VS_EXPORT)), &["vs", "get", "--name", "vs0"]).await;
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert_eq!(Some(0), output.status.code(), "{stderr}");
    let stdout = String::from_utf8_lossy(&output.stdout);

    for expected in [
        "vip: 192.0.2.10",
        "destination: 192.0.2.20",
        "destination: 198.51.100.7",
        "# actual_slots: 4096",
        "# real 192.0.2.20:8080 incarnation=oaI= configured_weight=100 admin_enabled=true",
        "# real 198.51.100.7:8081 incarnation=sbKz configured_weight=200 admin_enabled=false",
    ] {
        assert!(stdout.contains(expected), "{expected} is missing from {stdout}");
    }
    // The repeated elements keep the order the body carries.
    let first = stdout.find("destination: 192.0.2.20").expect("the first real");
    let second = stdout.find("destination: 198.51.100.7").expect("the second real");
    assert!(first < second, "the reals came out of order: {stdout}");
}

#[tokio::test]
async fn test_the_reference_module_config_export_reads_back_through_the_binary() {
    announce_binary();
    let output = serve_and_run(
        response(fb::Export::ModuleConfigExport, &hex(MODULE_CONFIG_EXPORT), 2),
        &["module-config", "get", "--name", "mc0"],
    )
    .await;
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert_eq!(Some(0), output.status.code(), "{stderr}");
    let stdout = String::from_utf8_lossy(&output.stdout);

    for expected in ["name: vs0", "name: vs1", "incarnation: AQ==", "incarnation: AgI="] {
        assert!(stdout.contains(expected), "{expected} is missing from {stdout}");
    }
    let first = stdout.find("name: vs0").expect("the first binding");
    let second = stdout.find("name: vs1").expect("the second binding");
    assert!(first < second, "the bindings came out of order: {stdout}");
}

#[tokio::test]
async fn test_the_reference_service_export_reads_back_through_the_binary() {
    announce_binary();
    let output = serve_and_run(
        response(fb::Export::ServiceExport, &hex(SERVICE_EXPORT), 2),
        &["service", "get", "--name", "svc0"],
    )
    .await;
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert_eq!(Some(0), output.status.code(), "{stderr}");
    let stdout = String::from_utf8_lossy(&output.stdout);

    assert!(stdout.contains("# svc0"), "the service name is missing from {stdout}");
    assert!(stdout.contains("# accepted incarnation="), "{stdout}");
}

#[tokio::test]
async fn test_an_unknown_chunk_version_is_refused_before_any_output() {
    announce_binary();
    // A valid body under an unsupported version must fail before decoding.
    let output = serve_and_run(
        response(fb::Export::VsExport, &hex(VS_EXPORT), 1),
        &["vs", "get", "--name", "vs0"],
    )
    .await;
    assert_ne!(Some(0), output.status.code(), "the page was accepted");
    assert!(
        output.stdout.is_empty(),
        "the refused page wrote {} bytes to stdout",
        output.stdout.len()
    );
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(stderr.contains("not supported"), "{stderr}");
}

/// An absent administrative state must not read as "disabled".
///
/// Absence means the accepted snapshot records no administrative decision.
#[tokio::test]
async fn test_an_unknown_administrative_state_is_not_rendered_as_disabled() {
    announce_binary();
    let output = serve_and_run(
        vs_response(&hex(VS_EXPORT_UNKNOWN_ADMIN)),
        &["vs", "get", "--name", "vs0"],
    )
    .await;
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert_eq!(Some(0), output.status.code(), "{stderr}");
    let stdout = String::from_utf8_lossy(&output.stdout);
    assert!(
        stdout.contains("# real 198.51.100.7:8081 incarnation=sbKz configured_weight=200 admin_enabled=-"),
        "the unknown administrative state was not reported as unknown: {stdout}"
    );
}

#[tokio::test]
async fn test_the_wrong_snapshot_kind_is_refused_before_any_output() {
    let output = serve_and_run(
        response(fb::Export::ServiceExport, &hex(MODULE_CONFIG_EXPORT), 2),
        &["service", "get", "--name", "svc0"],
    )
    .await;
    assert!(!output.status.success());
    assert!(output.stdout.is_empty());
}

#[tokio::test]
async fn test_two_real_states_of_one_identity_are_refused() {
    announce_binary();
    let [first, second] = observations();
    let duplicate = Observation { weight: 300, ..second.clone() };
    let body = vs_export(&[first, second, duplicate]);

    let output = serve_and_run(vs_response(&body), &["vs", "get", "--name", "vs0"]).await;
    assert_ne!(Some(0), output.status.code(), "the ambiguous export was accepted");
    assert!(
        output.stdout.is_empty(),
        "the refused export wrote {} bytes to stdout",
        output.stdout.len()
    );
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(stderr.contains("two real states for 198.51.100.7:8081"), "{stderr}");
}

/// `real_state` is map-like and its encoding fixes one order: address by length
/// and then bytes, an absent port before a present one, the incarnation by
/// length and then bytes. A body that hands the elements in another order is
/// refused, not sorted: sorting would print a snapshot the export does not
/// describe, so the refusal comes before any output and names the element.
#[tokio::test]
async fn test_a_real_state_out_of_order_is_refused_before_any_output() {
    announce_binary();
    let body = vs_export(&[
        real_state((&[198, 51, 100, 7], Some(8081)), &[0xB1, 0xB2, 0xB3], 200, Some(false)),
        real_state((&[192, 0, 2, 20], Some(8080)), &[0xA1, 0xA2], 100, Some(true)),
    ]);
    let output = serve_and_run(vs_response(&body), &["vs", "get", "--name", "vs0"]).await;
    assert_ne!(Some(0), output.status.code(), "an unordered export was accepted");
    assert!(
        output.stdout.is_empty(),
        "the refused export wrote {} bytes to stdout",
        output.stdout.len()
    );
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(stderr.contains("not in the fixed order"), "{stderr}");
    assert!(
        stderr.contains("192.0.2.20:8080"),
        "the refusal does not name the element that breaks the order: {stderr}"
    );
}

/// The incarnation is compared by length and then by bytes, so `0xff` precedes
/// `0x0001` although the second is the smaller number. The same two elements in
/// the accepted order read back, so the refusal is about the rule and not about
/// the data.
#[tokio::test]
async fn test_the_incarnation_is_ordered_by_length_before_value() {
    announce_binary();
    let short = real_state((&[192, 0, 2, 20], Some(8080)), &[0xFF], 100, Some(true));
    let long = real_state((&[192, 0, 2, 20], Some(8080)), &[0x00, 0x01], 100, Some(true));

    let refused = serve_and_run(
        vs_response(&vs_export(&[long.clone(), short.clone()])),
        &["vs", "get", "--name", "vs0"],
    )
    .await;
    assert_ne!(
        Some(0),
        refused.status.code(),
        "a numeric incarnation order was accepted"
    );
    assert!(
        refused.stdout.is_empty(),
        "the refused export wrote {} bytes to stdout",
        refused.stdout.len()
    );
    let stderr = String::from_utf8_lossy(&refused.stderr);
    assert!(stderr.contains("not in the fixed order"), "{stderr}");
    // The exact sentence pins the previous/current direction and both
    // incarnations.
    let expected = concat!(
        "the accepted export lists 192.0.2.20:8080 incarnation=/w== after ",
        "192.0.2.20:8080 incarnation=AAE=; the real state is not in the fixed order",
    );
    assert_eq!(1, stderr.matches(expected).count(), "{stderr}");
    assert!(
        stderr.lines().next().is_some_and(|line| line.ends_with(expected)),
        "the refusal does not read as one exact sentence: {stderr}"
    );

    let accepted = serve_and_run(vs_response(&vs_export(&[short, long])), &["vs", "get", "--name", "vs0"]).await;
    let stderr = String::from_utf8_lossy(&accepted.stderr);
    assert_eq!(Some(0), accepted.status.code(), "{stderr}");
    let stdout = String::from_utf8_lossy(&accepted.stdout);
    let short_at = stdout
        .find("# real 192.0.2.20:8080 incarnation=/w==")
        .expect("the one-byte incarnation");
    let long_at = stdout
        .find("# real 192.0.2.20:8080 incarnation=AAE=")
        .expect("the two-byte incarnation");
    assert!(short_at < long_at, "the incarnations came out of order: {stdout}");
}

/// Key fields are compared in the fixed precedence.
///
/// A pair whose fields disagree is ascending in the fixed order and must be
/// accepted; a comparator that put the port or the incarnation first would call
/// it descending and refuse it.
#[tokio::test]
async fn test_key_fields_are_compared_in_the_fixed_precedence() {
    announce_binary();

    // The address decides before the port: 8080 is greater than 80.
    let address_low = real_state((&[192, 0, 2, 20], Some(8080)), &[0xA1], 100, Some(true));
    let address_high = real_state((&[198, 51, 100, 7], Some(80)), &[0xA1], 100, Some(true));
    // The address length decides before the port: 8080 is greater than 80.
    let ipv4 = real_state((&[192, 0, 2, 20], Some(8080)), &[0xA1], 100, Some(true));
    let ipv6 = real_state(
        (&[0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1], Some(80)),
        &[0xA1],
        100,
        Some(true),
    );
    // The port decides before the incarnation: 0x02 is greater than 0x01.
    let port_low = real_state((&[192, 0, 2, 20], Some(8080)), &[0x02], 100, Some(true));
    let port_high = real_state((&[192, 0, 2, 20], Some(8081)), &[0x01], 100, Some(true));

    for (label, first, second) in [
        ("address before port", &address_low, &address_high),
        ("address length before port", &ipv4, &ipv6),
        ("port before incarnation", &port_low, &port_high),
    ] {
        let accepted = serve_and_run(
            vs_response(&vs_export(&[first.clone(), second.clone()])),
            &["vs", "get", "--name", "vs0"],
        )
        .await;
        let stderr = String::from_utf8_lossy(&accepted.stderr);
        assert_eq!(Some(0), accepted.status.code(), "{label} was refused: {stderr}");

        let refused = serve_and_run(
            vs_response(&vs_export(&[second.clone(), first.clone()])),
            &["vs", "get", "--name", "vs0"],
        )
        .await;
        assert_ne!(Some(0), refused.status.code(), "the reverse of {label} was accepted");
        assert!(
            refused.stdout.is_empty(),
            "the refused reverse of {label} wrote {} bytes to stdout",
            refused.stdout.len()
        );
    }
}

/// An absent port sorts before a present one, and the incarnation still decides
/// the order when both ports are absent. Each wrong body is refused before any
/// output; the accepted one shows both groups in the fixed order.
#[tokio::test]
async fn test_an_absent_port_is_ordered_before_a_present_one() {
    announce_binary();
    let present = real_state((&[192, 0, 2, 20], Some(8080)), &[0xA1, 0xA2], 100, Some(true));
    let absent = real_state((&[192, 0, 2, 20], None), &[0xA1, 0xA2], 100, Some(true));

    let refused = serve_and_run(
        vs_response(&vs_export(&[present.clone(), absent.clone()])),
        &["vs", "get", "--name", "vs0"],
    )
    .await;
    assert_ne!(
        Some(0),
        refused.status.code(),
        "a present port before an absent one was accepted"
    );
    assert!(
        refused.stdout.is_empty(),
        "the refused export wrote {} bytes to stdout",
        refused.stdout.len()
    );
    let stderr = String::from_utf8_lossy(&refused.stderr);
    assert!(stderr.contains("not in the fixed order"), "{stderr}");

    let second = real_state((&[192, 0, 2, 20], None), &[0x02], 100, Some(true));
    let first = real_state((&[192, 0, 2, 20], None), &[0x01], 100, Some(true));
    let refused = serve_and_run(
        vs_response(&vs_export(&[second, first])),
        &["vs", "get", "--name", "vs0"],
    )
    .await;
    assert_ne!(
        Some(0),
        refused.status.code(),
        "two incarnations of one port-less identity were accepted in reverse"
    );
    assert!(
        refused.stdout.is_empty(),
        "the refused export wrote {} bytes to stdout",
        refused.stdout.len()
    );
    let stderr = String::from_utf8_lossy(&refused.stderr);
    assert!(stderr.contains("not in the fixed order"), "{stderr}");
    assert!(stderr.contains("incarnation=AQ=="), "{stderr}");
    assert!(stderr.contains("incarnation=Ag=="), "{stderr}");

    let accepted = serve_and_run(
        vs_response(&vs_export(&[absent, present])),
        &["vs", "get", "--name", "vs0"],
    )
    .await;
    let stderr = String::from_utf8_lossy(&accepted.stderr);
    assert_eq!(Some(0), accepted.status.code(), "{stderr}");
    let stdout = String::from_utf8_lossy(&accepted.stdout);
    let absent_at = stdout
        .find("# real 192.0.2.20 incarnation=")
        .expect("the port-less identity");
    let present_at = stdout
        .find("# real 192.0.2.20:8080 incarnation=")
        .expect("the present port");
    assert!(absent_at < present_at, "the port groups came out of order: {stdout}");
}

/// The address is compared by length before its bytes, and the two rules
/// disagree here: the IPv6 address starts with 0x20 and the IPv4 with 0xc0, so
/// plain byte order would put the IPv6 element first while the format puts the
/// shorter address first. The refused body states the byte order; the accepted
/// one states the length order.
#[tokio::test]
async fn test_the_address_is_ordered_by_length_before_bytes() {
    announce_binary();
    let ipv4 = real_state((&[192, 0, 2, 1], Some(8080)), &[0xA1], 100, Some(true));
    let ipv6 = real_state(
        (
            &[0x20, 0x01, 0x0d, 0xb8, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 0, 1],
            Some(8080),
        ),
        &[0xA1],
        100,
        Some(true),
    );

    let refused = serve_and_run(
        vs_response(&vs_export(&[ipv6.clone(), ipv4.clone()])),
        &["vs", "get", "--name", "vs0"],
    )
    .await;
    assert_ne!(
        Some(0),
        refused.status.code(),
        "byte order was accepted as the address order"
    );
    assert!(
        refused.stdout.is_empty(),
        "the refused export wrote {} bytes to stdout",
        refused.stdout.len()
    );
    let stderr = String::from_utf8_lossy(&refused.stderr);
    assert!(stderr.contains("not in the fixed order"), "{stderr}");

    let accepted = serve_and_run(vs_response(&vs_export(&[ipv4, ipv6])), &["vs", "get", "--name", "vs0"]).await;
    let stderr = String::from_utf8_lossy(&accepted.stderr);
    assert_eq!(Some(0), accepted.status.code(), "{stderr}");
    let stdout = String::from_utf8_lossy(&accepted.stdout);
    // The descriptor's own VIP is 192.0.2.10, so a bare address search would
    // match that line instead of a diagnostic; the marker names the diagnostic.
    let short_at = stdout.find("# real 192.0.2.1:8080").expect("the shorter address");
    let long_at = stdout.find("# real 2001:db8::1:8080").expect("the longer address");
    assert!(short_at < long_at, "the addresses came out in byte order: {stdout}");
}

/// Present ports are compared by value, so 8080 precedes 8081. The refused body
/// hands them in descending order; the accepted one hands them ascending and
/// reads back in that order.
#[tokio::test]
async fn test_present_ports_are_ordered_by_value() {
    announce_binary();
    let low = real_state((&[192, 0, 2, 20], Some(8080)), &[0xA1], 100, Some(true));
    let high = real_state((&[192, 0, 2, 20], Some(8081)), &[0xA1], 100, Some(true));

    let refused = serve_and_run(
        vs_response(&vs_export(&[high.clone(), low.clone()])),
        &["vs", "get", "--name", "vs0"],
    )
    .await;
    assert_ne!(Some(0), refused.status.code(), "descending ports were accepted");
    assert!(
        refused.stdout.is_empty(),
        "the refused export wrote {} bytes to stdout",
        refused.stdout.len()
    );
    let stderr = String::from_utf8_lossy(&refused.stderr);
    assert!(stderr.contains("not in the fixed order"), "{stderr}");

    let accepted = serve_and_run(vs_response(&vs_export(&[low, high])), &["vs", "get", "--name", "vs0"]).await;
    let stderr = String::from_utf8_lossy(&accepted.stderr);
    assert_eq!(Some(0), accepted.status.code(), "{stderr}");
    let stdout = String::from_utf8_lossy(&accepted.stdout);
    let low_at = stdout.find("# real 192.0.2.20:8080").expect("the lower port");
    let high_at = stdout.find("# real 192.0.2.20:8081").expect("the higher port");
    assert!(low_at < high_at, "the ports came out descending: {stdout}");
}

/// A present port 0 is not the absent port. The format separates absence from a
/// value, and both sides of the wire keep them apart, so a reader that folds 0
/// into "absent" would call these one identity and refuse a valid export. The
/// accepted order prints both, the absent group first; the reversed order is
/// refused.
#[tokio::test]
async fn test_a_present_port_zero_is_not_the_absent_port() {
    announce_binary();
    let absent = real_state((&[192, 0, 2, 20], None), &[0xA1], 100, Some(true));
    let zero = real_state((&[192, 0, 2, 20], Some(0)), &[0xA1], 100, Some(true));

    let refused = serve_and_run(
        vs_response(&vs_export(&[zero.clone(), absent.clone()])),
        &["vs", "get", "--name", "vs0"],
    )
    .await;
    assert_ne!(
        Some(0),
        refused.status.code(),
        "port 0 was accepted before the absent port"
    );
    assert!(
        refused.stdout.is_empty(),
        "the refused export wrote {} bytes to stdout",
        refused.stdout.len()
    );
    let stderr = String::from_utf8_lossy(&refused.stderr);
    assert!(stderr.contains("not in the fixed order"), "{stderr}");

    let accepted = serve_and_run(
        vs_response(&vs_export(&[absent, zero])),
        &["vs", "get", "--name", "vs0"],
    )
    .await;
    let stderr = String::from_utf8_lossy(&accepted.stderr);
    assert_eq!(Some(0), accepted.status.code(), "{stderr}");
    let stdout = String::from_utf8_lossy(&accepted.stdout);
    let absent_at = stdout
        .find("# real 192.0.2.20 incarnation=")
        .expect("the port-less identity");
    let zero_at = stdout
        .find("# real 192.0.2.20:0 incarnation=")
        .expect("the recorded zero port");
    assert!(absent_at < zero_at, "absence and port 0 were not separated: {stdout}");
}

/// The address is compared by its bytes, not by its rendered text.
///
/// Equal length makes a length-only comparator see one identity, and the two
/// orders disagree here: `198.51.99.1` precedes `198.51.100.7` byte for byte,
/// while the rendered strings put `198.51.100.7` first. A comparator over the
/// text would refuse the accepted body and accept the refused one.
#[tokio::test]
async fn test_equal_length_addresses_are_ordered_by_bytes() {
    announce_binary();
    let low = real_state((&[198, 51, 99, 1], Some(8080)), &[0xA1], 100, Some(true));
    let high = real_state((&[198, 51, 100, 7], Some(8080)), &[0xA1], 100, Some(true));

    let refused = serve_and_run(
        vs_response(&vs_export(&[high.clone(), low.clone()])),
        &["vs", "get", "--name", "vs0"],
    )
    .await;
    assert_ne!(
        Some(0),
        refused.status.code(),
        "a length-only address order was accepted"
    );
    assert!(
        refused.stdout.is_empty(),
        "the refused export wrote {} bytes to stdout",
        refused.stdout.len()
    );
    let stderr = String::from_utf8_lossy(&refused.stderr);
    assert!(stderr.contains("not in the fixed order"), "{stderr}");

    let accepted = serve_and_run(vs_response(&vs_export(&[low, high])), &["vs", "get", "--name", "vs0"]).await;
    let stderr = String::from_utf8_lossy(&accepted.stderr);
    assert_eq!(Some(0), accepted.status.code(), "{stderr}");
    let stdout = String::from_utf8_lossy(&accepted.stdout);
    let low_at = stdout.find("# real 198.51.99.1:8080").expect("the lower address");
    let high_at = stdout.find("# real 198.51.100.7:8080").expect("the higher address");
    assert!(low_at < high_at, "the addresses came out in the wrong order: {stdout}");
}
