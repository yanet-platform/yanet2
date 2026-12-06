//! The F30 reference bodies, read by the real binary.
//!
//! Each body is the version 1 chunk payload of one accepted export, taken
//! verbatim from `docs`-adjacent reference fixtures: an independent encoder
//! produced these bytes, not this crate. The stand-in serves them inside a
//! `SnapshotPage`, so the run covers the page frame, the chain checks, the
//! export decode and the renderer.
//!
//! The bodies are hand-encoded here as well: this file builds the page frames
//! from wire tags rather than from generated types, so nothing under test
//! contributes to the bytes it is asked to read.
//!
//! Every fixture carries repeated elements that must survive in order.

use core::{
    convert::Infallible,
    future::{Ready, ready},
    pin::Pin,
    task::{Context, Poll},
    time::Duration,
};
use std::{fs, sync::Arc};

use tokio::{process::Command, time::timeout};
use tonic::{
    body::Body,
    codegen::{
        Bytes, Service,
        http::{HeaderMap, Request, Response, header},
    },
    server::NamedService,
    transport::{Server, server::TcpIncoming},
};

/// `VsExport`: two reals and two accepted real states.
const VS_EXPORT: &str = "0a3f8a01037673309201060a04c000020a9a010b0a06706172656e74120101a2011f0a0d0a090a04c000021410903f10640a0e0a090a04c633640710913f10c8011080201a150a0f0a090a04c000021410903f1202a1a2106418011a170a100a090a04c633640710913f1203b1b2b310c8011800";

/// The same accepted state with one real's administrative state unknown: the
/// field is absent, so the body is two bytes shorter than the disabled one.
const VS_EXPORT_UNKNOWN_ADMIN: &str = "0a3f8a01037673309201060a04c000020a9a010b0a06706172656e74120101a2011f0a0d0a090a04c000021410903f10640a0e0a090a04c633640710913f10c8011080201a150a0f0a090a04c000021410903f1202a1a2106418011a150a100a090a04c633640710913f1203b1b2b310c801";

/// `ModuleConfigExport`: two bindings.
const MODULE_CONFIG_EXPORT: &str = "0a1e8a01036d63309201150a080a037673301201010a090a0376733112020202";

/// `ServiceExport`: two rules.
const SERVICE_EXPORT: &str = "0a047376633012540a01111201221a013322490a1f0a00120566697273745a0e0a050d0000010a12050d0000ffff6a040a0012000a260a0208010a02080212067365636f6e645a040a0012006a0e0a050d0000020a12050d00ffffff";

/// One response body: the framed message, then the status trailers.
struct GrpcBody {
    data: Option<Bytes>,
    trailers: Option<HeaderMap>,
}

impl http_body::Body for GrpcBody {
    type Data = Bytes;
    type Error = Infallible;

    fn poll_frame(
        self: Pin<&mut Self>,
        _: &mut Context<'_>,
    ) -> Poll<Option<Result<http_body::Frame<Bytes>, Self::Error>>> {
        let this = self.get_mut();
        if let Some(data) = this.data.take() {
            return Poll::Ready(Some(Ok(http_body::Frame::data(data))));
        }
        this.trailers
            .take()
            .map(|trailers| Poll::Ready(Some(Ok(http_body::Frame::trailers(trailers)))))
            .unwrap_or(Poll::Ready(None))
    }
}

/// Serves one prepared message on every path of the stand-in service.
#[derive(Clone)]
struct Page(Arc<Vec<u8>>);

impl NamedService for Page {
    const NAME: &'static str = "modules.l3b.controlplane.l3bpb.v2.L3bService";
}

impl Service<Request<Body>> for Page {
    type Response = Response<GrpcBody>;
    type Error = Infallible;
    type Future = Ready<Result<Self::Response, Self::Error>>;

    fn poll_ready(&mut self, _: &mut Context<'_>) -> Poll<Result<(), Self::Error>> {
        Poll::Ready(Ok(()))
    }

