use core::{net::Ipv6Addr, time::Duration};

use clap::{CommandFactory, Parser};
use clap_complete::engine::CompletionCandidate;
use flatbuffers::FlatBufferBuilder;
use serde::{Serialize, Serializer};
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    completion, display,
    errors::Error,
    output,
    rpc::FlatRequest,
};

mod args;

mod wire {
    include!(concat!(env!("OUT_DIR"), "/fwstate_client.rs"));
}

use self::{
    args::{DeleteCmd, ModeCmd, ShowCmd, UpdateCmd},
    wire::{
        common::commonfb::v_1::IPv6Address, fw_state_service_client::FwStateServiceClient,
        fw_state_service_server::SERVICE_NAME, modules::fwstate::controlplane::fwstatefb::v_1 as fb,
    },
};

impl From<Ipv6Addr> for IPv6Address {
    fn from(address: Ipv6Addr) -> Self {
        let bits = address.to_bits();
        Self::new((bits >> 64) as u64, bits as u64)
    }
}

impl From<&IPv6Address> for Ipv6Addr {
    fn from(address: &IPv6Address) -> Self {
        Self::from_bits(u128::from(address.hi()) << 64 | u128::from(address.lo()))
    }
}

impl Serialize for IPv6Address {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.collect_str(&Ipv6Addr::from(self))
    }
}

impl Serialize for fb::SyncMode {
    fn serialize<S: Serializer>(&self, serializer: S) -> Result<S::Ok, S::Error> {
        serializer.serialize_str(self.variant_name().unwrap_or("UNKNOWN"))
    }
}

impl From<&args::SyncEndpoint> for fb::SyncEndpoint {
    fn from(endpoint: &args::SyncEndpoint) -> Self {
        Self::new(&endpoint.src.into(), &endpoint.dst.into(), u32::from(endpoint.port))
    }
}

impl From<&args::SyncListenEndpoint> for fb::SyncListenEndpoint {
    fn from(listener: &args::SyncListenEndpoint) -> Self {
        Self::new(&listener.dst.into(), u32::from(listener.port))
    }
}

