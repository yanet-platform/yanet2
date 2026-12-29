use flatbuffers::FlatBufferBuilder;
use serde::{Deserialize, Serialize};
use ync::rpc::FlatRequest;
#[path = "../../../../cli/named_config.rs"]
mod named_config;

mod wire {
    include!(concat!(env!("OUT_DIR"), "/trafgen_client.rs"));
}
use self::wire::{
    modules::trafgen::controlplane::trafgenfb::v_1 as fb,
    trafgen_service_client::TrafgenServiceClient as ServiceClient, trafgen_service_server::SERVICE_NAME,
};

#[derive(Deserialize, Serialize)]
#[serde(deny_unknown_fields)]
struct Config {
    rate_pps: u64,
    lengths: Vec<u32>,
    data: Vec<u8>,
}

impl Config {
    fn pack(&self, name: &str) -> FlatRequest<fb::UpdateConfigRequest<'static>> {
        let mut builder = FlatBufferBuilder::new();
        let name = Some(builder.create_string(name));
        let data = Some(builder.create_vector(&self.data));
        let lengths = Some(builder.create_vector(&self.lengths));
        let settings = Some(fb::Settings::create(
            &mut builder,
            &fb::SettingsArgs {
                rate_pps: self.rate_pps,
                data,
                lengths,
            },
        ));
        let root = fb::UpdateConfigRequest::create(&mut builder, &fb::UpdateConfigRequestArgs { name, settings });
        FlatRequest::finish(builder, root)
    }
    fn from_response(response: fb::ShowConfigResponse<'_>) -> Self {
        let settings = response.settings();
        Self {
            rate_pps: settings.rate_pps(),
            lengths: settings.lengths().unwrap_or_default().iter().collect(),
            data: settings.data().unwrap_or_default().bytes().to_vec(),
        }
    }
}

fn main() -> std::process::ExitCode {
    named_config::main()
}
