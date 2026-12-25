//! Exercise the client generated from the same probe schema as grpc-go.

use core::time::Duration;
use std::env;

use flatbuffers::FlatBufferBuilder;
use http::{HeaderMap, HeaderValue, header::CONTENT_TYPE};
use http_body_util::{BodyExt, Full};
use tokio::{sync::mpsc, time::timeout};
use tonic::{
    Code, Request,
    body::Body,
    codec::CompressionEncoding,
    codegen::{
        Bytes,
        tokio_stream::{self, wrappers::ReceiverStream},
    },
    transport::Endpoint,
};
use tonic_health::pb::{HealthCheckRequest, health_check_response::ServingStatus, health_client::HealthClient};
use tower::{ServiceExt, service_fn, util::BoxCloneSyncService};
use ync_rpc::{Channel, Client, FlatRequest, FlatResponse, Method};

include!(concat!(env!("OUT_DIR"), "/messages_client.rs"));

use messages::v_1 as fb;
use probe_client::ProbeClient;

const FLATBUFFERS: &str = "application/grpc+flatbuffers";
const PROTO: Method = Method::new("test.Empty", "Check", "/test.Empty/Check");

/// Builds a request with the node required by the Go handler.
fn request(name: &str) -> FlatRequest<fb::Request<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let name = builder.create_string(name);
    let root = fb::Node::create(
        &mut builder,
        &fb::NodeArgs {
            name: Some(name),
            ..Default::default()
        },
    );
    let request = fb::Request::create(
        &mut builder,
        &fb::RequestArgs {
            root: Some(root),
            ..Default::default()
        },
    );
    FlatRequest::finish(builder, request)
}

/// Verifies that FlatBuffers calls preserve metadata, statuses and message
/// boundaries without changing the protobuf calls on the same connection.
#[tokio::test]
#[ignore = "make test-flatbuffers starts the grpc-go server"]
async fn test_grpc_go_mixed_calls() {
    let endpoint = Endpoint::from_shared(env::var("YANET_PROBE_ENDPOINT").unwrap()).unwrap();
    timeout(Duration::from_secs(15), async {
        let transport = endpoint.connect().await.unwrap();
        let channel = Channel::new(BoxCloneSyncService::new(transport.map_err(Into::into)));
        let mut health = HealthClient::new(channel.clone());
        let mut probe = ProbeClient::new(channel);

        check_health(&mut health).await;
        for encoding in [None, Some(CompressionEncoding::Gzip), Some(CompressionEncoding::Zstd)] {
            let mut client = probe.clone();
            if let Some(encoding) = encoding {
                client = client.send_compressed(encoding).accept_compressed(encoding);
            }
            let mut lookup = Request::new(request("edge"));
            lookup.metadata_mut().insert("trace", "rust".parse().unwrap());
            let reply = client.lookup(lookup).await.unwrap();
            assert_eq!("rust", reply.metadata().get("trace").unwrap());
            let actual = reply
                .metadata()
                .get("grpc-encoding")
                .map(|value| value.to_str().unwrap());
            assert_eq!(encoding.map(|value| value.to_string()).as_deref(), actual);
            assert_eq!(4, reply.into_inner().root().total().unwrap().value());
            check_streams(&mut client).await;
            check_health(&mut health).await;
        }

        let error = probe.lookup(request("")).await.unwrap_err();
        assert_eq!(Code::NotFound, error.code());
        check_health(&mut health).await;
    })
    .await
    .expect("grpc-go calls timed out");
}

/// Protobuf must remain usable between FlatBuffers calls.
async fn check_health(client: &mut HealthClient<Channel>) {
    let reply = client.check(HealthCheckRequest::default()).await.unwrap();
    assert_eq!(ServingStatus::Serving, reply.into_inner().status());
}