fn client(channel: LayeredChannel) -> FwStateServiceClient<LayeredChannel> {
    FwStateServiceClient::new(channel)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

/// Manages fwstate module configs.
#[derive(Debug, Clone, Parser)]
#[command(version = ync::version(), about)]
#[command(flatten_help = true)]
pub struct Cmd {
    /// Manage fwstate-receive listeners instead of local state and emission.
    #[arg(long, global = true)]
    pub receive: bool,
    #[clap(subcommand)]
    pub mode: ModeCmd,
    #[command(flatten)]
    pub globals: GlobalArgs,
}

/// Renders a stored nanosecond timeout as the milliseconds an operator reads.
///
/// Zero is a meaningful setting here, so a value below a millisecond keeps
/// its remainder rather than truncating into one.
fn format_timeout_millis(nanos: u64) -> String {
    const NANOS_PER_MILLI: u64 = 1_000_000;

    let millis = nanos / NANOS_PER_MILLI;
    let remainder = nanos % NANOS_PER_MILLI;
    if remainder == 0 {
        return millis.to_string();
    }

    let fraction = format!("{remainder:06}");
    format!("{millis}.{}", fraction.trim_end_matches('0'))
}

/// Lays out one stored configuration for a human reader.
fn config_block(response: &fb::ShowConfigResponse<'_>) -> display::KeyValue {
    let mut block = display::KeyValue::new()
        .row("name", response.name().unwrap_or_default())
        .row("map name v4", response.map_name_v4().unwrap_or_default())
        .row("map name v6", response.map_name_v6().unwrap_or_default());

    let Some(sync_config) = response.sync_config() else {
        return block;
    };

    for (idx, endpoint) in sync_config.endpoints().unwrap_or_default().iter().enumerate() {
        block = block
            .row(&format!("endpoint {idx} src addr"), Ipv6Addr::from(endpoint.src_addr()))
            .row(&format!("endpoint {idx} dst addr"), Ipv6Addr::from(endpoint.dst_addr()))
            .row(&format!("endpoint {idx} port"), endpoint.port());
        if let Some(targets) = sync_config.endpoint_targets().filter(|targets| idx < targets.len()) {
            let target = targets.get(idx);
            if let Some(device) = target.device() {
                block = block.row(&format!("endpoint {idx} device"), device).row(
                    &format!("endpoint {idx} mode"),
                    target.mode().variant_name().unwrap_or("UNKNOWN"),
                );
            }
        }
    }
    for (idx, listener) in sync_config.listeners().unwrap_or_default().iter().enumerate() {
        block = block
            .row(&format!("listener {idx} dst addr"), Ipv6Addr::from(listener.dst_addr()))
            .row(&format!("listener {idx} port"), listener.port());
    }

    for (setting, nanos) in [
        ("tcp syn-ack timeout", sync_config.tcp_syn_ack()),
        ("tcp syn timeout", sync_config.tcp_syn()),
        ("tcp fin timeout", sync_config.tcp_fin()),
        ("tcp timeout", sync_config.tcp()),
        ("udp timeout", sync_config.udp()),
        ("default timeout", sync_config.default()),
        ("sync suppress timeout", sync_config.sync_suppress_timeout()),
    ] {
        block = block.row(
            setting,
            format!("{} ms", format_timeout_millis(nanos.unwrap_or_default())),
        );
    }

    block.row("sync mtu", effective_sync_mtu(sync_config.sync_mtu()))
}

/// Sync MTU the dataplane applies: an absent or zero value selects 1500.
fn effective_sync_mtu(sync_mtu: Option<u32>) -> u32 {
    const DEFAULT_SYNC_MTU: u32 = 1500;

    match sync_mtu {
        None | Some(0) => DEFAULT_SYNC_MTU,
        Some(mtu) => mtu,
    }
}

fn timeout(value: Option<Duration>) -> Result<Option<u64>, String> {
    value
        .map(|duration| u64::try_from(duration.as_nanos()))
        .transpose()
        .map_err(|_| "timeout exceeds 64 bits".to_owned())
}

/// The CLI always replaces all lists. Omitted scalar flags and map names
/// keep their stored values, while an explicit empty name unlinks a map.
fn update_request(cmd: &UpdateCmd, receive: bool) -> Result<FlatRequest<fb::UpdateConfigRequest<'static>>, String> {
    let mut builder = FlatBufferBuilder::new();
    let endpoint_targets = if cmd.sync_endpoint.iter().any(|endpoint| endpoint.target.is_some()) {
        let targets: Vec<_> = cmd
            .sync_endpoint
            .iter()
            .map(|endpoint| {
                let (mode, device) = match &endpoint.target {
                    Some(args::SyncTarget::Input(device)) => (fb::SyncMode::IN, Some(builder.create_string(device))),
                    Some(args::SyncTarget::Output(device)) => (fb::SyncMode::OUT, Some(builder.create_string(device))),
                    None => (fb::SyncMode::PIPELINE, None),
                };
                fb::SyncTarget::create(&mut builder, &fb::SyncTargetArgs { device, mode })
            })
            .collect();
        Some(builder.create_vector(&targets))
    } else {
        None
    };
    let settings = fb::SyncConfigArgs {
        endpoint_targets,
        endpoints: Some(builder.create_vector_from_iter(cmd.sync_endpoint.iter().map(fb::SyncEndpoint::from))),
        listeners: Some(builder.create_vector_from_iter(cmd.listen_endpoint.iter().map(fb::SyncListenEndpoint::from))),
        tcp_syn_ack: timeout(cmd.tcp_syn_ack)?,
        tcp_syn: timeout(cmd.tcp_syn)?,
        tcp_fin: timeout(cmd.tcp_fin)?,
        tcp: timeout(cmd.tcp)?,
        udp: timeout(cmd.udp)?,
        default: timeout(cmd.default)?,
        sync_suppress_timeout: timeout(cmd.sync_suppress_timeout)?,
        sync_mtu: cmd.sync_mtu.map(u32::from),
    };
    let request = fb::UpdateConfigRequestArgs {
        receive,
        name: Some(builder.create_string(&cmd.config_name)),
        map_name_v4: cmd.map_name_v4.as_deref().map(|name| builder.create_string(name)),
        map_name_v6: cmd.map_name_v6.as_deref().map(|name| builder.create_string(name)),
        sync_config: Some(fb::SyncConfig::create(&mut builder, &settings)),
    };
    let root = fb::UpdateConfigRequest::create(&mut builder, &request);
    Ok(FlatRequest::finish(builder, root))
}