    fn call(&mut self, _: Request<Body>) -> Self::Future {
        let mut framed = Vec::with_capacity(self.0.len() + 5);
        framed.push(0u8);
        framed.extend_from_slice(&(self.0.len() as u32).to_be_bytes());
        framed.extend_from_slice(&self.0);

        let mut trailers = HeaderMap::new();
        trailers.insert("grpc-status", "0".parse().expect("a status value"));

        let mut response = Response::new(GrpcBody {
            data: Some(Bytes::from(framed)),
            trailers: Some(trailers),
        });
        response.headers_mut().insert(
            header::CONTENT_TYPE,
            "application/grpc".parse().expect("a content type"),
        );
        ready(Ok(response))
    }
}

fn varint(mut value: u64) -> Vec<u8> {
    let mut out = Vec::new();
    loop {
        let byte = (value & 0x7f) as u8;
        value >>= 7;
        if value == 0 {
            out.push(byte);
            return out;
        }
        out.push(byte | 0x80);
    }
}

fn field(number: u32, wire: u32, payload: &[u8]) -> Vec<u8> {
    let mut out = varint(u64::from((number << 3) | wire));
    out.extend_from_slice(payload);
    out
}

fn bytes_field(number: u32, payload: &[u8]) -> Vec<u8> {
    let mut out = field(number, 2, &varint(payload.len() as u64));
    out.extend_from_slice(payload);
    out
}

fn varint_field(number: u32, value: u64) -> Vec<u8> {
    field(number, 0, &varint(value))
}

/// One page carrying the whole body: one identity, one encoding version, one
/// total, the body at offset zero and complete.
fn page(chunk: &str, encoding_version: u64) -> Vec<u8> {
    page_bytes(&hex(chunk), encoding_version)
}

fn page_bytes(body: &[u8], encoding_version: u64) -> Vec<u8> {
    let mut accepted = bytes_field(1, &[0x01]);
    accepted.extend(bytes_field(2, &[0x02]));

    let mut page = bytes_field(1, &accepted);
    page.extend(varint_field(2, encoding_version));
    page.extend(varint_field(3, body.len() as u64));
    page.extend(varint_field(4, 0));
    page.extend(bytes_field(5, body));
    page.extend(varint_field(6, 1));
    page
}

/// One `IPv4Address`: the address bytes read big-endian into the number, the
/// number written little-endian on the wire, as protobuf fixed32 requires.
///
/// A zero address is an empty message: proto3 omits a scalar equal to its
/// default, so the explicit /0 network is `{addr:{},mask:{}}`.
fn ipv4(address: [u8; 4]) -> Vec<u8> {
    let value = u32::from_be_bytes(address);
    if value == 0 {
        return Vec::new();
    }
    field(1, 5, &value.to_le_bytes())
}

/// One `IPv4Network`: an address and a mask, both required.
fn ipv4_network(address: [u8; 4], mask: [u8; 4]) -> Vec<u8> {
    let mut out = bytes_field(1, &ipv4(address));
    out.extend(bytes_field(2, &ipv4(mask)));
    out
}

/// One service policy with a single rule that states only the source side of
/// the IPv4 family.
fn unpaired_service_export() -> Vec<u8> {
    let mut rule = bytes_field(1, &[]);
    rule.extend(bytes_field(2, b"first"));
    rule.extend(bytes_field(11, &ipv4_network([10, 1, 0, 0], [255, 255, 0, 0])));

    let mut policy = bytes_field(1, &[0x11]);
    policy.extend(bytes_field(2, &[0x22]));
    policy.extend(bytes_field(3, &[0x33]));
    policy.extend(bytes_field(4, &bytes_field(1, &rule)));

    let mut export = bytes_field(1, b"svc0");
    export.extend(bytes_field(2, &policy));
    export
}

