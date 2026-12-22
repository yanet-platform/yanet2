//! The real binary is the subject: paged reads, their refusals, the runtime a
//! status page reports and the cursor a truncated page hands on.
//!
//! The pages come from stand-in gRPC endpoints, so the checks run through
//! argument parsing, the connection, the identity gate, the renderer and the
//! error report. A control page proves the stand-in works, so a broken endpoint
//! cannot make a refusal look right.
//!
//! The wire tags below mirror `l3bpb/v2/l3b.proto`. An integration test cannot
//! see the binary crate's generated types, so a proto change does not fail
//! here: the tags must be updated by hand with the schema.
//!
//! A refusal writes nothing to stdout under `--format human`, where the error
//! goes to stderr. Under `--format json` the error envelope is written to
//! stdout by design, so those cases assert that the envelope carries no part of
//! the page rather than that stdout is empty.

use core::{
    convert::Infallible,
    future::{Ready, ready},
    pin::Pin,
    task::{Context, Poll},
    time::Duration,
};
use std::{
    fs,
    sync::{Arc, Mutex},
};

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

/// Serves one prepared response body on every path: the tests below drive one
/// surface at a time, and the control page proves which body the binary speaks.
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
        // gRPC frames a message as a compression flag, its length and the
        // bytes.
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

/// Serves an empty message on every path and records the path it was called on.
///
/// An empty message also exercises missing receipts on all mutation paths.
#[derive(Clone)]
struct Recorder(Arc<Mutex<Vec<String>>>);

impl NamedService for Recorder {
    const NAME: &'static str = Page::NAME;
}

impl Service<Request<Body>> for Recorder {
    type Response = Response<GrpcBody>;
    type Error = Infallible;
    type Future = Ready<Result<Self::Response, Self::Error>>;

    fn poll_ready(&mut self, _: &mut Context<'_>) -> Poll<Result<(), Self::Error>> {
        Poll::Ready(Ok(()))
    }

    fn call(&mut self, request: Request<Body>) -> Self::Future {
        self.0
            .lock()
            .expect("the path recorder")
            .push(request.uri().path().to_owned());

        // A zero compression flag, a zero length and no message bytes: the
        // empty message every response type decodes from.
        let framed = Bytes::from_static(&[0u8; 5]);
        let mut trailers = HeaderMap::new();
        trailers.insert("grpc-status", "0".parse().expect("a status value"));
        let mut response = Response::new(GrpcBody {
            data: Some(framed),
            trailers: Some(trailers),
        });
        response.headers_mut().insert(
            header::CONTENT_TYPE,
            "application/grpc".parse().expect("a content type"),
        );
        ready(Ok(response))
    }
}

