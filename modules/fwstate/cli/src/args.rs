use core::{
    net::{Ipv6Addr, SocketAddrV6},
    time::Duration,
};

use clap::Parser;
use clap_complete::engine::ArgValueCandidates;

/// Parse duration from string (e.g., "60s", "5m", "1h")
fn parse_duration(s: &str) -> Result<Duration, String> {
    humantime::parse_duration(s).map_err(|e| e.to_string())
}

/// One synchronization endpoint: the source stamped on emitted packets, the
/// destination, and the destination port.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SyncEndpoint {
    pub target: Option<SyncTarget>,
    pub src: Ipv6Addr,
    pub dst: Ipv6Addr,
    pub port: u16,
}

#[derive(Debug, Clone, PartialEq, Eq)]
pub enum SyncTarget {
    Input(String),
    Output(String),
}

/// Parse "DST:PORT"; accepts both "[dst]:port" and "dst:port".
fn parse_destination_port(what: &str, value: &str) -> Result<(Ipv6Addr, u16), String> {
    let (dst, port) = match value.parse::<SocketAddrV6>() {
        Ok(endpoint) => {
            if endpoint.scope_id() != 0 {
                return Err("IPv6 scope IDs are not supported".to_string());
            }
            (*endpoint.ip(), endpoint.port())
        }
        Err(_) => {
            let (dst, port) = value
                .rsplit_once(':')
                .ok_or_else(|| format!("{what} must name a port"))?;
            let dst: Ipv6Addr = dst.parse().map_err(|err| format!("invalid {what} address: {err}"))?;
            let port: u16 = port.parse().map_err(|_| format!("{what} port must be in 1..=65535"))?;
            (dst, port)
        }
    };
    if port == 0 {
        return Err(format!("{what} port must be in 1..=65535"));
    }
    Ok((dst, port))
}

/// One receive destination: incoming packets naming it by address and port
/// are claimed as external sync.
#[derive(Debug, Clone, PartialEq, Eq)]
pub struct SyncListenEndpoint {
    pub dst: Ipv6Addr,
    pub port: u16,
}

pub(crate) fn parse_sync_listen_endpoint(value: &str) -> Result<SyncListenEndpoint, String> {
    let (dst, port) = parse_destination_port("listener", value)?;
    Ok(SyncListenEndpoint { dst, port })
}

/// Parse "SRC@DST:PORT[@MODE:DEVICE]" with optional brackets around DST.
pub(crate) fn parse_sync_endpoint(value: &str) -> Result<SyncEndpoint, String> {
    let (src, rest) = value.split_once('@').ok_or("endpoint must be SRC@DST:PORT")?;
    let src: Ipv6Addr = src.parse().map_err(|err| format!("invalid source address: {err}"))?;
    let (address, target) = match rest.split_once('@') {
        None => (rest, None),
        Some((address, route)) => {
            let (mode, device) = route.split_once(':').ok_or("expected IN:DEVICE or OUT:DEVICE")?;
            if device.is_empty() {
                return Err("empty device name".into());
            }
            let target = match mode {
                "IN" => SyncTarget::Input(device.to_owned()),
                "OUT" => SyncTarget::Output(device.to_owned()),
                _ => return Err("expected IN:DEVICE or OUT:DEVICE".into()),
            };
            (address, Some(target))
        }
    };
    let (dst, port) = parse_destination_port("endpoint", address)?;
    Ok(SyncEndpoint { src, dst, port, target })
}

#[derive(Debug, Clone, Parser)]
pub enum ModeCmd {
    /// List all fwstate configurations.
    List,
    /// Delete a fwstate configuration.
    Delete(DeleteCmd),
    /// Create or update only the supplied map and sync settings.
    Update(Box<UpdateCmd>),
    /// Show fwstate configuration.
    Show(ShowCmd),
}

impl ModeCmd {
    pub(crate) fn action(&self) -> &'static str {
        match self {
            Self::List => "list",
            Self::Delete(..) => "delete",
            Self::Update(..) => "update",
            Self::Show(..) => "show",
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct DeleteCmd {
    /// The name of the fwstate config to delete.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(crate::config_candidates))]
    pub config_name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct ShowCmd {
    /// FWState config name to show.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(crate::config_candidates))]
    pub config_name: String,
}

#[derive(Debug, Clone, Parser)]
pub struct UpdateCmd {
    /// FWState config name to operate on.
    #[arg(long = "name", short = 'n', add = ArgValueCandidates::new(crate::config_candidates))]
    pub config_name: String,

    /// Name of the published V4 fwstate-map to link; empty unlinks it.
    #[arg(long)]
    pub map_name_v4: Option<String>,

    /// Name of the published V6 fwstate-map to link; empty unlinks it.
    #[arg(long)]
    pub map_name_v6: Option<String>,

    /// Synchronization endpoint (e.g., "fd00::1@ff02::1:9999"): packets are
    /// emitted from the source toward the destination port. Repeatable; the
    /// update always replaces the whole list, so an update naming none
    /// clears it. Named --sync-endpoint because the shared global
    /// --endpoint names the gateway.
    /// Append @IN:DEVICE or @OUT:DEVICE to send this copy to a device
    /// instead of continuing through the current chain.
    #[arg(long = "sync-endpoint", value_name = "SRC@DST:PORT[@MODE:DEVICE]", value_parser = parse_sync_endpoint)]
    pub sync_endpoint: Vec<SyncEndpoint>,

    /// Requires --receive. Incoming packets (e.g., "ff02::1:9999")
    /// naming this destination and port are claimed as external sync.
    /// Repeatable; the update always replaces the whole list, so an update
    /// naming none clears it.
    #[arg(
        long = "listen-endpoint",
        value_name = "DST:PORT",
        value_parser = parse_sync_listen_endpoint
    )]
    pub listen_endpoint: Vec<SyncListenEndpoint>,

    /// TCP SYN-ACK timeout (e.g., "60s", "5m", "1h").
    #[arg(long, value_parser = parse_duration)]
    pub tcp_syn_ack: Option<Duration>,

    /// TCP SYN timeout (e.g., "60s", "5m", "1h").
    #[arg(long, value_parser = parse_duration)]
    pub tcp_syn: Option<Duration>,

    /// TCP FIN timeout (e.g., "60s", "5m", "1h").
    #[arg(long, value_parser = parse_duration)]
    pub tcp_fin: Option<Duration>,

    /// TCP established timeout (e.g., "60s", "5m", "1h").
    #[arg(long, value_parser = parse_duration)]
    pub tcp: Option<Duration>,

    /// UDP timeout (e.g., "60s", "5m", "1h").
    #[arg(long, value_parser = parse_duration)]
    pub udp: Option<Duration>,

    /// Default timeout (e.g., "60s", "5m", "1h").
    #[arg(long, value_parser = parse_duration)]
    pub default: Option<Duration>,

    /// Sync suppression window: skip redundant state-sync refreshes whose
    /// new expiry lands within this window of the current one (e.g., "8s").
    ///
    /// Omitted keeps the current window; zero disables suppression.
    #[arg(long, value_parser = parse_duration)]
    pub sync_suppress_timeout: Option<Duration>,

    /// Largest emitted sync packet in bytes, IPv6 and UDP headers included;
    /// it bounds how many frames one packet batches, as does the mbuf data
    /// room. Zero selects 1500; a nonzero value must be at least 104.
    #[arg(long)]
    pub sync_mtu: Option<u16>,
}
