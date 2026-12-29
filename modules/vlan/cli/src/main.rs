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
struct Config {
    tci: u16,
}

impl Config {
    fn pack(&self, name: &str) -> FlatRequest<fb::UpdateConfigRequest<'static>> {
        let mut builder = FlatBufferBuilder::new();
        let name = Some(builder.create_string(name));

        let root = fb::UpdateConfigRequest::create(&mut builder, &fb::UpdateConfigRequestArgs { name, tci: self.tci });
        FlatRequest::finish(builder, root)
    }
    fn from_response(response: fb::ShowConfigResponse<'_>) -> Self {
        Self { tci: response.tci() }
    }
}

fn main() -> std::process::ExitCode {
    named_config::main()
}
