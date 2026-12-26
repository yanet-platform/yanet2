//! The service registry shared by discovery and the gateway command.

use flatbuffers::FlatBufferBuilder;
use serde::Serialize;
use tonic::codec::CompressionEncoding;

use crate::{
    client::{Connection, LayeredChannel, Service},
    errors::Error,
    rpc::{FlatRequest, FlatResponse},
};

mod wire {
    include!(concat!(env!("OUT_DIR"), "/gateway_client.rs"));
}

use self::wire::{controlplane::ynfb::v_1 as fb, gateway_client::GatewayClient, gateway_server::SERVICE_NAME};

pub async fn list_services(connection: &Connection, action: &'static str) -> Result<Registry, Error> {
    let mut service = Service::new(connection, SERVICE_NAME, |channel: LayeredChannel| {
        GatewayClient::new(channel)
            .send_compressed(CompressionEncoding::Zstd)
            .accept_compressed(CompressionEncoding::Zstd)
            .accept_compressed(CompressionEncoding::Gzip)
    });
    let response = service
        .unary(action, (), async |client, ()| {
            let mut builder = FlatBufferBuilder::new();
            let root = fb::ListServicesRequest::create(&mut builder, &fb::ListServicesRequestArgs {});
            client.list_services(FlatRequest::finish(builder, root)).await
        })
        .await?;
    Ok(Registry(response))
}

/// Keeps the verified response alive while callers borrow names and endpoints.
pub struct Registry(FlatResponse<fb::ListServicesResponse<'static>>);

impl Registry {
    pub fn services(&self) -> impl Iterator<Item = RegisteredBackend<'_>> {
        self.0
            .root()
            .services()
            .into_iter()
            .flatten()
            .map(RegisteredBackend::from)
    }
}

#[derive(Debug, Serialize)]
pub struct RegisteredBackend<'a> {
    pub backend: Option<BackendDesc<'a>>,
    pub last_seen_at: Option<Timestamp>,
    pub kind: BackendKind,
}

#[derive(Debug, Serialize)]
pub struct BackendDesc<'a> {
    pub name: &'a str,
    pub endpoint: &'a str,
}

#[derive(Debug, Serialize)]
pub struct Timestamp {
    pub seconds: i64,
    pub nanos: i32,
}

#[derive(Debug, Clone, Copy, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum BackendKind {
    Unspecified,
    Builtin,
    InProcess,
    External,
}

impl From<fb::BackendKind> for BackendKind {
    fn from(kind: fb::BackendKind) -> Self {
        match kind {
            fb::BackendKind::BACKEND_KIND_BUILTIN => Self::Builtin,
            fb::BackendKind::BACKEND_KIND_IN_PROCESS => Self::InProcess,
            fb::BackendKind::BACKEND_KIND_EXTERNAL => Self::External,
            _ => Self::Unspecified,
        }
    }
}

impl<'a> From<fb::RegisteredBackend<'a>> for RegisteredBackend<'a> {
    fn from(entry: fb::RegisteredBackend<'a>) -> Self {
        Self {
            backend: entry.backend().map(|backend| BackendDesc {
                name: backend.name().unwrap_or_default(),
                endpoint: backend.endpoint().unwrap_or_default(),
            }),
            last_seen_at: entry.last_seen_at().map(|instant| Timestamp {
                seconds: instant.seconds(),
                nanos: instant.nanos(),
            }),
            kind: entry.kind().into(),
        }
    }
}
