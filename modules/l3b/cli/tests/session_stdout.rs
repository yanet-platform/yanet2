//! The real binary must refuse a session page whose second record is unusable
//! without writing anything to stdout.
//!
//! The pages come from stand-in gRPC endpoints; the executable is the subject,
//! so the check runs through argument parsing, the connection, the identity
//! gate and the error report. A control page proves the stand-in works, so a
//! broken endpoint cannot make the refusal look right.
//!
//! The wire tags below mirror `l3bpb/v2/l3b.proto`. An integration test cannot
//! see the binary crate's generated types, so a proto change does not fail
//! here: the tags must be updated by hand with the schema.
//!
//! The zero-byte assertion holds for `--format human`, where a failure is
//! reported on stderr. Under `--format json` the error envelope is written to
//! stdout by design, so that mode is not asserted here.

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

/// Serves one prepared `ListSessionsResponse` on every path.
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
struct SessionPage {
    #[prost(message, optional, tag = "1")]
    vs: Option<ObjectRef>,
    #[prost(bytes = "vec", tag = "2")]
    chain_id: Vec<u8>,
    #[prost(bytes = "vec", tag = "3")]
    clock_domain: Vec<u8>,
    #[prost(uint64, tag = "4")]
    now_ms: u64,
    #[prost(message, repeated, tag = "5")]
    records: Vec<SessionRecord>,
    #[prost(bool, tag = "6")]
    complete: bool,
    #[prost(bytes = "vec", tag = "7")]
    next_cursor: Vec<u8>,
}

#[derive(Clone, PartialEq, prost::Message)]
struct ListSessionsResponse {
    #[prost(message, optional, tag = "17")]
    page: Option<SessionPage>,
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
    use prost::Message as _;

    ListSessionsResponse {
        page: Some(SessionPage {
            vs: Some(ObjectRef {
                name: name.to_owned(),
                incarnation: vec![1],
            }),
            chain_id: vec![2],
            clock_domain: vec![3],
            now_ms: 1,
            records,
            complete: true,
            next_cursor: Vec::new(),
        }),
    }
    .encode_to_vec()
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

async fn run_cli(config: &std::path::Path, endpoint: &str) -> std::process::Output {
    timeout(
        Duration::from_secs(10),
        Command::new(env!("CARGO_BIN_EXE_yanet-cli-l3b"))
            .env_clear()
            .env("YANET_CONFIG", config)
            .args(["--endpoint", endpoint, "--auth", "none", "--format", "human"])
            .args(["v2", "vs", "list-sessions", "--name", "vs0"])
            .kill_on_drop(true)
            .output(),
    )
    .await
    .expect("the CLI did not finish")
    .expect("the CLI did not run")
}
