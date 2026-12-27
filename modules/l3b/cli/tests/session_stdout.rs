//! The real binary is the subject: paged reads, their refusals, the runtime a
//! status page reports and the cursor a truncated page hands on.
//!
//! The pages come from stand-in gRPC endpoints, so the checks run through
//! argument parsing, the connection, the identity gate, the renderer and the
//! error report. A control page proves the stand-in works, so a broken endpoint
//! cannot make a refusal look right.
//!
//! A refusal writes nothing to stdout under `--format human`, where the error
//! goes to stderr. Under `--format json` the error envelope is written to
//! stdout by design, so those cases assert that the envelope carries no part of
//! the page rather than that stdout is empty.

mod support;

use core::{
    convert::Infallible,
    future::Ready,
    task::{Context, Poll},
    time::Duration,
};
use std::{
    fs,
    sync::{Arc, Mutex},
};

use flatbuffers::FlatBufferBuilder;
use netip as _;
use rules as _;
use support::{GrpcBody, Page, fb, finish, hex, object, real};
use tabled as _;
use tokio::{process::Command, time::timeout};
use tonic::{
    body::Body,
    codegen::{
        Service,
        http::{Request, Response},
    },
    server::NamedService,
    transport::{Server, server::TcpIncoming},
};

// The CLI reads fixed Go replies independently of the Rust builder.
//
// A grant carries the planned incarnation. Resolution closes the attempt
// and reports the current incarnation only when the name exists.
const GRANT_MISSING_PLANNED: &str = "
    0c 00 00 00 08 00 0c 00 08 00 04 00 08 00 00 00
    01 00 00 00 04 00 00 00 01 00 00 00 02 00 00 00";
const GRANT: &str = "
    10 00 00 00 00 00 0a 00 10 00 0c 00 08 00 04 00
    0a 00 00 00 0c 00 00 00 01 00 00 00 2c 00 00 00
    20 00 00 00 01 01 01 01 01 01 01 01 01 01 01 01
    01 01 01 01 01 01 01 01 01 01 01 01 01 01 01 01
    01 01 01 01 00 00 00 00 01 00 00 00 02 00 00 00";
const RESOLVED_ABSENT: &str = "
    10 00 00 00 0c 00 08 00 00 00 00 00 00 00 04 00
    0c 00 00 00 04 00 00 00 20 00 00 00 01 01 01 01
    01 01 01 01 01 01 01 01 01 01 01 01 01 01 01 01
    01 01 01 01 01 01 01 01 01 01 01 01 00 00 00 00";
const RESOLVED_PRESENT: &str = "
    14 00 00 00 00 00 0e 00 0c 00 00 00 00 00 00 00
    08 00 04 00 0e 00 00 00 08 00 00 00 2c 00 00 00
    20 00 00 00 02 02 02 02 02 02 02 02 02 02 02 02
    02 02 02 02 02 02 02 02 02 02 02 02 02 02 02 02
    02 02 02 02 00 00 00 00 20 00 00 00 01 01 01 01
    01 01 01 01 01 01 01 01 01 01 01 01 01 01 01 01
    01 01 01 01 01 01 01 01 01 01 01 01 00 00 00 00";

const EMPTY_RECEIPT: &str = "08 00 00 00 04 00 04 00 04 00 00 00";
const MISSING_TOKEN: &str = "
    04 00 00 00 f6 ff ff ff 0c 00 00 00 00 00 06 00
    08 00 04 00 06 00 00 00 04 00 00 00 01 00 00 00
    01 00 00 00";

// The module configuration has a token, a publication and worker adoption.
const PUBLICATION: &str = "
    0c 00 00 00 00 00 06 00 08 00 04 00 06 00 00 00
    18 00 00 00 14 00 1a 00 14 00 10 00 0c 00 00 00
    08 00 00 00 00 00 04 00 14 00 00 00 1c 00 00 00
    01 00 00 00 1c 00 00 00 20 00 00 00 2c 00 00 00
    00 00 06 00 08 00 07 00 06 00 00 00 00 00 00 01
    01 00 00 00 03 00 00 00 01 00 00 00 02 00 00 00
    08 00 0c 00 08 00 04 00 08 00 00 00 08 00 00 00
    0c 00 00 00 01 00 00 00 01 00 00 00 03 00 00 00
    64 6e 73 00";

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

        Page(Arc::new(hex(EMPTY_RECEIPT))).call(request)
    }
}