fn list_request(receive: bool) -> FlatRequest<fb::ListConfigsRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = fb::ListConfigsRequest::create(&mut builder, &fb::ListConfigsRequestArgs { receive });
    FlatRequest::finish(builder, root)
}

type FWStateService = Service<FwStateServiceClient<LayeredChannel>>;

async fn list_configs(receive: bool, service: &mut FWStateService) -> Result<(), Error> {
    let response = service
        .unary("list", list_request(receive), async |client, request| {
            client.list_configs(request).await
        })
        .await?;

    let configs = response.root().configs().unwrap_or_default();
    output::data(
        || configs,
        || {
            display::print_names_with_hint(
                configs.iter(),
                format_args!("No FWState configurations found."),
                format_args!(
                    "provision maps with 'yanet-cli-fwstatemap create --name <map> --kind <v4|v6>', then create a config with 'yanet-cli-fwstate update --name <name> --map-name-v4 <map> --map-name-v6 <map>'"
                ),
            )
        },
    );

    Ok(())
}

async fn show_config(receive: bool, service: &mut FWStateService, cmd: ShowCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let name = Some(builder.create_string(&cmd.config_name));
    let root = fb::ShowConfigRequest::create(
        &mut builder,
        &fb::ShowConfigRequestArgs {
            name,
            ok_if_not_found: false,
            receive,
        },
    );
    let response = service
        .unary_with(
            "show",
            FlatRequest::finish(builder, root),
            service.not_found("show", &format!("config '{}'", cmd.config_name)),
            async |client, request| client.show_config(request).await,
        )
        .await?;

    let response = response.root();
    output::data(|| response, || config_block(&response).print());

    Ok(())
}

async fn delete_config(receive: bool, service: &mut FWStateService, cmd: DeleteCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let name = Some(builder.create_string(&cmd.config_name));
    let root = fb::DeleteConfigRequest::create(&mut builder, &fb::DeleteConfigRequestArgs { name, receive });
    service
        .unary_with(
            "delete",
            FlatRequest::finish(builder, root),
            service.not_found("delete", &format!("config '{}'", cmd.config_name)),
            async |client, request| client.delete_config(request).await,
        )
        .await?;

    output::success("delete", format_args!("Deleted config '{}'.", cmd.config_name));

    Ok(())
}

