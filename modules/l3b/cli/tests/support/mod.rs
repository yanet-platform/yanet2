use core::{
    convert::Infallible,
    future::{Ready, ready},
    pin::Pin,
    task::{Context, Poll},
};
use std::sync::Arc;

use flatbuffers::{FlatBufferBuilder, WIPOffset};
use tonic::{
    body::Body,
    codegen::{
        Bytes, Service,
        http::{HeaderMap, Request, Response, header},
    },
    server::NamedService,
};

/// One response body: the framed message, then the status trailers.
pub struct GrpcBody {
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
pub struct Page(pub Arc<Vec<u8>>);

impl NamedService for Page {
    const NAME: &'static str = "modules.l3b.controlplane.l3bfb.v2.L3bService";
}

impl Service<Request<Body>> for Page {
    type Response = Response<GrpcBody>;
    type Error = Infallible;
    type Future = Ready<Result<Self::Response, Self::Error>>;

    fn poll_ready(&mut self, _: &mut Context<'_>) -> Poll<Result<(), Self::Error>> {
        Poll::Ready(Ok(()))
    }

    fn call(&mut self, request: Request<Body>) -> Self::Future {
        assert_eq!("application/grpc+flatbuffers", request.headers()[header::CONTENT_TYPE]);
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
            "application/grpc+flatbuffers".parse().expect("a content type"),
        );
        ready(Ok(response))
    }
}

#[allow(clippy::derivable_impls, clippy::extra_unused_lifetimes, clippy::missing_safety_doc)]
mod generated {
    include!(concat!(env!("OUT_DIR"), "/l3b_v2_generated.rs"));
}

pub use self::generated::modules::l_3b::controlplane::l_3bfb::v_2 as fb;

/// Reads a fixed response or snapshot as space-separated hexadecimal bytes.
pub fn hex(text: &str) -> Vec<u8> {
    text.split_ascii_whitespace()
        .map(|byte| u8::from_str_radix(byte, 16).expect("a hexadecimal byte"))
        .collect()
}

pub fn finish<T>(mut builder: FlatBufferBuilder<'_>, root: WIPOffset<T>) -> Vec<u8> {
    builder.finish_minimal(root);
    builder.finished_data().to_vec()
}

pub fn object<'a>(b: &mut FlatBufferBuilder<'a>, name: &str, incarnation: &[u8]) -> WIPOffset<fb::ObjectRef<'a>> {
    let args = fb::ObjectRefArgs {
        name: Some(b.create_string(name)),
        incarnation: Some(b.create_vector(incarnation)),
    };
    fb::ObjectRef::create(b, &args)
}

pub fn real<'a>(
    b: &mut FlatBufferBuilder<'a>,
    address: &[u8],
    port: Option<u32>,
    incarnation: &[u8],
) -> WIPOffset<fb::RealRef<'a>> {
    let args = fb::RealKeyArgs {
        destination_address: Some(b.create_vector(address)),
        port,
    };
    let args = fb::RealRefArgs {
        key: Some(fb::RealKey::create(b, &args)),
        incarnation: Some(b.create_vector(incarnation)),
    };
    fb::RealRef::create(b, &args)
}