/// One `AcceptedReal`, encoded by hand: a real reference, its weight and, when
/// the state is known, the administrative flag.
fn real_state(key: (&[u8], Option<u32>), incarnation: &[u8], weight: u32, enabled: Option<bool>) -> Vec<u8> {
    let (address, port) = key;
    let mut real_key = bytes_field(1, address);
    if let Some(port) = port {
        real_key.extend(varint_field(2, u64::from(port)));
    }
    let mut reference = bytes_field(1, &real_key);
    reference.extend(bytes_field(2, incarnation));

    let mut out = bytes_field(1, &reference);
    out.extend(varint_field(2, u64::from(weight)));
    if let Some(enabled) = enabled {
        out.extend(varint_field(3, u64::from(enabled)));
    }
    out
}

/// The `VirtualService` of the reference export, reused verbatim: the order
/// tests below vary only the diagnostics, so the descriptor stays the accepted
/// one.
const VS_DESCRIPTOR: &str = "8a01037673309201060a04c000020a9a010b0a06706172656e74120101a2011f0a0d0a090a04c000021410903f10640a0e0a090a04c633640710913f10c801";

/// A `VsExport` carrying the reference descriptor and the given real states.
fn vs_export(real_state: &[Vec<u8>]) -> Vec<u8> {
    let mut export = bytes_field(1, &hex(VS_DESCRIPTOR));
    export.extend(varint_field(2, 4096));
    for state in real_state {
        export.extend(bytes_field(3, state));
    }
    export
}

fn hex(text: &str) -> Vec<u8> {
    (0..text.len())
        .step_by(2)
        .map(|index| u8::from_str_radix(&text[index..index + 2], 16).expect("a hex digit"))
        .collect()
}

/// The response of one read: the page sits in field 1, except the service
/// response, which reserves 1..16 and carries it in field 17.
fn response(page_field: u32, page: &[u8]) -> Vec<u8> {
    bytes_field(page_field, page)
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
async fn test_the_reference_vs_export_reads_back_through_the_binary() {
    announce_binary();
    let output = serve_and_run(response(1, &page(VS_EXPORT, 1)), &["vs", "get", "--name", "vs0"]).await;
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
        response(1, &page(MODULE_CONFIG_EXPORT, 1)),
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
        response(17, &page(SERVICE_EXPORT, 1)),
        &["service", "get", "--name", "svc0"],
    )
    .await;
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert_eq!(Some(0), output.status.code(), "{stderr}");
    let stdout = String::from_utf8_lossy(&output.stdout);

    for expected in ["first", "second"] {
        assert!(stdout.contains(expected), "{expected} is missing from {stdout}");
    }
    let first = stdout.find("first").expect("the first rule");
    let second = stdout.find("second").expect("the second rule");
    assert!(first < second, "the rules came out of order: {stdout}");
}