/// Distinct node lengths make a lost or reordered stream element visible.
async fn check_streams(client: &mut ProbeClient) {
    let mut watch = client.watch(request("edge")).await.unwrap().into_inner();
    for expected in [4, 5] {
        let reply = watch.message().await.unwrap().unwrap();
        assert_eq!(expected, reply.root().total().unwrap().value());
    }
    assert!(watch.message().await.unwrap().is_none());

    for (requests, expected) in [(vec![], 0), (vec![request("edge"), request("a")], 5)] {
        let reply = client.write(tokio_stream::iter(requests)).await.unwrap().into_inner();
        assert_eq!(expected, reply.root().total().unwrap().value());
    }

    // The first reply must arrive while the request stream is still open.
    let (sender, receiver) = mpsc::channel(1);
    sender.send(request("edge")).await.unwrap();
    let mut exchange = client
        .exchange(ReceiverStream::new(receiver))
        .await
        .unwrap()
        .into_inner();
    let first = exchange.message().await.unwrap().unwrap();
    assert_eq!(4, first.root().total().unwrap().value());
    sender.send(request("a")).await.unwrap();
    drop(sender);
    let second = exchange.message().await.unwrap().unwrap();
    assert_eq!(1, second.root().total().unwrap().value());
    assert!(exchange.message().await.unwrap().is_none());
}

/// Keeps the union payload present even when testing invalid tags.
fn response(value: u64, tag: fb::ProbeResult) -> Vec<u8> {
    let mut builder = FlatBufferBuilder::new();
    builder.force_defaults(true);
    let total = fb::Total::create(&mut builder, &fb::TotalArgs { value });
    let response = fb::Response::create(
        &mut builder,
        &fb::ResponseArgs {
            result_type: tag,
            result: Some(total.as_union_value()),
            total: None,
        },
    );
    builder.finish_minimal(response);
    builder.finished_data().to_vec()
}

/// Checks each request frame and sends uncompressed gRPC replies.
fn channel(
    path: &'static str,
    requests: usize,
    subtype: &'static str,
    replies: impl IntoIterator<Item = Vec<u8>>,
) -> Channel {
    let mut frames = Vec::new();
    for reply in replies {
        frames.push(0);
        frames.extend_from_slice(&(reply.len() as u32).to_be_bytes());
        frames.extend_from_slice(&reply);
    }
    let frames = Bytes::from(frames);
    let service = service_fn(move |request: http::Request<Body>| {
        let frames = frames.clone();
        async move {
            let (parts, body) = request.into_parts();
            let body = body.collect().await.unwrap().to_bytes();
            let (subtype, frames) = if parts.uri.path() == "/test.Empty/Check" {
                assert_eq!("application/grpc", parts.headers[CONTENT_TYPE]);
                ("application/grpc", body)
            } else {
                assert_eq!(path, parts.uri.path());
                assert_eq!(FLATBUFFERS, parts.headers[CONTENT_TYPE]);
                let mut data = body.as_ref();
                for _ in 0..requests {
                    let (header, rest) = data.split_at(5);
                    assert_eq!(0, header[0]);
                    let size = u32::from_be_bytes(header[1..].try_into().unwrap());
                    let (message, rest) = rest.split_at(size as usize);
                    let request = flatbuffers::root::<fb::Request>(message).unwrap();
                    assert_eq!("edge", request.root().name());
                    data = rest;
                }
                assert!(data.is_empty());
                (subtype, frames)
            };

            let mut trailers = HeaderMap::new();
            trailers.insert("grpc-status", HeaderValue::from_static("0"));
            let body = Full::new(frames).with_trailers(async move { Some(Ok(trailers)) });
            Ok(http::Response::builder()
                .header(CONTENT_TYPE, subtype)
                .body(Body::new(body))
                .unwrap())
        }
    });
    Channel::new(BoxCloneSyncService::new(service))
}