async fn update_config(receive: bool, service: &mut FWStateService, cmd: &UpdateCmd) -> Result<(), Error> {
    let request = update_request(cmd, receive).map_err(|err| service.invalid("update", err))?;
    service
        .unary("update", request, async |client, request| {
            client.update_config(request).await
        })
        .await?;

    output::success("update", format_args!("Updated config '{}'.", cmd.config_name));

    Ok(())
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.action();
    let mut service = Service::connect_for(&cmd.globals.connection, action, SERVICE_NAME, client).await?;

    let receive = cmd.receive;
    match cmd.mode {
        ModeCmd::List => list_configs(receive, &mut service).await,
        ModeCmd::Delete(cmd) => delete_config(receive, &mut service, cmd).await,
        ModeCmd::Update(cmd) => update_config(receive, &mut service, &cmd).await,
        ModeCmd::Show(cmd) => show_config(receive, &mut service, cmd).await,
    }
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

fn config_candidates() -> Vec<CompletionCandidate> {
    completion::candidates(Cmd::command, client, async move |mut client| {
        let receive = std::env::args_os().any(|arg| arg == "--receive");
        let response = client.list_configs(list_request(receive)).await?.into_inner();
        Ok(response
            .root()
            .configs()
            .unwrap_or_default()
            .iter()
            .map(str::to_owned)
            .collect())
    })
}

#[cfg(test)]
mod tests {
    use core::assert_matches;

    use serde_json::json;
    use tonic::Request;
    use ync::rpc::Encode;

    use super::*;

    #[test]
    fn test_receive_flag_selects_receiver_for_listener_update() {
        let args = ["update", "--name", "peer", "--listen-endpoint", "ff02::1:9999"];
        let cmd = Cmd::try_parse_from(["fwstate", "--receive"].into_iter().chain(args)).unwrap();
        assert!(cmd.receive);
        let ModeCmd::Update(update) = cmd.mode else {
            panic!("expected update")
        };
        let bytes =
            FlatRequest::encode_request(Request::new(update_request(&update, cmd.receive).unwrap())).into_inner();
        let request = flatbuffers::root::<fb::UpdateConfigRequest<'_>>(bytes.as_ref()).unwrap();
        assert!(request.receive());
        assert_eq!(1, request.sync_config().unwrap().listeners().unwrap().len());
    }

    /// Returns the request bytes the gRPC client would send.
    fn encoded(cmd: &UpdateCmd) -> impl AsRef<[u8]> + use<> {
        FlatRequest::encode_request(Request::new(update_request(cmd, false).unwrap())).into_inner()
    }

    /// Update command carrying only the config name and optional map names.
    fn update_cmd(config_name: &str, map_name_v4: Option<&str>, map_name_v6: Option<&str>) -> UpdateCmd {
        UpdateCmd {
            config_name: config_name.to_string(),
            map_name_v4: map_name_v4.map(str::to_string),
            map_name_v6: map_name_v6.map(str::to_string),
            sync_endpoint: Vec::new(),
            listen_endpoint: Vec::new(),
            tcp_syn_ack: None,
            tcp_syn: None,
            tcp_fin: None,
            tcp: None,
            udp: None,
            default: None,
            sync_suppress_timeout: None,
            sync_mtu: None,
        }
    }

    /// Reply with two named maps and no sync settings.
    fn show_response(name: &str, map_name_v4: &str, map_name_v6: &str) -> FlatBufferBuilder<'static> {
        let mut builder = FlatBufferBuilder::new();
        let response = fb::ShowConfigResponseArgs {
            receive: false,
            name: Some(builder.create_string(name)),
            map_name_v4: Some(builder.create_string(map_name_v4)),
            map_name_v6: Some(builder.create_string(map_name_v6)),
            sync_config: None,
        };
        let root = fb::ShowConfigResponse::create(&mut builder, &response);
        builder.finish_minimal(root);
        builder
    }

    #[test]
    fn test_format_timeout_millis_whole_milliseconds() {
        assert_eq!("120000", format_timeout_millis(120_000_000_000));
        assert_eq!("16000", format_timeout_millis(16_000_000_000));
        assert_eq!("1", format_timeout_millis(1_000_000));
    }

    #[test]
    fn test_format_timeout_millis_zero_stays_zero() {
        assert_eq!("0", format_timeout_millis(0));
    }

    #[test]
    fn test_format_timeout_millis_below_a_millisecond_keeps_its_remainder() {
        assert_eq!("0.5", format_timeout_millis(500_000));
        assert_eq!("0.001", format_timeout_millis(1_000));
        assert_eq!("0.000001", format_timeout_millis(1));
    }

    #[test]
    fn test_format_timeout_millis_fractional_milliseconds() {
        assert_eq!("1.5", format_timeout_millis(1_500_000));
        assert_eq!("60000.1", format_timeout_millis(60_000_100_000));
    }

    #[test]
    fn test_config_block_carries_endpoints_and_converted_timeouts() {
        let mut cmd = update_cmd("fwstate0", Some("map4"), None);
        cmd.sync_endpoint = vec![
            args::SyncEndpoint {
                target: None,
                src: Ipv6Addr::LOCALHOST,
                dst: Ipv6Addr::UNSPECIFIED,
                port: 9999,
            },
            args::SyncEndpoint {
                target: Some(args::SyncTarget::Output("ring0".into())),
                src: Ipv6Addr::LOCALHOST,
                dst: Ipv6Addr::LOCALHOST,
                port: 10000,
            },
        ];
        cmd.tcp = Some(Duration::from_secs(60));
        cmd.sync_suppress_timeout = Some(Duration::ZERO);
        let bytes = encoded(&cmd);
        let response = flatbuffers::root::<fb::ShowConfigResponse>(bytes.as_ref()).unwrap();

        let block = config_block(&response);
        let rows = block.entries();
        for expected in [
            ("endpoint 0 src addr", "::1"),
            ("endpoint 0 dst addr", "::"),
            ("endpoint 0 port", "9999"),
            ("endpoint 1 src addr", "::1"),
            ("endpoint 1 dst addr", "::1"),
            ("endpoint 1 port", "10000"),
            ("endpoint 1 device", "ring0"),
            ("endpoint 1 mode", "OUT"),
            ("tcp timeout", "60000 ms"),
            ("sync suppress timeout", "0 ms"),
        ] {
            assert!(
                rows.iter()
                    .any(|(key, lines)| key == expected.0 && *lines == [expected.1]),
                "missing {expected:?} in {rows:?}"
            );
        }
        assert!(
            !rows.iter().any(|(_, lines)| lines[0].contains("60000000000")),
            "no row may carry the stored nanoseconds: {rows:?}"
        );
    }

    #[test]
    fn test_config_block_without_sync_config_omits_timeouts() {
        let response = show_response("fwstate0", "map4", "map6");
        let response = flatbuffers::root::<fb::ShowConfigResponse>(response.finished_data()).unwrap();
        let block = config_block(&response);
        let settings: Vec<&str> = block.entries().iter().map(|(key, _)| key.as_str()).collect();
        assert_eq!(vec!["name", "map name v4", "map name v6"], settings);
    }

    #[test]
    fn test_config_block_escapes_names() {
        let response = show_response("fw\nstate0", "map\u{1b}4", "map6");
        let response = flatbuffers::root::<fb::ShowConfigResponse>(response.finished_data()).unwrap();
        let block = config_block(&response);
        let values: Vec<&str> = block.entries().iter().map(|(_, lines)| lines[0].as_str()).collect();
        assert_eq!(vec!["fw\\nstate0", "map\\u{1b}4", "map6"], values);
    }

    #[test]
    fn test_update_request_without_flags_replaces_both_lists_and_omits_scalars() {
        let bytes = encoded(&update_cmd("cfg", None, None));
        let request = flatbuffers::root::<fb::UpdateConfigRequest>(bytes.as_ref()).unwrap();
        assert_eq!(None, request.map_name_v4());
        assert_eq!(None, request.map_name_v6());
        let sync = request.sync_config().unwrap();
        assert!(sync.endpoints().unwrap().is_empty());
        assert!(sync.listeners().unwrap().is_empty());
        assert_eq!(None, sync.tcp_syn_ack());
        assert_eq!(None, sync.tcp_syn());
        assert_eq!(None, sync.tcp_fin());
        assert_eq!(None, sync.tcp());
        assert_eq!(None, sync.udp());
        assert_eq!(None, sync.default());
        assert_eq!(None, sync.sync_suppress_timeout());
        assert_eq!(None, sync.sync_mtu());
    }

    #[test]
    fn test_show_json_keeps_ordered_addresses_nanoseconds_and_nulls() {
        let mut cmd = update_cmd("cfg", None, Some("map6"));
        cmd.sync_endpoint = vec![
            args::parse_sync_endpoint("fd00::1@ff02::1:9999").unwrap(),
            args::parse_sync_endpoint("fd00::1@2001:db8::2:10000").unwrap(),
        ];
        cmd.listen_endpoint = vec![
            args::parse_sync_listen_endpoint("ff02::1:9999").unwrap(),
            args::parse_sync_listen_endpoint("2001:db8::4:10001").unwrap(),
        ];
        cmd.udp = Some(Duration::from_secs(45));
        cmd.default = Some(Duration::ZERO);
        cmd.sync_mtu = Some(9000);
        let bytes = encoded(&cmd);
        let response = flatbuffers::root::<fb::ShowConfigResponse>(bytes.as_ref()).unwrap();
        assert_eq!(
            json!({
                "name": "cfg", "receive": false, "map_name_v4": "", "map_name_v6": "map6",
                "sync_config": {
                    "endpoint_targets": [],
                    "endpoints": [
                        {"src_addr":"fd00::1","dst_addr":"ff02::1","port":9999},
                        {"src_addr":"fd00::1","dst_addr":"2001:db8::2","port":10000}
                    ],
                    "listeners": [
                        {"dst_addr":"ff02::1","port":9999},
                        {"dst_addr":"2001:db8::4","port":10001}
                    ],
                    "tcp_syn_ack":null, "tcp_syn":null, "tcp_fin":null, "tcp":null,
                    "udp":45_000_000_000_u64, "default":0, "sync_suppress_timeout":null, "sync_mtu":9000
                }
            }),
            serde_json::to_value(response).unwrap()
        );
    }

    #[test]
    fn test_update_request_explicit_zero_and_empty_are_carried_as_present() {
        let mut cmd = update_cmd("cfg", Some(""), None);
        cmd.sync_suppress_timeout = Some(Duration::ZERO);
        cmd.sync_mtu = Some(0);
        let bytes = encoded(&cmd);
        let request = flatbuffers::root::<fb::UpdateConfigRequest>(bytes.as_ref()).unwrap();
        assert_eq!(Some(""), request.map_name_v4());
        assert_eq!(None, request.map_name_v6());
        let sync = request.sync_config().unwrap();
        assert_eq!(Some(0), sync.sync_suppress_timeout());
        assert_eq!(Some(0), sync.sync_mtu());
    }

    #[test]
    fn test_update_rejects_timeout_above_u64_instead_of_wrapping() {
        let mut cmd = update_cmd("cfg", None, None);
        cmd.tcp = Some(Duration::MAX);
        assert_matches!(update_request(&cmd, false), Err(_));
    }

    #[test]
    fn test_effective_sync_mtu_defaults_absent_and_zero_to_1500() {
        assert_eq!(1500, effective_sync_mtu(None));
        assert_eq!(1500, effective_sync_mtu(Some(0)));
        assert_eq!(9000, effective_sync_mtu(Some(9000)));
    }

    #[test]
    fn test_parse_sync_endpoint_accepts_bracketed_and_bare_destinations() {
        use args::SyncEndpoint as Endpoint;

        let expected = Endpoint {
            target: None,
            src: "fd00::1".parse().unwrap(),
            dst: "ff02::1".parse().unwrap(),
            port: 9999,
        };
        assert_eq!(
            Ok(expected.clone()),
            args::parse_sync_endpoint("fd00::1@[ff02::1]:9999")
        );
        assert_eq!(Ok(expected), args::parse_sync_endpoint("fd00::1@ff02::1:9999"));
    }

    #[test]
    fn test_parse_sync_listen_endpoint_accepts_bracketed_and_bare() {
        use args::SyncListenEndpoint as Listener;

        let expected = Listener {
            dst: "ff02::1".parse().unwrap(),
            port: 9999,
        };
        assert_eq!(Ok(expected.clone()), args::parse_sync_listen_endpoint("[ff02::1]:9999"));
        assert_eq!(Ok(expected), args::parse_sync_listen_endpoint("ff02::1:9999"));
        assert_matches!(args::parse_sync_listen_endpoint("ff02::1"), Err(_));
        assert_matches!(args::parse_sync_listen_endpoint("ff02::1:0"), Err(_));
    }

    #[test]
    fn test_sync_target_round_trip() {
        let mut cmd = update_cmd("cfg", None, None);
        for value in ["::1@ff02::1:9", "::1@ff02::1:9@IN: ", "::1@ff02::1:9@OUT:ring"] {
            cmd.sync_endpoint.push(args::parse_sync_endpoint(value).unwrap());
        }
        let bytes = encoded(&cmd);
        let request = flatbuffers::root::<fb::UpdateConfigRequest>(bytes.as_ref()).unwrap();
        let targets = request.sync_config().unwrap().endpoint_targets().unwrap();
        assert_eq!(targets.get(0).mode(), fb::SyncMode::PIPELINE);
        assert_eq!(targets.get(1).mode(), fb::SyncMode::IN);
        assert_eq!(targets.get(1).device(), Some(" "));
        assert_eq!(targets.get(2).mode(), fb::SyncMode::OUT);
        assert_eq!(targets.get(2).device(), Some("ring"));
        assert!(args::parse_sync_endpoint("::1@ff02::1:9@OUT:").is_err());
        assert!(args::parse_sync_endpoint("::1@ff02::1:9@BAD:ring").is_err());
    }

    #[test]
    fn test_parse_sync_endpoint_rejects_incomplete_values() {
        for input in [
            "ff02::1:9999",
            "fd00::1@ff02::1",
            "fd00::1@ff02::1:0",
            "fd00::1@ff02::1:99999",
            "fd00::1@not-an-addr:9999",
        ] {
            assert_matches!(args::parse_sync_endpoint(input), Err(_));
        }
    }
}