#[tokio::test]
async fn test_an_unknown_chunk_version_is_refused_before_any_output() {
    announce_binary();
    // The body is unchanged; only the version moves. The client must refuse it
    // rather than decode the bytes under the rules of another version.
    let output = serve_and_run(response(1, &page(VS_EXPORT, 2)), &["vs", "get", "--name", "vs0"]).await;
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
        response(1, &page(VS_EXPORT_UNKNOWN_ADMIN, 1)),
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

/// One nonempty side of a family is a contract violation, not an inert family:
/// a source-only restriction must be written as an explicit destination
/// `0.0.0.0/0`. The reader holds the accepted export to the same rule as the
/// writer and refuses it before printing anything.
#[tokio::test]
async fn test_a_rule_stating_one_side_of_a_family_is_refused() {
    announce_binary();
    let output = serve_and_run(
        response(17, &page_bytes(&unpaired_service_export(), 1)),
        &["service", "get", "--name", "svc0"],
    )
    .await;
    assert_ne!(Some(0), output.status.code(), "the unpaired rule was accepted");
    assert!(
        output.stdout.is_empty(),
        "the refused export wrote {} bytes to stdout",
        output.stdout.len()
    );
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(
        stderr.contains("sources4 and destinations4 are either both empty or both stated"),
        "{stderr}"
    );
}
/// One real identity appears once. Two elements of the same identity may carry
/// different weights, and a client that picked one of them would report a
/// snapshot the export does not describe. The refusal comes before any output.
#[tokio::test]
async fn test_two_real_states_of_one_identity_are_refused() {
    announce_binary();

    // The fixture already ends with its real_state elements, so one more field
    // 3 keeps the body in ascending field order and therefore canonical.
    // The repeat sits next to its twin: a duplicate is seen against the
    // element before it, so an identical element placed elsewhere would be
    // reported as unordered first.
    let mut body = hex(VS_EXPORT);
    body.extend(bytes_field(
        3,
        &real_state((&[198, 51, 100, 7], Some(8081)), &[0xB1, 0xB2, 0xB3], 300, Some(false)),
    ));

    let output = serve_and_run(response(1, &page_bytes(&body, 1)), &["vs", "get", "--name", "vs0"]).await;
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
    let output = serve_and_run(response(1, &page_bytes(&body, 1)), &["vs", "get", "--name", "vs0"]).await;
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
        response(1, &page_bytes(&vs_export(&[long.clone(), short.clone()]), 1)),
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

    let accepted = serve_and_run(
        response(1, &page_bytes(&vs_export(&[short, long]), 1)),
        &["vs", "get", "--name", "vs0"],
    )
    .await;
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
            response(1, &page_bytes(&vs_export(&[first.clone(), second.clone()]), 1)),
            &["vs", "get", "--name", "vs0"],
        )
        .await;
        let stderr = String::from_utf8_lossy(&accepted.stderr);
        assert_eq!(Some(0), accepted.status.code(), "{label} was refused: {stderr}");

        let refused = serve_and_run(
            response(1, &page_bytes(&vs_export(&[second.clone(), first.clone()]), 1)),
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
        response(1, &page_bytes(&vs_export(&[present.clone(), absent.clone()]), 1)),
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
        response(1, &page_bytes(&vs_export(&[second, first]), 1)),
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
        response(1, &page_bytes(&vs_export(&[absent, present]), 1)),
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
        response(1, &page_bytes(&vs_export(&[ipv6.clone(), ipv4.clone()]), 1)),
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

    let accepted = serve_and_run(
        response(1, &page_bytes(&vs_export(&[ipv4, ipv6]), 1)),
        &["vs", "get", "--name", "vs0"],
    )
    .await;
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
        response(1, &page_bytes(&vs_export(&[high.clone(), low.clone()]), 1)),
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

    let accepted = serve_and_run(
        response(1, &page_bytes(&vs_export(&[low, high]), 1)),
        &["vs", "get", "--name", "vs0"],
    )
    .await;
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
        response(1, &page_bytes(&vs_export(&[zero.clone(), absent.clone()]), 1)),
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
        response(1, &page_bytes(&vs_export(&[absent, zero]), 1)),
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
        response(1, &page_bytes(&vs_export(&[high.clone(), low.clone()]), 1)),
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

    let accepted = serve_and_run(
        response(1, &page_bytes(&vs_export(&[low, high]), 1)),
        &["vs", "get", "--name", "vs0"],
    )
    .await;
    let stderr = String::from_utf8_lossy(&accepted.stderr);
    assert_eq!(Some(0), accepted.status.code(), "{stderr}");
    let stdout = String::from_utf8_lossy(&accepted.stdout);
    let low_at = stdout.find("# real 198.51.99.1:8080").expect("the lower address");
    let high_at = stdout.find("# real 198.51.100.7:8080").expect("the higher address");
    assert!(low_at < high_at, "the addresses came out in the wrong order: {stdout}");
}
