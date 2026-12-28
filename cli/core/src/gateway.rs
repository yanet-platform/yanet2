//! The service registry shared by discovery and the gateway command.

use flatbuffers::{FlatBufferBuilder, ForwardsUOffset, Vector};
use serde::{Serialize, Serializer};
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
pub use self::{
    fb::{BackendKind, RegisteredBackend},
    wire::common::commonfb::v_1::Timestamp,
};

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
    pub fn services(&self) -> Vector<'_, ForwardsUOffset<RegisteredBackend<'_>>> {
        self.0.root().services().unwrap_or_default()
    }
}

impl Serialize for BackendKind {
    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
    where
        S: Serializer,
    {
        serializer.serialize_str(match *self {
            Self::BACKEND_KIND_BUILTIN => "builtin",
            Self::BACKEND_KIND_IN_PROCESS => "in_process",
            Self::BACKEND_KIND_EXTERNAL => "external",
            _ => "unspecified",
        })
    }
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    #[test]
    fn test_registry_json_keeps_backend_names_and_unknown_kind_fallback() {
        let mut builder = FlatBufferBuilder::new();
        let name = builder.create_string("route");
        let backend = fb::BackendDesc::create(&mut builder, &fb::BackendDescArgs { name: Some(name), endpoint: None });
        let known = RegisteredBackend::create(
            &mut builder,
            &fb::RegisteredBackendArgs {
                backend: Some(backend),
                last_seen_at: Some(&Timestamp::new(1, 2)),
                kind: BackendKind::BACKEND_KIND_IN_PROCESS,
            },
        );
        let unknown = RegisteredBackend::create(
            &mut builder,
            &fb::RegisteredBackendArgs {
                kind: BackendKind(99),
                ..Default::default()
            },
        );
        let services = builder.create_vector(&[known, unknown]);
        let response =
            fb::ListServicesResponse::create(&mut builder, &fb::ListServicesResponseArgs { services: Some(services) });
        builder.finish_minimal(response);
        let response = flatbuffers::root::<fb::ListServicesResponse<'_>>(builder.finished_data()).unwrap();

        assert_eq!(
            json!([
                {"backend": {"name": "route", "endpoint": ""}, "last_seen_at": {"seconds": 1, "nanos": 2}, "kind": "in_process"},
                {"backend": null, "last_seen_at": null, "kind": "unspecified"}
            ]),
            serde_json::to_value(response.services().unwrap()).unwrap(),
        );
    }
}
