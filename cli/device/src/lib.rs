//! Clients and pipeline bindings shared by device commands and shell
//! completion.

pub mod bindings;

use clap::Command;
use clap_complete::engine::CompletionCandidate;
use flatbuffers::FlatBufferBuilder;
use tonic::codec::CompressionEncoding;
use ync::{client::LayeredChannel, completion, rpc::FlatRequest};

mod wire {
    include!(concat!(env!("OUT_DIR"), "/devices_client.rs"));
}

pub use self::wire::device_service_server::SERVICE_NAME;

/// Plain device RPCs.
pub mod plain {
    pub use crate::wire::{
        device_plain_service_client::DevicePlainServiceClient, device_plain_service_server::SERVICE_NAME,
        devices::plain::controlplane::plainfb::v_1 as fb,
    };
}

/// Traffic generator RPCs.
pub mod trafgen {
    pub use crate::wire::{
        devices::trafgen::controlplane::trafgenfb::v_1 as fb, trafgen_service_client::TrafgenServiceClient,
        trafgen_service_server::SERVICE_NAME,
    };
}

/// VLAN device RPCs.
pub mod vlan {
    pub use crate::wire::{
        device_vlan_service_client::DeviceVlanServiceClient, device_vlan_service_server::SERVICE_NAME,
        devices::vlan::controlplane::vlanfb::v_1 as fb,
    };
}

/// VXLAN device RPCs.
pub mod vxlan {
    pub use crate::wire::{
        device_vxlan_service_client::DeviceVxlanServiceClient, device_vxlan_service_server::SERVICE_NAME,
        devices::vxlan::controlplane::vxlanfb::v_1 as fb,
    };
}

use self::wire::{controlplane::ynfb::v_1 as fb, device_service_client::DeviceServiceClient};

/// Shares compression settings across interactive and completion requests.
pub fn client(channel: LayeredChannel) -> DeviceServiceClient<LayeredChannel> {
    DeviceServiceClient::new(channel)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

/// Requests the full registry in slot order.
pub fn list_request() -> FlatRequest<fb::ListDevicesRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = fb::ListDevicesRequest::create(&mut builder, &fb::ListDevicesRequestArgs {});
    FlatRequest::finish(builder, root)
}

/// Addresses the device by its exact registry name.
pub fn delete_request(name: &str) -> FlatRequest<fb::DeleteDeviceRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let name = builder.create_string(name);
    let root = fb::DeleteDeviceRequest::create(&mut builder, &fb::DeleteDeviceRequestArgs { name: Some(name) });
    FlatRequest::finish(builder, root)
}

/// Completes names for one device type or the entire registry.
pub fn candidates(command: impl FnOnce() -> Command, device_type: Option<&str>) -> Vec<CompletionCandidate> {
    completion::candidates(command, client, async move |mut client| {
        let response = client.list(list_request()).await?.into_inner();
        Ok(names(response.root(), device_type))
    })
}

