//! Owned FlatBuffers messages on the shared gRPC byte transport.

use core::{
    fmt::{self, Debug, Formatter},
    future::Future,
    marker::PhantomData,
};

use bytes::Bytes;
use flatbuffers::{FlatBufferBuilder, Follow, Verifiable, VerifierOptions, WIPOffset};
use futures_util::{StreamExt, stream::BoxStream};
use http::HeaderValue;
use tonic::{IntoStreamingRequest, Request, Response, Status, body::Body};
use tower::BoxError;

use super::{BoxFuture, BytesCodec, Client, Decode, Encode, Method, Streaming, Target, decode_response};

#[derive(Clone)]
pub struct FlatBuffers;

pub const CONTENT_TYPE: HeaderValue = HeaderValue::from_static("application/grpc+flatbuffers");

type HttpResponse = Result<http::Response<Body>, BoxError>;

/// Verifies a table offset and its vtable metadata header. A strict table
/// bounds the vtable at its last known field. Extensible tables use u16::MAX.
pub fn verify_table_header(
    verifier: &mut flatbuffers::Verifier<'_, '_>,
    position: usize,
    max_vtable_len: u16,
) -> core::result::Result<(), flatbuffers::InvalidFlatbuffer> {
    let soffset = verifier.get_uoffset(position)? as i32;
    let invalid_offset = || flatbuffers::InvalidFlatbuffer::SignedOffsetOutOfBounds {
        soffset,
        position,
        error_trace: Default::default(),
    };
    if soffset == 0 {
        return Err(invalid_offset());
    }
    let vtable = position
        .checked_sub_signed(soffset as isize)
        .ok_or_else(invalid_offset)?;
    let length = u16::from_le_bytes([verifier.get_u8(vtable)?, verifier.get_u8(vtable + 1)?]);
    if length < 4 || length > max_vtable_len {
        return Err(flatbuffers::InvalidFlatbuffer::RangeOutOfBounds {
            range: vtable..vtable.saturating_add(4),
            error_trace: Default::default(),
        });
    }
    let size = u16::from_le_bytes([verifier.get_u8(vtable + 2)?, verifier.get_u8(vtable + 3)?]) as usize;
    if size < 4 {
        return Err(flatbuffers::InvalidFlatbuffer::RangeOutOfBounds {
            range: position..position.saturating_add(4),
            error_trace: Default::default(),
        });
    }
    verifier.range_in_buffer(position, size)?;
    Ok(())
}

pub fn check_response(call: BoxFuture<'static, HttpResponse>) -> BoxFuture<'static, HttpResponse> {
    Box::pin(async move {
        let response = call.await?;
        let headers = response.headers();

        // Let tonic handle HTTP errors and trailers-only gRPC failures.
        if response.status().is_success()
            && headers.get(http::header::CONTENT_TYPE) != Some(&CONTENT_TYPE)
            && Status::from_header_map(headers).is_none_or(|status| status.code() == tonic::Code::Ok)
        {
            return Err(Status::internal("expected a FlatBuffers gRPC response").into());
        }

        Ok(response)
    })
}

/// A finished request that owns the builder's allocation.
#[derive(Clone, Debug)]
pub struct FlatRequest<T> {
    bytes: Bytes,
    table: PhantomData<fn() -> T>,
}

impl<T> FlatRequest<T> {
    pub fn finish(mut builder: FlatBufferBuilder<'_>, root: WIPOffset<T>) -> Self {
        builder.finish_minimal(root);
        let (buffer, start) = builder.collapse();

        Self {
            bytes: Bytes::from(buffer).slice(start..),
            table: PhantomData,
        }
    }
}

impl<T> Encode for FlatRequest<T> {
    fn encode_request(mut request: Request<Self>) -> Request<Bytes> {
        request.extensions_mut().insert(FlatBuffers);
        request.map(|message| message.bytes)
    }
}

/// A generated response table, borrowed for as long as its buffer lives.
pub trait FlatTable {
    type View<'a>: Follow<'a, Inner = Self::View<'a>> + Verifiable;
}

/// One verified response, independent of the stream and its subsequent
/// messages.
#[derive(Clone)]
pub struct FlatResponse<T> {
    bytes: Bytes,
    table: PhantomData<fn() -> T>,
}

impl<T> Debug for FlatResponse<T>
where
    T: FlatTable,
    for<'a> T::View<'a>: Debug,
{
    fn fmt(&self, formatter: &mut Formatter<'_>) -> Result<(), fmt::Error> {
        self.root().fmt(formatter)
    }
}

impl<T: FlatTable> Decode for FlatResponse<T> {
    fn decode_message(bytes: Bytes) -> Result<Self, Status> {
        // Large rule sets can exceed a million tables. Bound visits to
        // shared tables by the message length, as in the Go and web codecs.
        let options = VerifierOptions {
            max_tables: bytes.len(),
            ..Default::default()
        };
        flatbuffers::root_with_opts::<T::View<'_>>(&options, &bytes)
            .map_err(|err| Status::internal(err.to_string()))?;

        Ok(Self { bytes, table: PhantomData })
    }
}

impl<T: FlatTable> FlatResponse<T> {
    pub fn root(&self) -> T::View<'_> {
        // SAFETY: Construction verified this table against the same immutable
        // bytes. The view borrows them from this response.
        unsafe { flatbuffers::root_unchecked::<T::View<'_>>(&self.bytes) }
    }
}

type RequestStream = BoxStream<'static, Bytes>;

fn encode_stream<T>(request: impl IntoStreamingRequest<Message = FlatRequest<T>>) -> Request<RequestStream> {
    let mut request = request.into_streaming_request();
    request.extensions_mut().insert(FlatBuffers);
    request.map(|messages| messages.map(|message| message.bytes).boxed())
}

impl Client {
    /// Sends a stream of FlatBuffers requests and receives one response.
    pub fn client_streaming<Req, Resp>(
        &mut self,
        request: impl IntoStreamingRequest<Message = FlatRequest<Req>>,
        method: &'static Method,
    ) -> impl Future<Output = Result<Response<FlatResponse<Resp>>, Status>> + Send + '_
    where
        Resp: FlatTable,
    {
        let call = self.client_streaming_bytes(encode_stream(request), method);

        async move { decode_response(call.await?) }
    }

    /// Sends and receives independently streamed FlatBuffers messages.
    pub fn streaming<Req, Resp>(
        &mut self,
        request: impl IntoStreamingRequest<Message = FlatRequest<Req>>,
        method: &'static Method,
    ) -> impl Future<Output = Result<Response<Streaming<FlatResponse<Resp>>>, Status>> + Send + '_
    where
        Resp: FlatTable,
    {
        let call = self.streaming_bytes(encode_stream(request), method);

        async move { Ok(call.await?.map(Streaming::new)) }
    }

    fn client_streaming_bytes(
        &mut self,
        mut request: Request<RequestStream>,
        method: &'static Method,
    ) -> BoxFuture<'_, Result<Response<Bytes>, Status>> {
        Box::pin(async move {
            let path = self
                .prepare(request.extensions_mut(), Target::Generated(method))
                .await?;

            self.grpc.client_streaming(request, path, BytesCodec).await
        })
    }

    fn streaming_bytes(
        &mut self,
        mut request: Request<RequestStream>,
        method: &'static Method,
    ) -> BoxFuture<'_, Result<Response<tonic::Streaming<Bytes>>, Status>> {
        Box::pin(async move {
            let path = self
                .prepare(request.extensions_mut(), Target::Generated(method))
                .await?;

            self.grpc.streaming(request, path, BytesCodec).await
        })
    }
}