#[tokio::test]
async fn test_lookup_selects_flatbuffers_for_one_call() {
    let channel = channel(
        "/messages.v1.Probe/Lookup",
        1,
        FLATBUFFERS,
        [response(42, fb::ProbeResult::Total)],
    );
    let reply = ProbeClient::new(channel.clone())
        .lookup(request("edge"))
        .await
        .unwrap()
        .into_inner();
    assert_eq!(42, reply.root().result_as_total().unwrap().value());

    Client::new(channel)
        .unary::<_, ()>(Request::new(()), &PROTO)
        .await
        .unwrap();
}

#[tokio::test]
async fn test_discovered_methods_select_their_own_codec() {
    let path = "/custom.v1.Probe/Lookup";
    let mut client = Client::new(channel(
        path,
        1,
        FLATBUFFERS,
        [response(u64::MAX, fb::ProbeResult::Total)],
    ));
    let reply = client
        .unary_at::<_, FlatResponse<fb::Response<'static>>>(Request::new(request("edge")), path.parse().unwrap())
        .await
        .unwrap()
        .into_inner();
    assert_eq!(u64::MAX, reply.root().result_as_total().unwrap().value());

    client
        .unary_at::<_, ()>(Request::new(()), "/test.Empty/Check".parse().unwrap())
        .await
        .unwrap();
}

#[tokio::test]
async fn test_discovered_watch_verifies_each_message() {
    let path = "/custom.v1.Probe/Watch";
    let replies = [response(42, fb::ProbeResult::Total), vec![0; 4]];
    let mut client = Client::new(channel(path, 1, FLATBUFFERS, replies));
    let mut stream = client
        .server_streaming_at::<_, FlatResponse<fb::Response<'static>>>(
            Request::new(request("edge")),
            path.parse().unwrap(),
        )
        .await
        .unwrap()
        .into_inner();

    let first = stream.message().await.unwrap().unwrap();
    assert_eq!(Code::Internal, stream.message().await.unwrap_err().code());
    assert_eq!(42, first.root().result_as_total().unwrap().value());
}

#[tokio::test]
async fn test_lookup_rejects_protobuf_response() {
    let channel = channel(
        "/messages.v1.Probe/Lookup",
        1,
        "application/grpc",
        [response(42, fb::ProbeResult::Total)],
    );
    let err = ProbeClient::new(channel).lookup(request("edge")).await.unwrap_err();
    assert_eq!(Code::Internal, err.code());
}

#[tokio::test]
async fn test_lookup_rejects_null_root_offset() {
    let channel = channel("/messages.v1.Probe/Lookup", 1, FLATBUFFERS, [vec![0; 4]]);
    let err = ProbeClient::new(channel).lookup(request("edge")).await.unwrap_err();
    assert_eq!(Code::Internal, err.code());
}

#[tokio::test]
async fn test_lookup_rejects_null_nested_table_offset() {
    let mut bytes = response(42, fb::ProbeResult::Total);
    let table = flatbuffers::root::<fb::Response>(&bytes).unwrap()._tab;
    let offset = table.loc() + usize::from(table.vtable().get(fb::Response::VT_RESULT));
    bytes[offset..offset + 4].fill(0);

    let channel = channel("/messages.v1.Probe/Lookup", 1, FLATBUFFERS, [bytes]);
    let err = ProbeClient::new(channel).lookup(request("edge")).await.unwrap_err();
    assert_eq!(Code::Internal, err.code());
}

/// Returns a table's vtable position without changing its field data.
fn vtable_start(bytes: &[u8], table: flatbuffers::Table<'_>) -> usize {
    let offset = i32::from_le_bytes(bytes[table.loc()..table.loc() + 4].try_into().unwrap()) as isize;
    table.loc().checked_sub_signed(offset).unwrap()
}