#[derive(Clone, PartialEq, prost::Message)]
struct ObjectRef {
    #[prost(string, tag = "1")]
    name: String,
    #[prost(bytes = "vec", tag = "2")]
    incarnation: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct SessionKey {
    #[prost(int32, tag = "1")]
    protocol: i32,
    #[prost(bytes = "vec", tag = "2")]
    client: Vec<u8>,
    #[prost(bytes = "vec", tag = "3")]
    vip: Vec<u8>,
    #[prost(uint32, optional, tag = "4")]
    client_port: Option<u32>,
    #[prost(uint32, optional, tag = "5")]
    vip_port: Option<u32>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct RealKey {
    #[prost(bytes = "vec", tag = "1")]
    destination_address: Vec<u8>,
    #[prost(uint32, optional, tag = "2")]
    port: Option<u32>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct RealRef {
    #[prost(message, optional, tag = "1")]
    key: Option<RealKey>,
    #[prost(bytes = "vec", tag = "2")]
    incarnation: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct SessionRecord {
    #[prost(message, optional, tag = "17")]
    key: Option<SessionKey>,
    #[prost(message, optional, tag = "18")]
    real: Option<RealRef>,
    #[prost(uint64, tag = "19")]
    expires_at_ms: u64,
    #[prost(bytes = "vec", tag = "20")]
    layer_id: Vec<u8>,
    #[prost(int32, tag = "21")]
    layer_role: i32,
}

#[derive(Clone, PartialEq, prost::Message)]
struct AcceptedVersion {
    #[prost(bytes = "vec", tag = "1")]
    incarnation: Vec<u8>,
    #[prost(bytes = "vec", tag = "2")]
    token: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct SessionBatch {
    #[prost(message, optional, tag = "1")]
    vs: Option<ObjectRef>,
    #[prost(bytes = "vec", tag = "2")]
    chain_id: Vec<u8>,
    #[prost(bytes = "vec", tag = "3")]
    clock_domain: Vec<u8>,
    #[prost(uint64, optional, tag = "4")]
    now_ms: Option<u64>,
    #[prost(message, repeated, tag = "5")]
    records: Vec<SessionRecord>,
    #[prost(bytes = "vec", tag = "6")]
    front_layer_id: Vec<u8>,
    #[prost(uint32, tag = "8")]
    examined_slots: u32,
    #[prost(message, optional, tag = "9")]
    service: Option<ObjectRef>,
    #[prost(message, optional, tag = "11")]
    accepted: Option<AcceptedVersion>,
    #[prost(message, optional, tag = "12")]
    observations: Option<yanet_cli_l3b::l3bpb_v2::Observations>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct ListScope {
    #[prost(message, optional, tag = "2")]
    service: Option<ObjectRef>,
    #[prost(message, optional, tag = "3")]
    vs: Option<ObjectRef>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct SessionPage {
    #[prost(message, repeated, tag = "1")]
    batches: Vec<SessionBatch>,
    #[prost(message, optional, tag = "2")]
    end: Option<PageEnd>,
    #[prost(message, optional, tag = "3")]
    scope: Option<ListScope>,
    #[prost(uint32, tag = "4")]
    scan_budget: u32,
}

#[derive(Clone, PartialEq, prost::Message)]
struct ListSessionsResponse {
    #[prost(message, optional, tag = "17")]
    page: Option<SessionPage>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct PageEnd {
    #[prost(bool, tag = "1")]
    complete: bool,
    #[prost(bytes = "vec", tag = "2")]
    next_cursor: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct ListVirtualServicesResponse {
    #[prost(message, optional, tag = "1")]
    page: Option<InventoryPage>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct InventoryPage {
    #[prost(message, repeated, tag = "1")]
    members: Vec<InventoryRow>,
    #[prost(message, optional, tag = "2")]
    end: Option<PageEnd>,
    #[prost(message, optional, tag = "3")]
    scope: Option<ListScope>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct InventoryRow {
    #[prost(string, tag = "1")]
    name: String,
    #[prost(bytes = "vec", tag = "2")]
    incarnation: Vec<u8>,
    #[prost(bytes = "vec", tag = "3")]
    accepted_token: Vec<u8>,
    #[prost(message, optional, tag = "5")]
    service: Option<ObjectRef>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct CleanupStatus {
    #[prost(int32, tag = "1")]
    availability: i32,
    #[prost(int32, tag = "2")]
    phase: i32,
    // Optional on the wire: an explicit zero is not an absent value.
    #[prost(uint64, optional, tag = "3")]
    retained_bytes: Option<u64>,
    #[prost(bytes = "vec", tag = "4")]
    provenance: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct VsRuntime {
    #[prost(bytes = "vec", tag = "1")]
    publication: Vec<u8>,
    #[prost(message, optional, tag = "3")]
    cleanup: Option<CleanupStatus>,
    #[prost(uint32, tag = "4")]
    front_slots: u32,
    #[prost(uint32, optional, tag = "5")]
    back_slots: Option<u32>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct RealRuntime {
    #[prost(message, optional, tag = "1")]
    real: Option<RealRef>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct VsStatusPage {
    #[prost(message, optional, tag = "1")]
    vs: Option<ObjectRef>,
    #[prost(bytes = "vec", tag = "2")]
    accepted_token: Vec<u8>,
    #[prost(message, optional, tag = "3")]
    parent: Option<ObjectRef>,
    #[prost(message, optional, tag = "5")]
    vs_state: Option<VsRuntime>,
    #[prost(message, repeated, tag = "6")]
    reals: Vec<RealRuntime>,
    #[prost(message, optional, tag = "8")]
    end: Option<PageEnd>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct GetVirtualServiceStatusResponse {
    #[prost(message, optional, tag = "1")]
    page: Option<VsStatusPage>,
}

/// One record with every identity the response contract requires.
fn record(layer_id: Vec<u8>) -> SessionRecord {
    SessionRecord {
        key: Some(SessionKey {
            protocol: 1,
            client: vec![10, 0, 0, 1],
            vip: vec![192, 0, 2, 10],
            client_port: Some(1000),
            vip_port: Some(80),
        }),
        real: Some(RealRef {
            key: Some(RealKey {
                destination_address: vec![10, 0, 0, 200],
                port: Some(8080),
            }),
            incarnation: vec![9],
        }),
        expires_at_ms: 42,
        layer_id,
        layer_role: 1,
    }
}

/// The page of one request: a service name, and the records to answer with.
fn page(name: &str, records: Vec<SessionRecord>) -> Vec<u8> {
    page_of(name, records, true, Vec::new())
}

/// The same page with its continuation stated explicitly.
fn page_of(name: &str, records: Vec<SessionRecord>, complete: bool, next_cursor: Vec<u8>) -> Vec<u8> {
    use prost::Message as _;

    let vs = Some(ObjectRef { name: name.to_owned(), incarnation: vec![1] });
    ListSessionsResponse {
        page: Some(SessionPage {
            batches: vec![SessionBatch {
                vs: vs.clone(),
                chain_id: vec![2],
                clock_domain: vec![3],
                now_ms: Some(1),
                front_layer_id: vec![1],
                examined_slots: records.len() as u32,
                service: Some(ObjectRef { name: "parent".into(), incarnation: vec![4] }),
                accepted: Some(AcceptedVersion { incarnation: vec![1], token: vec![5] }),
                observations: Some(yanet_cli_l3b::l3bpb_v2::Observations {
                    generation: vec![6],
                    observed_at_ms: Some(0),
                    ..Default::default()
                }),
                records,
            }],
            end: Some(PageEnd { complete, next_cursor }),
            scope: Some(ListScope { vs, service: None }),
            scan_budget: 64,
        }),
    }
    .encode_to_vec()
}

#[tokio::test]
async fn test_prepare_create_distinguishes_grant_and_resolution() {
    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();
    let planned = "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=";
    let prepare = vec!["prepare-create", "service", "dns"];
    let mut resolve = prepare.clone();
    resolve.extend(["--resolve-incarnation", planned]);
    // O01 tags 1..3 issue a grant; tags 4..5 resolve that attempt.
    let old = vec![10, 1, 2, 16, 1];
    let grant = [old.as_slice(), &[26, 32], &[1; 32]].concat();
    let closed = [&[34, 32][..], &[1; 32]].concat();
    let present = [closed.as_slice(), &[42, 32], &[2; 32]].concat();
    for (response, args, expected) in [
        (old, &prepare, None),
        (grant.clone(), &prepare, Some(planned)),
        (grant, &resolve, None),
        (closed, &resolve, Some("current_incarnation=absent")),
        (present, &resolve, Some("current_incarnation=AgIC")),
    ] {
        let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
        let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
        let server = Server::builder()
            .add_service(Page(Arc::new(response)))
            .serve_with_incoming(incoming);
        let output = tokio::select! {
            result = server => panic!("server stopped: {result:?}"),
            result = run_v2(&config, &endpoint, args, "human") => result,
        };
        assert_eq!(output.status.success(), expected.is_some(), "{output:?}");
        if let Some(value) = expected {
            assert!(String::from_utf8_lossy(&output.stdout).contains(value), "{output:?}");
            assert!(output.stderr.is_empty(), "{output:?}");
        } else {
            assert!(output.stdout.is_empty());
        }
    }
}

/// Runs the binary against a single successful RPC with a scripted body.
async fn json_reply(response: Vec<u8>, args: &[&str], success: bool) -> serde_json::Value {
    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();
    let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
    let server = Server::builder()
        .add_service(Page(Arc::new(response)))
        .serve_with_incoming(incoming);
    let output = tokio::select! {
        result = server => panic!("server stopped: {result:?}"),
        result = run_v2(&config, &endpoint, args, "json") => result,
    };
    assert_eq!(success, output.status.success(), "{output:?}");
    if success {
        serde_json::from_slice(&output.stdout).unwrap()
    } else {
        assert!(output.stdout.is_empty());
        serde_json::from_slice(&output.stderr).unwrap()
    }
}

#[tokio::test]
async fn test_json_status_suppresses_unobserved_fields() {
    use prost::Message as _;
    use yanet_cli_l3b::l3bpb_v2 as pb;

    let args = ["vs", "status", "vs0", "--incarnation", "BA=="];
    let mut reply = pb::GetVirtualServiceStatusResponse::decode(live_status_page().as_slice()).unwrap();
    let data = json_reply(reply.encode_to_vec(), &args, true).await;
    assert!(data["reals"][0]["admin_enabled"].is_null());
    assert!(data["reals"][0]["configured_weight"].is_null());
    let row = &mut reply.page.as_mut().unwrap().reals[0];
    row.admin_enabled = Some(false);
    row.configured_weight = Some(0);
    let data = json_reply(reply.encode_to_vec(), &args, true).await;
    assert_eq!(false, data["reals"][0]["admin_enabled"]);
    assert_eq!(0, data["reals"][0]["configured_weight"]);
    for response in [phase_status_page(1), token_status_page(1)] {
        let data = json_reply(response, &args, true).await;
        let state = data["vs_state"].as_object().unwrap();
        assert_eq!(1, state.len());
        assert_eq!(1, state["cleanup"]["availability"]);
        assert_eq!(1, state["cleanup"]["phase"]);
        if data["accepted_token"] == "BQ==" {
            assert!(state["cleanup"]["retained_bytes"].is_null());
        } else {
            assert_eq!(0, state["cleanup"]["retained_bytes"]);
            assert_eq!("Bw==", state["cleanup"]["provenance"]);
        }
    }
    for availability in [2, 3] {
        let data = json_reply(unavailable_cleanup_status_page(availability), &args, true).await;
        assert_eq!(
            serde_json::json!({"availability": availability}),
            data["vs_state"]["cleanup"]
        );
        assert_eq!(3, data["vs_state"]["front_slots"]);
    }
}

#[tokio::test]
async fn test_automatic_create_keeps_resolution_id_on_invalid_reply() {
    // The same reply grants the permit but cannot be decoded as a creation receipt.
    let grant = [&[10, 1, 2, 16, 1, 26, 32][..], &[1; 32]].concat();
    let failure = json_reply(grant, &["service", "create", "dns"], false).await;
    assert_eq!(
        failure["error"]["planned_incarnation"],
        "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE="
    );
    assert!(
        failure["error"]["message"]
            .as_str()
            .unwrap()
            .contains("--resolve-incarnation AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE="),
        "{failure}"
    );
}

#[tokio::test]
async fn test_malformed_receipt_is_data_loss() {
    let args = ["service", "create", "dns", "--permit", "AQ=="];
    for response in [vec![], vec![138, 1, 3, 10, 1, 1]] {
        let data = json_reply(response, &args, false).await;
        assert_eq!(false, data["ok"]);
        assert_eq!("DataLoss", data["error"]["code"]);
        assert!(data["error"]["message"].as_str().unwrap().contains("may have applied"));
    }
}

#[tokio::test]
async fn test_lab_reads_return_structured_identities() {
    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();
    let planned = "AQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQEBAQE=";
    let grant = [&[10, 1, 2, 16, 1, 26, 32][..], &[1; 32]].concat();
    let closed = [&[34, 32][..], &[1; 32]].concat();
    let present = [closed.as_slice(), &[42, 32], &[2; 32]].concat();
    let resolved = json_reply(
        present,
        &["prepare-create", "service", "dns", "--resolve-incarnation", planned],
        true,
    )
    .await;
    assert_eq!(planned, resolved["resolved_incarnation"]);
    assert_eq!(
        "AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI=",
        resolved["current_incarnation"]
    );
    // A complete publication for dns, with a token, target and adoption.
    let publication = vec![
        10, 22, 10, 8, 10, 3, 100, 110, 115, 18, 1, 1, 18, 1, 2, 26, 1, 3, 40, 1, 66, 2, 8, 1,
    ];
    for (response, args) in [
        (grant, vec!["prepare-create", "service", "dns"]),
        (
            closed,
            vec!["prepare-create", "service", "dns", "--resolve-incarnation", planned],
        ),
        (publication, vec!["module-config", "status", "dns"]),
    ] {
        let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
        let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
        let server = Server::builder()
            .add_service(Page(Arc::new(response)))
            .serve_with_incoming(incoming);
        let run = async {
            let output = run_v2(&config, &endpoint, &args, "json").await;
            assert!(output.status.success(), "{output:?}");
            let data: serde_json::Value = serde_json::from_slice(&output.stdout).unwrap();
            if args[0] == "module-config" {
                assert_eq!("Aw==", data["target_publication"]);
                assert_eq!(1, data["adoption"]);
                let human = run_v2(&config, &endpoint, &args, "human").await;
                assert!(human.status.success() && human.stderr.is_empty(), "{human:?}");
                let summary = String::from_utf8_lossy(&human.stdout);
                assert!(summary.contains("adopted") && !summary.contains("Aw=="), "{summary}");
                let detail = run_v2(&config, &endpoint, &["-v", "module-config", "status", "dns"], "human").await;
                assert!(detail.status.success(), "{detail:?}");
                assert!(String::from_utf8_lossy(&detail.stdout).contains("target_publication=Aw=="));
            } else if args.contains(&"--resolve-incarnation") {
                assert_eq!(planned, data["resolved_incarnation"]);
                assert_eq!(Some(&serde_json::Value::Null), data.get("current_incarnation"));
            } else {
                assert_eq!("Ag==", data["permit"]);
                assert_eq!(planned, data["planned_incarnation"]);
            }
        };
        tokio::select! {
            result = server => panic!("server stopped: {result:?}"),
            () = run => {}
        }
    }
}

#[tokio::test]
async fn test_session_evidence_before_output() {
    use prost::Message as _;

    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();
    let original = page_of("vs0", vec![record(vec![1])], false, vec![7]);
    let cases = [
        (Some(0), 1, 1, vec![7], ""),
        (None, 1, 1, vec![7], "missing session observation time"),
        (Some(1), 0, 1, vec![7], "invalid session scan counts"),
        (Some(1), 1, 2, vec![7], "invalid session scan counts"),
        (Some(1), 1, 0, vec![7], "invalid session scan counts"),
        (Some(1), 1, 1, vec![8], "repeated session cursor"),
        (Some(1), 1, 1, vec![7; 1025], "continuation exceeds"),
    ]
    .into_iter()
    .map(|(now, budget, examined, cursor, error)| {
        let mut response = ListSessionsResponse::decode(original.as_slice()).unwrap();
        let page = response.page.as_mut().unwrap();
        page.batches[0].now_ms = now;
        page.batches[0].examined_slots = examined;
        page.scan_budget = budget;
        page.end.as_mut().unwrap().next_cursor = cursor;
        (response, error)
    });
    let mut empty = ListSessionsResponse::decode(page_of("vs0", vec![], false, vec![7]).as_slice()).unwrap();
    empty.page.as_mut().unwrap().batches[0].observations = None;
    for (response, error) in cases.chain([(empty, "missing session observations")]) {
        let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
        let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
        let server = Server::builder()
            .add_service(Page(Arc::new(response.encode_to_vec())))
            .serve_with_incoming(incoming);
        let output = tokio::select! {
            result = server => panic!("the stand-in stopped: {result:?}"),
            result = run(&["list-sessions"], &config, &endpoint, "json", &["--cursor=CA=="]) => result,
        };
        let stderr = String::from_utf8_lossy(&output.stderr);
        if error.is_empty() {
            assert!(output.status.success(), "{stderr}");
            assert!(String::from_utf8_lossy(&output.stdout).contains("\"now_ms\":0"));
        } else {
            assert!(!output.status.success(), "{error}");
            assert!(output.stdout.is_empty(), "{error}");
            assert!(stderr.contains(error), "{stderr}");
            assert!(!stderr.contains("--cursor="), "{stderr}");
        }
    }
}

#[tokio::test]
async fn test_refused_session_page_writes_nothing_to_stdout() {
    let good_incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let bad_incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let good_endpoint = format!("grpc://{}", good_incoming.local_addr().unwrap());
    let bad_endpoint = format!("grpc://{}", bad_incoming.local_addr().unwrap());

    // The control page carries one usable record; the other page carries a
    // usable first record and a second one with no layer identity.
    let good = Server::builder()
        .add_service(Page(Arc::new(page("vs0", vec![record(vec![1])]))))
        .serve_with_incoming(good_incoming);
    let bad = Server::builder()
        .add_service(Page(Arc::new(page("vs0", vec![record(vec![1]), record(Vec::new())]))))
        .serve_with_incoming(bad_incoming);

    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();

    let run = async {
        // The control: an accepted page renders and exits cleanly, so the
        // stand-in really answers and the refusal below is the gate's doing.
        let control = run_cli(&config, &good_endpoint).await;
        assert_eq!(
            Some(0),
            control.status.code(),
            "{}",
            String::from_utf8_lossy(&control.stderr)
        );
        assert!(
            !control.stdout.is_empty(),
            "the control page printed nothing, so the stand-in is not answering"
        );

        let sessions = String::from_utf8_lossy(&control.stdout);
        assert!(
            sessions.contains("10.0.0.1:1000") && sessions.contains("10.0.0.200:8080"),
            "{sessions}"
        );
        assert!(sessions.split_whitespace().any(|field| field == "41"), "{sessions}");

        let refused = run_cli(&config, &bad_endpoint).await;
        assert_ne!(Some(0), refused.status.code(), "the page was accepted");
        assert!(
            refused.stdout.is_empty(),
            "the refused page wrote {} bytes to stdout: {:?}",
            refused.stdout.len(),
            String::from_utf8_lossy(&refused.stdout)
        );
        let stderr = String::from_utf8_lossy(&refused.stderr);
        assert!(stderr.contains("record 2"), "{stderr}");
        assert!(stderr.contains("layer identity"), "{stderr}");
    };

    tokio::select! {
        result = good => panic!("the control endpoint stopped: {result:?}"),
        result = bad => panic!("the refused endpoint stopped: {result:?}"),
        () = run => {}
    }
}

/// The page of a deleted incarnation: no accepted configuration left, so no
/// token, with the retained work the page itself reports.
fn status_page() -> Vec<u8> {
    status_page_of(true, Vec::new())
}

/// The same status page with its continuation stated explicitly.
fn status_page_of(complete: bool, next_cursor: Vec<u8>) -> Vec<u8> {
    use prost::Message as _;

    GetVirtualServiceStatusResponse {
        page: Some(VsStatusPage {
            vs: Some(ObjectRef {
                name: "vs0".to_owned(),
                incarnation: vec![4],
            }),
            accepted_token: Vec::new(),
            parent: Some(ObjectRef {
                name: "parent".to_owned(),
                incarnation: vec![5],
            }),
            vs_state: Some(VsRuntime {
                publication: Vec::new(),
                // AVAILABLE and EXPIRY: observed retained work.
                cleanup: Some(CleanupStatus {
                    availability: 1,
                    phase: 1,
                    ..Default::default()
                }),
                front_slots: 0,
                back_slots: None,
            }),
            reals: Vec::new(),
            end: Some(PageEnd { complete, next_cursor }),
        }),
    }
    .encode_to_vec()
}

/// A status page of a live incarnation: a token, and a runtime the page really
/// reports. Its cleanup group is observable but states no phase, so the page is
/// not a retained-work page and its slot counts are observations.
fn live_status_page() -> Vec<u8> {
    use prost::Message as _;

    GetVirtualServiceStatusResponse {
        page: Some(VsStatusPage {
            vs: Some(ObjectRef {
                name: "vs0".to_owned(),
                incarnation: vec![4],
            }),
            accepted_token: vec![5],
            parent: Some(ObjectRef {
                name: "parent".to_owned(),
                incarnation: vec![5],
            }),
            vs_state: Some(VsRuntime {
                publication: Vec::new(),
                cleanup: Some(CleanupStatus {
                    availability: 1,
                    phase: 0,
                    ..Default::default()
                }),
                front_slots: 5,
                back_slots: Some(0),
            }),
            reals: vec![RealRuntime {
                real: Some(RealRef {
                    key: Some(RealKey {
                        destination_address: vec![192, 0, 2, 1],
                        port: None,
                    }),
                    incarnation: vec![255, 254],
                }),
            }],
            end: Some(PageEnd {
                complete: true,
                next_cursor: Vec::new(),
            }),
        }),
    }
    .encode_to_vec()
}

/// Verifies that a failed serving check names only observed blockers.
#[tokio::test]
async fn test_status_explains_failed_readiness() {
    use prost::Message as _;
    use yanet_cli_l3b::l3bpb_v2 as pb;

    let mut reply = pb::GetVirtualServiceStatusResponse::decode(live_status_page().as_slice()).unwrap();
    let page = reply.page.as_mut().unwrap();
    page.vs_state.as_mut().unwrap().readiness = [
        (pb::ReadinessScope::Serving, pb::Availability::Available),
        (pb::ReadinessScope::Selection, pb::Availability::Available),
        (pb::ReadinessScope::Session, pb::Availability::Unavailable),
        (pb::ReadinessScope::Publication, pb::Availability::Unavailable),
    ]
    .into_iter()
    .map(|(scope, availability)| pb::ReadinessGroup {
        scope: scope.into(),
        availability: availability.into(),
        ready: Some(false),
        ..Default::default()
    })
    .collect();
    page.groups.push(pb::CounterGroup {
        semantic_id: b"vs".to_vec(),
        availability: pb::Availability::Available.into(),
        values: vec![pb::CounterValue {
            metric: "forwarded".into(),
            packets: Some(12345),
            bytes: None,
        }],
        ..Default::default()
    });
    let (report, code) = status_report(reply.encode_to_vec(), &[]).await;
    assert_eq!(code, Some(0), "{report}");
    assert!(report.contains("not ready") && report.contains("selection"), "{report}");
    assert!(!report.contains("session") && !report.contains("BQ=="), "{report}");
    assert!(
        report.contains("Publication") && report.contains("unavailable"),
        "{report}"
    );
    assert!(!report.contains("selection, publication"), "{report}");
    assert!(report.contains("12,345"), "{report}");
}

#[tokio::test]
async fn test_a_live_status_page_keeps_its_runtime_observations() {
    let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
    let server = Server::builder()
        .add_service(Page(Arc::new(live_status_page())))
        .serve_with_incoming(incoming);

    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();

    let run = async {
        let human = run_v2(&config, &endpoint, &["vs", "status", "vs0"], "human").await;
        assert!(human.status.success(), "{human:?}");
        let summary = String::from_utf8_lossy(&human.stdout);
        assert!(summary.contains("readiness unknown"), "{summary}");
        assert!(!summary.contains("BQ==") && !summary.contains("//4="), "{summary}");
        let reals = run_v2(&config, &endpoint, &["real", "list", "vs0"], "human").await;
        assert!(reals.status.success(), "{reals:?}");
        let table = String::from_utf8_lossy(&reals.stdout);
        assert!(table.contains("192.0.2.1") && !table.contains("//4="), "{table}");

        // The pin is what would blank a retained-work page; this one states no
        // phase, so the slot counts it carries stay observations.
        let output = run(&["status"], &config, &endpoint, "json", &["--incarnation", "BA=="]).await;
        let stdout = String::from_utf8_lossy(&output.stdout);
        let stderr = String::from_utf8_lossy(&output.stderr);
        assert_eq!(Some(0), output.status.code(), "{stderr}");
        let page: serde_json::Value = serde_json::from_str(&stdout).unwrap();
        assert_eq!(5, page["vs_state"]["front_slots"]);
        assert_eq!(0, page["vs_state"]["back_slots"]);
        assert_eq!("BQ==", page["accepted_token"]);
        assert_eq!("BA==", page["vs"]["incarnation"]);
        assert_eq!("//4=", page["reals"][0]["real"]["incarnation"]);
        assert_eq!("wAACAQ==", page["reals"][0]["real"]["key"]["destination_address"]);
    };

    tokio::select! {
        result = server => panic!("the stand-in stopped: {result:?}"),
        () = run => {}
    }
}

/// A page whose reported contexts all differ: the VS incarnation and the parent
/// incarnation. Any substitution between them changes the line.
fn distinct_contexts_status_page() -> Vec<u8> {
    use prost::Message as _;

    GetVirtualServiceStatusResponse {
        page: Some(VsStatusPage {
            vs: Some(ObjectRef {
                name: "vs0".to_owned(),
                incarnation: vec![1],
            }),
            accepted_token: vec![5],
            parent: Some(ObjectRef {
                name: "parent".to_owned(),
                incarnation: vec![4],
            }),
            vs_state: Some(VsRuntime {
                front_slots: 5,
                back_slots: Some(0),
                ..Default::default()
            }),
            reals: Vec::new(),
            end: Some(PageEnd {
                complete: true,
                next_cursor: Vec::new(),
            }),
        }),
    }
    .encode_to_vec()
}

/// A retained page that states the work it retains. `retained_bytes` is an
/// explicit zero here: the wire distinguishes it from an absent value.
fn phase_status_page(phase: u32) -> Vec<u8> {
    use prost::Message as _;

    GetVirtualServiceStatusResponse {
        page: Some(VsStatusPage {
            vs: Some(ObjectRef {
                name: "vs0".to_owned(),
                incarnation: vec![4],
            }),
            accepted_token: Vec::new(),
            parent: Some(ObjectRef {
                name: "parent".to_owned(),
                incarnation: vec![5],
            }),
            vs_state: Some(VsRuntime {
                publication: Vec::new(),
                cleanup: Some(CleanupStatus {
                    availability: 1,
                    phase: phase as i32,
                    retained_bytes: Some(0),
                    provenance: vec![7],
                }),
                front_slots: 5,
                back_slots: Some(0),
            }),
            reals: Vec::new(),
            end: Some(PageEnd {
                complete: true,
                next_cursor: Vec::new(),
            }),
        }),
    }
    .encode_to_vec()
}

/// A page whose cleanup source cannot be observed, with the wire defaults the
/// producer happened to fill: none of them is an observation.
fn unavailable_cleanup_status_page(availability: i32) -> Vec<u8> {
    use prost::Message as _;

    GetVirtualServiceStatusResponse {
        page: Some(VsStatusPage {
            vs: Some(ObjectRef {
                name: "vs0".to_owned(),
                incarnation: vec![4],
            }),
            accepted_token: vec![5],
            parent: Some(ObjectRef {
                name: "parent".to_owned(),
                incarnation: vec![5],
            }),
            vs_state: Some(VsRuntime {
                publication: Vec::new(),
                cleanup: Some(CleanupStatus {
                    availability,
                    phase: 1,
                    retained_bytes: Some(4096),
                    provenance: vec![7],
                }),
                front_slots: 3,
                back_slots: Some(0),
            }),
            reals: Vec::new(),
            end: Some(PageEnd {
                complete: true,
                next_cursor: Vec::new(),
            }),
        }),
    }
    .encode_to_vec()
}

#[tokio::test]
async fn test_a_retained_page_reports_its_retained_bytes_through_the_binary() {
    let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
    let server = Server::builder()
        .add_service(Page(Arc::new(phase_status_page(1))))
        .serve_with_incoming(incoming);

    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();

    let run = async {
        let output = run_cli_args(&config, &endpoint, &["--incarnation", "BA=="]).await;
        let report = String::from_utf8_lossy(&output.stdout);
        assert_eq!(Some(0), output.status.code(), "{report}");
        // An explicit zero is a report, not an absence.
        assert!(
            report.contains("cleanup=available cleanup_phase=expiry retained_bytes=0 provenance=Bw=="),
            "{report}"
        );
        assert!(!report.contains("retained_bytes=-"), "{report}");
        // The runtime is still blanked: the page reports retained work.
        assert!(report.contains("front_slots=-"), "{report}");
        // The retained page still names the deleted incarnation and its
        // historical parent. The page carries no token.
        assert!(
            report.contains("vs_incarnation=BA== parent=parent parent_incarnation=BQ== "),
            "{report}"
        );
        assert!(report.contains("accepted_token= "), "{report}");
        // The assembled line carries the object context and keeps its order,
        // so dropping a field or reordering them is visible here.
        let line = report
            .lines()
            .find(|line| line.contains("accepted_token="))
            .unwrap_or_else(|| panic!("no status line: {report}"));
        let mut at = 0;
        for part in [
            "accepted_token=",
            "vs_incarnation=",
            "parent=parent ",
            "parent_incarnation=",
            "reals=0 ",
            "front_slots=-",
            "cleanup=",
            "provenance=",
            "complete=",
        ] {
            // Search from the previous match, so a marker repeated earlier in
            // the line cannot satisfy a later position.
            let index = line[at..]
                .find(part)
                .unwrap_or_else(|| panic!("{part} is missing after position {at} in {line}"));
            at += index + part.len();
        }
    };

    tokio::select! {
        result = server => panic!("the stand-in stopped: {result:?}"),
        () = run => {}
    }
}

#[tokio::test]
async fn test_an_unobservable_cleanup_group_is_not_reported_through_the_binary() {
    let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
    let server = Server::builder()
        .add_service(Page(Arc::new(unavailable_cleanup_status_page(2))))
        .serve_with_incoming(incoming);

    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();

    let run = async {
        let output = run_cli_args(&config, &endpoint, &[]).await;
        let report = String::from_utf8_lossy(&output.stdout);
        assert_eq!(Some(0), output.status.code(), "{report}");
        // The availability is kept, the values are not fabricated from the
        // wire defaults.
        assert!(
            report.contains("cleanup=unavailable cleanup_phase=- retained_bytes=- provenance=-"),
            "{report}"
        );
        assert!(!report.contains("retained_bytes=4096"), "{report}");
        assert!(!report.contains("provenance=Bw=="), "{report}");
        // The runtime is a live observation here, so it is reported.
        assert!(report.contains("front_slots=3"), "{report}");
    };

    tokio::select! {
        result = server => panic!("the stand-in stopped: {result:?}"),
        () = run => {}
    }
}

/// A page that carries a token *and* reports pending cleanup: the CLI accepts
/// it, and its runtime is still blanked, because the page reports retained
/// work.
fn token_status_page(phase: u32) -> Vec<u8> {
    use prost::Message as _;

    GetVirtualServiceStatusResponse {
        page: Some(VsStatusPage {
            vs: Some(ObjectRef {
                name: "vs0".to_owned(),
                incarnation: vec![4],
            }),
            accepted_token: vec![5],
            parent: Some(ObjectRef {
                name: "parent".to_owned(),
                incarnation: vec![5],
            }),
            vs_state: Some(VsRuntime {
                publication: Vec::new(),
                cleanup: Some(CleanupStatus {
                    availability: 1,
                    phase: phase as i32,
                    ..Default::default()
                }),
                front_slots: 5,
                back_slots: Some(0),
            }),
            reals: Vec::new(),
            end: Some(PageEnd {
                complete: true,
                next_cursor: Vec::new(),
            }),
        }),
    }
    .encode_to_vec()
}

#[tokio::test]
async fn test_a_token_page_with_pending_cleanup_still_blanks_its_runtime() {
    let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
    let server = Server::builder()
        .add_service(Page(Arc::new(token_status_page(1))))
        .serve_with_incoming(incoming);

    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();

    let run = async {
        let output = run_cli_args(&config, &endpoint, &["--incarnation", "BA=="]).await;
        let report = String::from_utf8_lossy(&output.stdout);
        assert_eq!(Some(0), output.status.code(), "{report}");
        // The token is printed, so the page is a live-looking one; the slot
        // counts it claims are not observations of a live runtime.
        assert!(report.contains("accepted_token=BQ=="), "{report}");
        assert!(report.contains("front_slots=-"), "{report}");
        assert!(report.contains("back_slots=-"), "{report}");
        assert!(!report.contains("front_slots=5"), "{report}");
    };

    tokio::select! {
        result = server => panic!("the stand-in stopped: {result:?}"),
        () = run => {}
    }
}

#[tokio::test]
async fn test_a_filtered_inventory_keeps_its_filter_in_the_hint() {
    use prost::Message as _;

    // The hint is the only place a script learns how to continue, so a dropped
    // filter would silently continue a different inventory.
    let service = Some(ObjectRef { name: "parent".to_owned(), incarnation: vec![5] });
    let mut page = ListVirtualServicesResponse {
        page: Some(InventoryPage {
            members: vec![InventoryRow {
                name: "vs0".to_owned(),
                incarnation: vec![4],
                accepted_token: vec![1],
                service: service.clone(),
            }],
            end: Some(PageEnd { complete: false, next_cursor: vec![9] }),
            scope: Some(ListScope { service, vs: None }),
        }),
    };
    let valid = page.encode_to_vec();
    page.page.as_mut().unwrap().members[0].service.as_mut().unwrap().incarnation = vec![6];
    let wrong = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let wrong_endpoint = format!("grpc://{}", wrong.local_addr().unwrap());
    let wrong_server = Server::builder()
        .add_service(Page(Arc::new(page.encode_to_vec())))
        .serve_with_incoming(wrong);

    let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
    let server = Server::builder()
        .add_service(Page(Arc::new(valid)))
        .serve_with_incoming(incoming);

    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();

    let run = async {
        let output = run_list(
            &config,
            &endpoint,
            &["--parent", "parent", "--parent-incarnation", "BQ=="],
        )
        .await;
        let stderr = String::from_utf8_lossy(&output.stderr);
        assert_eq!(Some(0), output.status.code(), "{stderr}");
        let stdout = String::from_utf8_lossy(&output.stdout);
        assert!(stdout.contains("vs0"), "{stdout}");
        assert!(stderr.contains("--cursor=CQ=="), "{stderr}");
        assert!(stderr.contains("--parent=parent --parent-incarnation=BQ=="), "{stderr}");

        for unready in [false, true] {
            let mut args = vec!["--parent", "parent", "--parent-incarnation", "BQ=="];
            if unready {
                args.push("--unready");
            }
            let refused = run_list(&config, &wrong_endpoint, &args).await;
            assert!(!refused.status.success());
            assert!(refused.stdout.is_empty());
            assert!(String::from_utf8_lossy(&refused.stderr).contains("wrong inventory parent"));

            args.push("--cursor=CQ==");
            let repeated = run_list(&config, &endpoint, &args).await;
            assert!(!repeated.status.success());
            assert!(repeated.stdout.is_empty());
            assert!(String::from_utf8_lossy(&repeated.stderr).contains("repeated inventory cursor"));
        }
    };

    tokio::select! {
        result = wrong_server => panic!("the wrong-parent stand-in stopped: {result:?}"),
        result = server => panic!("the stand-in stopped: {result:?}"),
        () = run => {}
    }
}

#[tokio::test]
async fn test_a_refused_page_carries_no_page_data_in_json() {
    // The refusal claims to happen before any page data is written, and under
    // `--format json` the failure envelope goes to stdout, so the claim is
    // about the envelope's content rather than about an empty stdout.
    let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
    let server = Server::builder()
        .add_service(Page(Arc::new(status_page())))
        .serve_with_incoming(incoming);

    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();

    let run = async {
        // Unpinned: this page carries no token, so it is refused.
        let output = run(&["status"], &config, &endpoint, "json", &[]).await;
        assert!(output.stdout.is_empty());
        let stderr = String::from_utf8_lossy(&output.stderr);
        assert!(!output.status.success(), "{stderr}");
        assert!(stderr.contains("\"ok\":false"), "{stderr}");
        // The envelope must not carry the page's keys. The names alone would
        // also match error prose, so the keys are matched with their quotes.
        for page_field in [
            "\"accepted_token\":",
            "\"parent\":",
            "\"front_slots\":",
            "\"back_slots\":",
            "\"readiness\":",
        ] {
            assert!(!stderr.contains(page_field), "{page_field} leaked: {stderr}");
        }
        // The page's own values would identify it just as well as its keys.
        for page_value in ["BA==", "BQ=="] {
            assert!(!stderr.contains(page_value), "{page_value} leaked: {stderr}");
        }
    };

    tokio::select! {
        result = server => panic!("the stand-in stopped: {result:?}"),
        () = run => {}
    }
}

#[tokio::test]
async fn test_deleted_incarnation_status_renders_through_the_binary() {
    let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
    let server = Server::builder()
        .add_service(Page(Arc::new(status_page())))
        .serve_with_incoming(incoming);

    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();

    let run = async {
        // The pin is what makes this page a deleted-incarnation page: it is
        // forwarded to the renderer, which accepts the absent token only for
        // the incarnation it names.
        let pinned = run_cli_args(&config, &endpoint, &["--incarnation", "BA=="]).await;
        assert_eq!(
            Some(0),
            pinned.status.code(),
            "{}",
            String::from_utf8_lossy(&pinned.stderr)
        );
        let report = String::from_utf8_lossy(&pinned.stdout);
        for expected in ["complete=true", "readiness=-", "front_slots=-", "cleanup_phase=expiry"] {
            assert!(report.contains(expected), "{expected} is missing from {report}");
        }

        // The control: the same page without the pin is not a deleted
        // incarnation's page, so the absent token is refused.
        let unpinned = run_cli_args(&config, &endpoint, &[]).await;
        assert_ne!(Some(0), unpinned.status.code(), "the page was accepted without a pin");
        assert!(
            unpinned.stdout.is_empty(),
            "the refused page wrote {} bytes to stdout",
            unpinned.stdout.len()
        );
        let stderr = String::from_utf8_lossy(&unpinned.stderr);
        assert!(stderr.contains("empty accepted token"), "{stderr}");
    };

    tokio::select! {
        result = server => panic!("the stand-in stopped: {result:?}"),
        () = run => {}
    }
}

#[tokio::test]
async fn test_empty_verbose_session_page_reports_clock_and_cursor() {
    let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
    let server = Server::builder()
        .add_service(Page(Arc::new(page_of("vs0", vec![], false, vec![7]))))
        .serve_with_incoming(incoming);
    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();
    let output = tokio::select! {
        result = server => panic!("server stopped: {result:?}"),
        result = run(&["list-sessions", "-v"], &config, &endpoint, "human", &[]) => result,
    };
    assert!(output.status.success() && output.stdout.is_empty(), "{output:?}");
    let stderr = String::from_utf8_lossy(&output.stderr);
    assert!(
        stderr.contains("now_ms=1 clock_domain=Aw==") && stderr.contains("--cursor="),
        "{stderr}"
    );
}

/// A truncated page must still hand its cursor to a JSON consumer: the rows go
/// to stdout, and the instruction is the only channel that carries the cursor.
#[tokio::test]
async fn test_a_truncated_json_page_keeps_its_cursor() {
    let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
    let truncated = Server::builder()
        .add_service(Page(Arc::new(page_of("vs0", vec![record(vec![1])], false, vec![7, 7]))))
        .serve_with_incoming(incoming);

    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();

    let run = async {
        let output = run(&["list-sessions"], &config, &endpoint, "json", &[]).await;
        let stderr = String::from_utf8_lossy(&output.stderr);
        assert_eq!(Some(0), output.status.code(), "{stderr}");

        let stdout = String::from_utf8_lossy(&output.stdout);
        assert!(stdout.contains("\"client\""), "no rows on stdout: {stdout}");
        assert!(stderr.contains("--cursor="), "the JSON mode lost the cursor: {stderr}");
        assert!(stderr.contains("-- vs0"), "{stderr}");
    };

    tokio::select! {
        result = truncated => panic!("the stand-in stopped: {result:?}"),
        () = run => {}
    }
}

/// The status surface carries its cursor on stderr as well: a truncated page
/// must be pageable in the machine-readable mode.
#[tokio::test]
async fn test_a_truncated_status_page_keeps_its_cursor() {
    let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
    let truncated = Server::builder()
        .add_service(Page(Arc::new(status_page_of(false, vec![7, 7]))))
        .serve_with_incoming(incoming);

    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();

    let run = async {
        let output = run(&["status"], &config, &endpoint, "json", &["--incarnation", "BA=="]).await;
        let stderr = String::from_utf8_lossy(&output.stderr);
        assert_eq!(Some(0), output.status.code(), "{stderr}");

        let stdout = String::from_utf8_lossy(&output.stdout);
        let page: serde_json::Value = serde_json::from_str(&stdout).unwrap();
        assert_eq!(false, page["end"]["complete"]);
        assert_eq!("Bwc=", page["end"]["next_cursor"]);
        assert!(stderr.contains("--cursor="), "the JSON mode lost the cursor: {stderr}");
        // The pin of the page travels with the hint, so the rerun addresses the
        // same deleted incarnation rather than the current one.
        assert!(stderr.contains("--incarnation="), "{stderr}");
        assert!(stderr.contains("-- vs0"), "{stderr}");
    };

    tokio::select! {
        result = truncated => panic!("the stand-in stopped: {result:?}"),
        () = run => {}
    }
}

async fn run_cli(config: &std::path::Path, endpoint: &str) -> std::process::Output {
    run(&["list-sessions"], config, endpoint, "human", &[]).await
}

/// Runs `v2 vs status` against one prepared page and returns its stdout and
/// exit code, so a case that varies only the page stays short.
async fn status_report(page: Vec<u8>, extra: &[&str]) -> (String, Option<i32>) {
    let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
    let server = Server::builder()
        .add_service(Page(Arc::new(page)))
        .serve_with_incoming(incoming);

    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();

    let run = async { run(&["status"], &config, &endpoint, "human", extra).await };
    tokio::select! {
        result = server => panic!("the stand-in stopped: {result:?}"),
        output = run => {
            let report = String::from_utf8_lossy(&output.stdout).into_owned();
            (report, output.status.code())
        }
    }
}

#[tokio::test]
async fn test_the_contexts_are_reported_separately_through_the_binary() {
    // O16 requires the page to distinguish the VS incarnation and the parent
    // incarnation. The two byte values differ here, so printing one in the
    // other's field fails.
    let (report, code) = status_report(distinct_contexts_status_page(), &["-v"]).await;
    assert_eq!(Some(0), code, "{report}");
    for expected in [
        "accepted_token=BQ==",
        "vs_incarnation=AQ==",
        "parent=parent parent_incarnation=BA==",
    ] {
        assert!(report.contains(expected), "{expected} is missing: {report}");
    }
}

#[tokio::test]
async fn test_every_pending_phase_is_named_through_the_binary() {
    // Section 6: the surface tells expiry, reader-safety and reclamation apart.
    for (phase, name) in [(1u32, "expiry"), (2, "reader-safety"), (3, "reclamation")] {
        let (report, code) = status_report(phase_status_page(phase), &["-v", "--incarnation", "BA=="]).await;
        assert_eq!(Some(0), code, "{name}: {report}");
        assert!(report.contains(&format!("cleanup_phase={name}")), "{name}: {report}");
        assert!(report.contains("retained_bytes=0"), "{name}: {report}");
        // The phase is a property of the group, not of the request pin: a page
        // that carries a token is accepted without a pin, names the same phase,
        // and keeps its live runtime observations.
        let (unpinned, code) = status_report(token_status_page(phase), &["-v"]).await;
        assert_eq!(Some(0), code, "{name}: {unpinned}");
        assert!(
            unpinned.contains(&format!("cleanup_phase={name}")),
            "{name}: {unpinned}"
        );
        assert!(unpinned.contains("front_slots=5"), "{name}: {unpinned}");
    }
}

/// Runs `v2 vs list` with the extra flags of the case.
async fn run_list(config: &std::path::Path, endpoint: &str, extra: &[&str]) -> std::process::Output {
    timeout(
        Duration::from_secs(10),
        Command::new(binary())
            .env_clear()
            .env("YANET_CONFIG", config)
            .args(["--endpoint", endpoint, "--auth", "none", "--format", "human"])
            .args(["vs", "list"])
            .args(extra)
            .kill_on_drop(true)
            .output(),
    )
    .await
    .expect("the CLI did not finish")
    .expect("the CLI did not run")
}

/// Runs `v2 vs status` for `vs0`, with the extra flags of the case.
async fn run_cli_args(config: &std::path::Path, endpoint: &str, extra: &[&str]) -> std::process::Output {
    run(&["status", "-v"], config, endpoint, "human", extra).await
}

/// The binary under test: the one cargo built, unless the caller points at an
/// installed copy so the same checks run against what a package ships.
fn binary() -> std::ffi::OsString {
    std::env::var_os("L3B_CLI_BIN").unwrap_or_else(|| env!("CARGO_BIN_EXE_yanet-cli-l3b").into())
}

/// Runs one `v2 ...` command of the binary under test, with the arguments the
/// caller wrote rather than a fixed surface.
async fn run_v2(config: &std::path::Path, endpoint: &str, args: &[&str], format: &str) -> std::process::Output {
    timeout(
        Duration::from_secs(10),
        Command::new(binary())
            .env_clear()
            .env("YANET_CONFIG", config)
            .args(["--endpoint", endpoint, "--auth", "none", "--format", format])
            .args(args)
            .kill_on_drop(true)
            .output(),
    )
    .await
    .expect("the CLI did not finish")
    .expect("the CLI did not run")
}

/// Runs one `v2 vs <surface>` command of the installed binary.
async fn run(
    surface: &[&str],
    config: &std::path::Path,
    endpoint: &str,
    format: &str,
    extra: &[&str],
) -> std::process::Output {
    timeout(
        Duration::from_secs(10),
        Command::new(binary())
            .env_clear()
            .env("YANET_CONFIG", config)
            .args(["--endpoint", endpoint, "--auth", "none", "--format", format])
            .args(["vs"])
            .args(surface)
            .args(["vs0"])
            .args(extra)
            .kill_on_drop(true)
            .output(),
    )
    .await
    .expect("the CLI did not finish")
    .expect("the CLI did not run")
}

/// Every operation of the surface must reach its own method.
///
/// The surface groups verbs by object and flattens them into `Operation` before
/// dispatch, so a mis-wired arm — an update that calls create, a delete that
/// calls the wrong object's delete — would otherwise pass every test that only
/// looks at what the binary printed.
#[tokio::test]
async fn test_every_operation_reaches_its_own_rpc() {
    let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
    let paths = Arc::new(Mutex::new(Vec::new()));
    let server = Server::builder()
        .add_service(Recorder(paths.clone()))
        .serve_with_incoming(incoming);

    let directory = tempfile::tempdir().unwrap();
    let config = directory.path().join("cli.yaml");
    fs::write(&config, "{}").unwrap();
    let vs_document = directory.path().join("vs.yaml");
    fs::write(
        &vs_document,
        "key:\n  vip: 192.0.2.10\nparent:\n  name: parent\n  incarnation: AQ==\nreals: []\n",
    )
    .unwrap();
    let bindings_document = directory.path().join("bindings.yaml");
    fs::write(&bindings_document, "bindings: []\n").unwrap();
    let targets_document = directory.path().join("targets.yaml");
    fs::write(&targets_document, "targets: []\n").unwrap();

    let vs = vs_document.to_str().expect("a vs document path").to_owned();
    let bindings = bindings_document.to_str().expect("a bindings path").to_owned();
    let targets = targets_document.to_str().expect("a targets path").to_owned();

    let cases: [(&[&str], &str); 22] = [
        (&["prepare-create", "virtual-service", "vs0"], "PrepareCreate"),
        (
            &["vs", "create", "vs0", "--file", &vs, "--permit", "AQ=="],
            "CreateVirtualService",
        ),
        (
            &["vs", "update", "vs0", "--file", &vs, "--expected-token", "AQ=="],
            "UpdateVirtualService",
        ),
        (
            &["vs", "delete", "vs0", "--expected-token", "AQ=="],
            "DeleteVirtualService",
        ),
        (&["vs", "list"], "ListVirtualServices"),
        (&["vs", "get", "vs0"], "GetVirtualService"),
        (&["vs", "status", "vs0"], "GetVirtualServiceStatus"),
        (
            &[
                "vs",
                "resize-sessions",
                "vs0",
                "--expected-token",
                "AQ==",
                "--new-slots",
                "2",
            ],
            "ResizeVirtualServiceSessions",
        ),
        (&["vs", "list-sessions", "vs0"], "ListSessions"),
        (
            &[
                "real",
                "apply-state",
                "vs0",
                "--expected-token",
                "AQ==",
                "--file",
                &targets,
            ],
            "UpdateRealServerState",
        ),
        (
            &[
                "real",
                "apply-weight",
                "vs0",
                "--expected-token",
                "AQ==",
                "--file",
                &targets,
            ],
            "UpdateRealServerWeight",
        ),
        (
            &[
                "module-config",
                "create",
                "mc0",
                "--file",
                &bindings,
                "--permit",
                "AQ==",
            ],
            "CreateModuleConfig",
        ),
        (
            &[
                "module-config",
                "update",
                "mc0",
                "--file",
                &bindings,
                "--expected-token",
                "AQ==",
            ],
            "UpdateModuleConfig",
        ),
        (
            &["module-config", "delete", "mc0", "--expected-token", "AQ=="],
            "DeleteModuleConfig",
        ),
        (&["module-config", "list"], "ListModuleConfigs"),
        (&["module-config", "get", "mc0"], "GetModuleConfig"),
        (&["module-config", "status", "mc0"], "GetModuleConfigStatus"),
        (&["service", "create", "svc0", "--permit", "AQ=="], "CreateService"),
        (
            &["service", "delete", "svc0", "--expected-token", "AQ=="],
            "DeleteService",
        ),
        (&["service", "list"], "ListServices"),
        (&["service", "get", "svc0"], "GetService"),
        (&["service", "status", "svc0"], "GetServiceStatus"),
    ];

    let run = async {
        for (args, method) in cases {
            let output = run_v2(&config, &endpoint, args, "human").await;
            if method.starts_with("Create") || method.starts_with("Update") || method.starts_with("Resize") {
                assert!(!output.status.success(), "{method}");
                assert!(output.stdout.is_empty(), "{method}");
                assert!(
                    String::from_utf8_lossy(&output.stderr).contains("may have applied"),
                    "{method}"
                );
            }
            let expected = format!("/modules.l3b.controlplane.l3bpb.v2.L3bService/{method}");
            let recorded = paths.lock().expect("the path recorder").last().cloned();
            assert_eq!(
                Some(expected),
                recorded,
                "args {args:?} reached {:?}: {}",
                recorded,
                String::from_utf8_lossy(&output.stderr)
            );
        }
        assert_eq!(22, paths.lock().expect("the path recorder").len());
    };

    tokio::select! {
        result = server => panic!("the stand-in stopped: {result:?}"),
        () = run => {}
    }
}