fn names(response: fb::ListDevicesResponse<'_>, device_type: Option<&str>) -> Vec<String> {
    response
        .ids()
        .unwrap_or_default()
        .iter()
        .filter(|device| device_type.is_none_or(|kind| device.type_() == Some(kind)))
        .map(|device| device.name().unwrap_or_default().to_owned())
        .collect()
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;
    use crate::wire::common::commonfb::v_1 as common;

    #[test]
    fn test_device_json_and_completion_keep_registry_order_and_exact_names() {
        let mut builder = FlatBufferBuilder::new();
        let ids = [("plain", "port", 0), ("vlan", "\u{feff}port", 9)].map(|(kind, name, index)| {
            let type_ = Some(builder.create_string(kind));
            let name = Some(builder.create_string(name));
            fb::DeviceId::create(&mut builder, &fb::DeviceIdArgs { type_, name, index })
        });
        let ids = Some(builder.create_vector(&ids));
        let root = fb::ListDevicesResponse::create(&mut builder, &fb::ListDevicesResponseArgs { ids });
        builder.finish_minimal(root);
        let response = flatbuffers::root::<fb::ListDevicesResponse>(builder.finished_data()).unwrap();

        assert_eq!(
            json!({"ids":[
                {"type":"plain","name":"port","index":0},
                {"type":"vlan","name":"\u{feff}port","index":9}
            ]}),
            serde_json::to_value(response).unwrap()
        );
        assert_eq!(vec!["port", "\u{feff}port"], names(response, None));
        assert_eq!(vec!["\u{feff}port"], names(response, Some("vlan")));
    }

    #[test]
    fn test_device_json_keeps_empty_ids_array() {
        let mut builder = FlatBufferBuilder::new();
        let root = fb::ListDevicesResponse::create(&mut builder, &fb::ListDevicesResponseArgs::default());
        builder.finish_minimal(root);
        let response = flatbuffers::root::<fb::ListDevicesResponse>(builder.finished_data()).unwrap();
        assert_eq!(json!({"ids":[]}), serde_json::to_value(response).unwrap());
    }

    /// Verifies that absent vectors serialize as empty arrays.
    #[test]
    fn test_plain_json_keeps_empty_directions() {
        use crate::plain::fb::{ShowDevicePlainResponse, ShowDevicePlainResponseArgs};

        let mut builder = FlatBufferBuilder::new();
        let device = common::Device::create(&mut builder, &common::DeviceArgs::default());
        let root = ShowDevicePlainResponse::create(&mut builder, &ShowDevicePlainResponseArgs { device: Some(device) });
        builder.finish_minimal(root);
        let response = flatbuffers::root::<ShowDevicePlainResponse>(builder.finished_data()).unwrap();
        assert_eq!(
            json!({"device":{"input":[],"output":[]}}),
            serde_json::to_value(response).unwrap()
        );
    }

    /// Verifies that absent vectors serialize as empty arrays and VID zero is
    /// preserved.
    #[test]
    fn test_vlan_json_keeps_empty_directions() {
        use crate::vlan::fb::{ShowDeviceVlanResponse, ShowDeviceVlanResponseArgs};

        let mut builder = FlatBufferBuilder::new();
        let device = common::Device::create(&mut builder, &common::DeviceArgs::default());
        let root = ShowDeviceVlanResponse::create(
            &mut builder,
            &ShowDeviceVlanResponseArgs { device: Some(device), vlan: 0 },
        );
        builder.finish_minimal(root);
        let response = flatbuffers::root::<ShowDeviceVlanResponse>(builder.finished_data()).unwrap();
        assert_eq!(
            json!({"device":{"input":[],"output":[]},"vlan":0}),
            serde_json::to_value(response).unwrap()
        );
    }

    /// Verifies that a tunnel with no binding table keeps a null device and
    /// that the default VNI is visible to JSON consumers.
    #[test]
    fn test_vxlan_json_preserves_absent_device_and_zero_vni() {
        use crate::vxlan::fb::{GetDeviceVxlanResponse, GetDeviceVxlanResponseArgs};

        let mut builder = FlatBufferBuilder::new();
        let args = GetDeviceVxlanResponseArgs {
            name: Some(builder.create_string("tun0")),
            device: None,
            vni: 0,
            dst_port: 4789,
            src_mac: Some(builder.create_string("02:00:00:00:00:01")),
            dst_mac: Some(builder.create_string("02:00:00:00:00:02")),
            src_ip: Some(builder.create_string("10.0.0.1")),
            dst_ip: Some(builder.create_string("10.0.0.2")),
        };
        let root = GetDeviceVxlanResponse::create(&mut builder, &args);
        builder.finish_minimal(root);
        let response = flatbuffers::root::<GetDeviceVxlanResponse>(builder.finished_data()).unwrap();
        assert_eq!(
            json!({
                "name":"tun0", "device":null, "vni":0, "dst_port":4789,
                "src_mac":"02:00:00:00:00:01", "dst_mac":"02:00:00:00:00:02",
                "src_ip":"10.0.0.1", "dst_ip":"10.0.0.2",
            }),
            serde_json::to_value(response).unwrap()
        );
    }
}