#[tokio::test]
async fn test_lookup_rejects_invalid_response_table_headers() {
    let bytes = response(42, fb::ProbeResult::Total);
    let tables = {
        let response = flatbuffers::root::<fb::Response>(&bytes).unwrap();
        [
            vtable_start(&bytes, response._tab),
            vtable_start(&bytes, response.result_as_total().unwrap()._tab),
        ]
    };

    for vtable in tables {
        for length in [0_u16, 2] {
            let mut bytes = bytes.clone();
            bytes[vtable..vtable + 2].copy_from_slice(&length.to_le_bytes());
            let channel = channel("/messages.v1.Probe/Lookup", 1, FLATBUFFERS, [bytes]);
            let err = ProbeClient::new(channel).lookup(request("edge")).await.unwrap_err();
            assert_eq!(Code::Internal, err.code());
        }
        for size in [0_u16, 2, u16::MAX] {
            let mut bytes = bytes.clone();
            bytes[vtable + 2..vtable + 4].copy_from_slice(&size.to_le_bytes());
            let channel = channel("/messages.v1.Probe/Lookup", 1, FLATBUFFERS, [bytes]);
            let err = ProbeClient::new(channel).lookup(request("edge")).await.unwrap_err();
            assert_eq!(Code::Internal, err.code());
        }
    }
}

#[tokio::test]
async fn test_lookup_accepts_empty_response() {
    let mut builder = FlatBufferBuilder::new();
    let response = fb::Response::create(&mut builder, &fb::ResponseArgs::default());
    builder.finish_minimal(response);
    let channel = channel(
        "/messages.v1.Probe/Lookup",
        1,
        FLATBUFFERS,
        [builder.finished_data().to_vec()],
    );
    let reply = ProbeClient::new(channel)
        .lookup(request("edge"))
        .await
        .unwrap()
        .into_inner();
    assert!(reply.root().total().is_none());
}

#[tokio::test]
async fn test_lookup_rejects_union_payload_without_a_known_variant() {
    for tag in [fb::ProbeResult::NONE, fb::ProbeResult(255)] {
        let channel = channel("/messages.v1.Probe/Lookup", 1, FLATBUFFERS, [response(42, tag)]);
        let err = ProbeClient::new(channel).lookup(request("edge")).await.unwrap_err();
        assert_eq!(Code::Internal, err.code());
    }
}

#[tokio::test]
async fn test_watch_owns_verified_messages_after_eof() {
    let replies = [1, 2].map(|n| response(n, fb::ProbeResult::Total));
    let channel = channel("/messages.v1.Probe/Watch", 1, FLATBUFFERS, replies);
    let mut stream = ProbeClient::new(channel)
        .watch(request("edge"))
        .await
        .unwrap()
        .into_inner();
    let first = stream.message().await.unwrap().unwrap();
    let second = stream.message().await.unwrap().unwrap();
    assert!(stream.message().await.unwrap().is_none());
    drop(stream);

    assert_eq!(1, first.root().result_as_total().unwrap().value());
    assert_eq!(2, second.root().result_as_total().unwrap().value());
}

#[tokio::test]
async fn test_write_accepts_a_request_stream() {
    let channel = channel(
        "/messages.v1.Probe/Write",
        2,
        FLATBUFFERS,
        [response(2, fb::ProbeResult::Total)],
    );
    let requests = tokio_stream::iter([request("edge"), request("edge")]);
    let reply = ProbeClient::new(channel).write(requests).await.unwrap().into_inner();
    assert_eq!(2, reply.root().result_as_total().unwrap().value());
}

#[tokio::test]
async fn test_exchange_rejects_truncated_second_response() {
    let channel = channel(
        "/messages.v1.Probe/Exchange",
        2,
        FLATBUFFERS,
        [response(1, fb::ProbeResult::Total), vec![1, 2, 3]],
    );
    let requests = tokio_stream::iter([request("edge"), request("edge")]);
    let mut stream = ProbeClient::new(channel).exchange(requests).await.unwrap().into_inner();
    assert_eq!(
        1,
        stream
            .message()
            .await
            .unwrap()
            .unwrap()
            .root()
            .result_as_total()
            .unwrap()
            .value()
    );
    assert_eq!(Code::Internal, stream.message().await.unwrap_err().code());
}
