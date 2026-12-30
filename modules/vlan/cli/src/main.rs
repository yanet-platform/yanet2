use flatbuffers::FlatBufferBuilder;
use serde::{Deserialize, Serialize};
use ync::rpc::FlatRequest;
#[path = "../../../../cli/named_config.rs"]
mod named_config;

mod wire {
    include!(concat!(env!("OUT_DIR"), "/vlan_client.rs"));
}
use self::wire::{
    modules::vlan::controlplane::vlanfb::v_1 as fb, vlan_service_client::VlanServiceClient as ServiceClient,
    vlan_service_server::SERVICE_NAME,
};

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct DeviceTag {
    device: String,
    tci: u16,
}

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Config {
    #[serde(skip_serializing_if = "Option::is_none")]
    tci: Option<u16>,
    #[serde(default, skip_serializing_if = "Vec::is_empty")]
    devices: Vec<DeviceTag>,
}

impl Config {
    fn pack(&self, name: &str) -> FlatRequest<fb::UpdateConfigRequest<'static>> {
        let mut builder = FlatBufferBuilder::new();
        let name = Some(builder.create_string(name));

        let tags: Vec<_> = self
            .devices
            .iter()
            .map(|tag| {
                let device = Some(builder.create_string(&tag.device));
                fb::DeviceTag::create(&mut builder, &fb::DeviceTagArgs { device, tci: tag.tci })
            })
            .collect();
        let devices = Some(builder.create_vector(&tags));
        let root = fb::UpdateConfigRequest::create(
            &mut builder,
            &fb::UpdateConfigRequestArgs { name, tci: self.tci, devices },
        );
        FlatRequest::finish(builder, root)
    }
    fn from_response(response: fb::ShowConfigResponse<'_>) -> Self {
        Self {
            tci: response.tci(),
            devices: response
                .devices()
                .into_iter()
                .flatten()
                .map(|tag| DeviceTag {
                    device: tag.device().unwrap_or_default().to_owned(),
                    tci: tag.tci(),
                })
                .collect(),
        }
    }
}

fn main() -> std::process::ExitCode {
    named_config::main()
}
