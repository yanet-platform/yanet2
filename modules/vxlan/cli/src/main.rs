use flatbuffers::FlatBufferBuilder;
use serde::{Deserialize, Serialize};
use ync::rpc::FlatRequest;
#[path = "../../../../cli/named_config.rs"]
mod named_config;

mod wire {
    include!(concat!(env!("OUT_DIR"), "/vxlan_client.rs"));
}
use self::wire::{
    modules::vxlan::controlplane::vxlanfb::v_1 as fb, vxlan_service_client::VxlanServiceClient as ServiceClient,
    vxlan_service_server::SERVICE_NAME,
};

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Config {
    #[serde(default)]
    encapsulate: bool,
    vni: u32,
    dst_port: u16,
    #[serde(default)]
    src_mac: Option<String>,
    #[serde(default)]
    dst_mac: Option<String>,
    #[serde(default)]
    src_ip: Option<String>,
    #[serde(default)]
    dst_ip: Option<String>,
}

impl Config {
    fn pack(&self, name: &str) -> FlatRequest<fb::UpdateConfigRequest<'static>> {
        let mut builder = FlatBufferBuilder::new();
        let name = Some(builder.create_string(name));
        let src_mac = self.src_mac.as_deref().map(|v| builder.create_string(v));
        let dst_mac = self.dst_mac.as_deref().map(|v| builder.create_string(v));
        let src_ip = self.src_ip.as_deref().map(|v| builder.create_string(v));
        let dst_ip = self.dst_ip.as_deref().map(|v| builder.create_string(v));
        let settings = Some(fb::Settings::create(
            &mut builder,
            &fb::SettingsArgs {
                encapsulate: self.encapsulate,
                vni: self.vni,
                dst_port: self.dst_port,
                src_mac,
                dst_mac,
                src_ip,
                dst_ip,
            },
        ));
        let root = fb::UpdateConfigRequest::create(&mut builder, &fb::UpdateConfigRequestArgs { name, settings });
        FlatRequest::finish(builder, root)
    }
    fn from_response(response: fb::ShowConfigResponse<'_>) -> Self {
        let settings = response.settings();
        Self {
            encapsulate: settings.encapsulate(),
            vni: settings.vni(),
            dst_port: settings.dst_port(),
            src_mac: settings.src_mac().map(str::to_owned),
            dst_mac: settings.dst_mac().map(str::to_owned),
            src_ip: settings.src_ip().map(str::to_owned),
            dst_ip: settings.dst_ip().map(str::to_owned),
        }
    }
}

fn main() -> std::process::ExitCode {
    named_config::main()
}