fn page(name: &str, layers: &[&[u8]]) -> Vec<u8> {
    page_of(name, layers, true, &[])
}

fn page_of(name: &str, layers: &[&[u8]], complete: bool, next_cursor: &[u8]) -> Vec<u8> {
    let mut b = FlatBufferBuilder::new();
    let records: Vec<_> = layers
        .iter()
        .map(|layer| {
            let args = fb::SessionKeyArgs {
                protocol: fb::Transport::Tcp,
                client: Some(b.create_vector(&[10u8, 0, 0, 1])),
                vip: Some(b.create_vector(&[192u8, 0, 2, 10])),
                client_port: Some(1000),
                vip_port: Some(80),
            };
            let args = fb::SessionRecordArgs {
                key: Some(fb::SessionKey::create(&mut b, &args)),
                real: Some(real(&mut b, &[10, 0, 0, 200], Some(8080), &[9])),
                expires_at_ms: 42,
                layer_id: Some(b.create_vector(layer)),
                layer_role: fb::LayerRole::Front,
            };
            fb::SessionRecord::create(&mut b, &args)
        })
        .collect();
    let args = fb::SessionPageArgs {
        vs: Some(object(&mut b, name, &[1])),
        chain_id: Some(b.create_vector(&[2u8])),
        clock_domain: Some(b.create_vector(&[3u8])),
        now_ms: 1,
        records: Some(b.create_vector(&records)),
        complete,
        next_cursor: Some(b.create_vector(next_cursor)),
    };
    let page = fb::SessionPage::create(&mut b, &args);
    let root = fb::ListSessionsResponse::create(&mut b, &fb::ListSessionsResponseArgs { page: Some(page) });
    finish(b, root)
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
    for (response, args, expected) in [
        (hex(GRANT_MISSING_PLANNED), &prepare, None),
        (hex(GRANT), &prepare, Some(planned)),
        (hex(GRANT), &resolve, None),
        (hex(RESOLVED_ABSENT), &resolve, Some("current_incarnation=absent")),
        (hex(RESOLVED_PRESENT), &resolve, Some("current_incarnation=AgIC")),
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
    serde_json::from_slice(&output.stdout).unwrap()
}

#[tokio::test]
async fn test_json_status_suppresses_unobserved_fields() {
    let args = ["vs", "status", "--name", "vs0", "--incarnation", "BA=="];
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
async fn test_missing_token_requires_a_pinned_observable_cleanup_phase() {
    let args = ["vs", "status", "--name", "vs0", "--incarnation", "BA=="];
    for (availability, phase) in [
        (None, fb::CleanupPhase::Expiry),
        (Some(fb::Availability::Unspecified), fb::CleanupPhase::Expiry),
        (Some(fb::Availability::Unavailable), fb::CleanupPhase::Expiry),
        (Some(fb::Availability::NotApplicable), fb::CleanupPhase::Expiry),
        (Some(fb::Availability(99)), fb::CleanupPhase::Expiry),
        (Some(fb::Availability::Available), fb::CleanupPhase::Unspecified),
        (Some(fb::Availability::Available), fb::CleanupPhase(99)),
    ] {
        let page = Status {
            token: None,
            availability,
            phase,
            ..Default::default()
        }
        .build();
        let data = json_reply(page, &args, false).await;
        assert_eq!(false, data["ok"]);
        assert!(data.get("vs_state").is_none());
    }
}

#[tokio::test]
async fn test_pinned_live_publication_keeps_slots_during_cleanup_and_requires_a_token() {
    let args = ["vs", "status", "--name", "vs0", "--incarnation", "BA=="];
    let live = Status {
        published: true,
        ..Default::default()
    }
    .build();
    let data = json_reply(live, &args, true).await;
    assert_eq!(5, data["vs_state"]["front_slots"]);
    assert_eq!(0, data["vs_state"]["back_slots"]);

    for page in [
        Status {
            token: None,
            published: true,
            ..Default::default()
        },
        Status {
            token: Some(&[1; 257]),
            ..Default::default()
        },
    ] {
        let data = json_reply(page.build(), &args, false).await;
        assert_eq!(false, data["ok"]);
        assert!(data.get("vs_state").is_none());
    }
}

#[tokio::test]
async fn test_malformed_receipt_is_data_loss() {
    let args = ["service", "create", "--name", "dns", "--permit", "AQ=="];
    for response in [hex(EMPTY_RECEIPT), hex(MISSING_TOKEN)] {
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
    let resolved = json_reply(
        hex(RESOLVED_PRESENT),
        &["prepare-create", "service", "dns", "--resolve-incarnation", planned],
        true,
    )
    .await;
    assert_eq!(planned, resolved["resolved_incarnation"]);
    assert_eq!(
        "AgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAgI=",
        resolved["current_incarnation"]
    );
    for (response, args) in [
        (hex(GRANT), vec!["prepare-create", "service", "dns"]),
        (
            hex(RESOLVED_ABSENT),
            vec!["prepare-create", "service", "dns", "--resolve-incarnation", planned],
        ),
        (hex(PUBLICATION), vec!["module-config", "status", "--name", "dns"]),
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
                assert!(String::from_utf8_lossy(&human.stdout).contains("target_publication=Aw=="));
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
async fn test_refused_session_page_writes_nothing_to_stdout() {
    let good_incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let bad_incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let good_endpoint = format!("grpc://{}", good_incoming.local_addr().unwrap());
    let bad_endpoint = format!("grpc://{}", bad_incoming.local_addr().unwrap());

    // The control page carries one usable record; the other page carries a
    // usable first record and a second one with no layer identity.
    let good = Server::builder()
        .add_service(Page(Arc::new(page("vs0", &[&[1]]))))
        .serve_with_incoming(good_incoming);
    let bad = Server::builder()
        .add_service(Page(Arc::new(page("vs0", &[&[1], &[]]))))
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
        let report = String::from_utf8_lossy(&control.stdout);
        assert_eq!(
            Some("tcp\t10.0.0.1\t1000\t192.0.2.10\t80\t10.0.0.200\t42\t8080\tCQ==\tAQ==\tfront"),
            report.lines().nth(1),
            "{report}"
        );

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

struct Status<'a> {
    incarnation: u8,
    parent: u8,
    token: Option<&'a [u8]>,
    published: bool,
    front: u32,
    back: Option<u32>,
    real: bool,
    availability: Option<fb::Availability>,
    phase: fb::CleanupPhase,
    retained: Option<u64>,
    cursor: &'a [u8],
}

impl Default for Status<'_> {
    fn default() -> Self {
        Self {
            incarnation: 4,
            parent: 5,
            token: Some(&[5]),
            published: false,
            front: 5,
            back: Some(0),
            real: false,
            availability: Some(fb::Availability::Available),
            phase: fb::CleanupPhase::Expiry,
            retained: None,
            cursor: &[],
        }
    }
}

impl Status<'_> {
    fn build(self) -> Vec<u8> {
        let mut b = FlatBufferBuilder::new();
        let cleanup = self.availability.map(|availability| {
            let args = fb::CleanupStatusArgs {
                availability,
                phase: self.phase,
                retained_bytes: self.retained,
                provenance: self.retained.map(|_| b.create_vector(&[7u8])),
            };
            fb::CleanupStatus::create(&mut b, &args)
        });
        let args = fb::VsRuntimeArgs {
            publication: self.published.then(|| b.create_vector(&[7u8])),
            cleanup,
            front_slots: self.front,
            back_slots: self.back,
            ..Default::default()
        };
        let state = fb::VsRuntime::create(&mut b, &args);
        let reals = self.real.then(|| {
            let args = fb::RealRuntimeArgs {
                real: Some(real(&mut b, &[192, 0, 2, 1], None, &[255, 254])),
                ..Default::default()
            };
            let item = fb::RealRuntime::create(&mut b, &args);
            b.create_vector(&[item])
        });
        let args = fb::PageEndArgs {
            complete: self.cursor.is_empty(),
            next_cursor: Some(b.create_vector(self.cursor)),
        };
        let end = fb::PageEnd::create(&mut b, &args);
        let args = fb::VsStatusPageArgs {
            vs: Some(object(&mut b, "vs0", &[self.incarnation])),
            accepted_token: self.token.map(|token| b.create_vector(token)),
            parent: Some(object(&mut b, "parent", &[self.parent])),
            vs_state: Some(state),
            reals,
            end: Some(end),
            groups: None,
        };
        let page = fb::VsStatusPage::create(&mut b, &args);
        let root = fb::GetVirtualServiceStatusResponse::create(
            &mut b,
            &fb::GetVirtualServiceStatusResponseArgs { page: Some(page) },
        );
        finish(b, root)
    }
}

fn status_page() -> Vec<u8> {
    status_page_of(&[])
}

fn status_page_of(cursor: &[u8]) -> Vec<u8> {
    Status {
        token: None,
        front: 0,
        back: None,
        cursor,
        ..Default::default()
    }
    .build()
}

fn live_status_page() -> Vec<u8> {
    Status {
        phase: fb::CleanupPhase::Unspecified,
        real: true,
        ..Default::default()
    }
    .build()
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
    Status {
        incarnation: 1,
        parent: 4,
        availability: None,
        ..Default::default()
    }
    .build()
}

fn phase_status_page(phase: u32) -> Vec<u8> {
    Status {
        token: None,
        phase: fb::CleanupPhase(phase as i32),
        retained: Some(0),
        ..Default::default()
    }
    .build()
}

fn unavailable_cleanup_status_page(availability: i32) -> Vec<u8> {
    Status {
        availability: Some(fb::Availability(availability)),
        retained: Some(4096),
        front: 3,
        ..Default::default()
    }
    .build()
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
    Status {
        phase: fb::CleanupPhase(phase as i32),
        ..Default::default()
    }
    .build()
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
    let mut b = FlatBufferBuilder::new();
    let member = object(&mut b, "vs0", &[4]);
    let args = fb::InventoryPageArgs {
        members: Some(b.create_vector(&[member])),
        complete: false,
        next_cursor: Some(b.create_vector(&[9u8])),
    };
    let inventory = fb::InventoryPage::create(&mut b, &args);
    let root =
        fb::ListVirtualServicesResponse::create(&mut b, &fb::ListVirtualServicesResponseArgs { page: Some(inventory) });
    let page = finish(b, root);

    let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
    let server = Server::builder()
        .add_service(Page(Arc::new(page)))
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
    };

    tokio::select! {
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
        let stdout = String::from_utf8_lossy(&output.stdout);
        assert!(!output.status.success(), "{stdout}");
        assert!(stdout.contains("\"ok\":false"), "{stdout}");
        // The envelope must not carry the page's keys. The names alone would
        // also match error prose, so the keys are matched with their quotes.
        for page_field in [
            "\"accepted_token\":",
            "\"parent\":",
            "\"front_slots\":",
            "\"back_slots\":",
            "\"readiness\":",
        ] {
            assert!(!stdout.contains(page_field), "{page_field} leaked: {stdout}");
        }
        // The page's own values would identify it just as well as its keys.
        for page_value in ["BA==", "BQ=="] {
            assert!(!stdout.contains(page_value), "{page_value} leaked: {stdout}");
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

/// A truncated page must still hand its cursor to a JSON consumer: the rows go
/// to stdout, and the instruction is the only channel that carries the cursor.
#[tokio::test]
async fn test_a_truncated_json_page_keeps_its_cursor() {
    let incoming = TcpIncoming::bind("127.0.0.1:0".parse().unwrap()).unwrap();
    let endpoint = format!("grpc://{}", incoming.local_addr().unwrap());
    let truncated = Server::builder()
        .add_service(Page(Arc::new(page_of("vs0", &[&[1]], false, &[7, 7]))))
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
        assert!(stderr.contains("--name=vs0"), "{stderr}");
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
        .add_service(Page(Arc::new(status_page_of(&[7, 7]))))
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
        assert!(stderr.contains("--name=vs0"), "{stderr}");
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

    let run = async { run_cli_args(&config, &endpoint, extra).await };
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
    let (report, code) = status_report(distinct_contexts_status_page(), &[]).await;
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
        let (report, code) = status_report(phase_status_page(phase), &["--incarnation", "BA=="]).await;
        assert_eq!(Some(0), code, "{name}: {report}");
        assert!(report.contains(&format!("cleanup_phase={name}")), "{name}: {report}");
        assert!(report.contains("retained_bytes=0"), "{name}: {report}");
        // The phase is a property of the group, not of the request pin: a page
        // that carries a token is accepted without a pin, names the same phase,
        // and keeps its live runtime observations.
        let (unpinned, code) = status_report(token_status_page(phase), &[]).await;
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
            .args(["v2", "vs", "list"])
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
    run(&["status"], config, endpoint, "human", extra).await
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
            .arg("v2")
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
            .args(["v2", "vs"])
            .args(surface)
            .args(["--name", "vs0"])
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
            &["vs", "create", "--name", "vs0", "--file", &vs, "--permit", "AQ=="],
            "CreateVirtualService",
        ),
        (
            &[
                "vs",
                "update",
                "--name",
                "vs0",
                "--file",
                &vs,
                "--expected-token",
                "AQ==",
            ],
            "UpdateVirtualService",
        ),
        (
            &["vs", "delete", "--name", "vs0", "--expected-token", "AQ=="],
            "DeleteVirtualService",
        ),
        (&["vs", "list"], "ListVirtualServices"),
        (&["vs", "get", "--name", "vs0"], "GetVirtualService"),
        (&["vs", "status", "--name", "vs0"], "GetVirtualServiceStatus"),
        (
            &[
                "vs",
                "resize-sessions",
                "--name",
                "vs0",
                "--expected-token",
                "AQ==",
                "--new-slots",
                "2",
            ],
            "ResizeVirtualServiceSessions",
        ),
        (
            &["vs", "list-sessions", "--name", "vs0", "--limit", "7"],
            "ListSessions",
        ),
        (
            &[
                "vs",
                "set-real-state",
                "--name",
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
                "vs",
                "set-real-weight",
                "--name",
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
                "--name",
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
                "--name",
                "mc0",
                "--file",
                &bindings,
                "--expected-token",
                "AQ==",
            ],
            "UpdateModuleConfig",
        ),
        (
            &["module-config", "delete", "--name", "mc0", "--expected-token", "AQ=="],
            "DeleteModuleConfig",
        ),
        (&["module-config", "list"], "ListModuleConfigs"),
        (&["module-config", "get", "--name", "mc0"], "GetModuleConfig"),
        (
            &["module-config", "status", "--name", "mc0", "--limit", "9"],
            "GetModuleConfigStatus",
        ),
        (
            &["service", "create", "--name", "svc0", "--permit", "AQ=="],
            "CreateService",
        ),
        (
            &["service", "delete", "--name", "svc0", "--expected-token", "AQ=="],
            "DeleteService",
        ),
        (&["service", "list"], "ListServices"),
        (&["service", "get", "--name", "svc0"], "GetService"),
        (
            &["service", "status", "--name", "svc0", "--limit", "8"],
            "GetServiceStatus",
        ),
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
            let expected = format!("/modules.l3b.controlplane.l3bfb.v2.L3bService/{method}");
            let recorded = paths.lock().expect("the path recorder").last().cloned();
            assert_eq!(
                Some(expected),
                recorded,
                "args {args:?} reached {:?}: {}",
                recorded,
                String::from_utf8_lossy(&output.stderr)
            );
        }
        // A bad object name or incarnation must be rejected before the RPC.
        let invalid: &[&[&str]] = &[
            &["vs", "status", "--name", "bad name"],
            &["module-config", "status", "--name", "bad name"],
            &["service", "status", "--name", "bad name"],
            &["vs", "list-sessions", "--name", "bad name"],
            &["vs", "status", "--name", "vs0", "--incarnation", "invalid!"],
        ];
        for args in invalid {
            let output = run_v2(&config, &endpoint, args, "human").await;
            assert!(!output.status.success());
            assert!(output.stdout.is_empty());
        }
        assert_eq!(22, paths.lock().expect("the path recorder").len());
    };

    tokio::select! {
        result = server => panic!("the stand-in stopped: {result:?}"),
        () = run => {}
    }
}
