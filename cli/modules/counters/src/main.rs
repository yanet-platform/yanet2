//! CLI for YANET "counters" module.

use bytesize::ByteSize;
use clap::Parser;
use flatbuffers::FlatBufferBuilder;
use serde::Serialize;
use tabled::Tabled;
use tonic::codec::CompressionEncoding;
use ync::{GlobalArgs, client::Service, display, errors::Error, metrics, output, rpc::FlatRequest};

mod wire {
    include!(concat!(env!("OUT_DIR"), "/counters_client.rs"));
}

use self::wire::{
    controlplane::ynfb::v_1 as fb, counters_service_client::CountersServiceClient,
    counters_service_server::SERVICE_NAME as COUNTERS_SERVICE,
};

/// Displays dataplane counters.
#[derive(Debug, Clone, Parser)]
#[command(version = ync::version(), about)]
#[command(flatten_help = true)]
pub struct Cmd {
    #[clap(subcommand)]
    pub mode: Option<ModeCmd>,
    #[command(flatten)]
    pub by_tags: ByTagsCmd,
    #[command(flatten)]
    pub globals: GlobalArgs,
}

#[derive(Debug, Clone, clap::Args, Default)]
pub struct ByTagsCmd {
    /// Counter names to show, each a whole-name glob (for example 'rx*').
    ///
    /// Uses Go path.Match syntax: *, ?, [a-z], [^a], and backslash escaping.
    /// Stars and question marks do not match slashes. Dots, braces and commas
    /// are literal. Multiple patterns are ORed; no patterns selects all names.
    /// Quote patterns in the shell.
    #[arg(value_name = "PATTERN")]
    pub names: Vec<String>,
    /// Device name to filter by.
    #[arg(long, short = 'd')]
    pub device: Option<String>,
    /// Pipeline name to filter by.
    #[arg(long, short = 'p')]
    pub pipeline: Option<String>,
    /// Function name to filter by.
    #[arg(long, short = 'f')]
    pub function: Option<String>,
    /// Chain name to filter by.
    #[arg(long, short = 'c')]
    pub chain: Option<String>,
    /// Module type to filter by.
    #[arg(long, short_alias = 't')]
    pub module_type: Option<String>,
    /// Module name to filter by.
    #[arg(long, short = 'm')]
    pub module_name: Option<String>,
    /// Owner level to filter by (device, pipeline, function, chain, module,
    /// object).
    #[arg(long)]
    pub kind: Option<String>,
}

impl From<ByTagsCmd> for FlatRequest<fb::CountersByTagsRequest<'static>> {
    fn from(cmd: ByTagsCmd) -> Self {
        let mut builder = FlatBufferBuilder::new();
        let predicates = [
            ("device", cmd.device),
            ("pipeline", cmd.pipeline),
            ("function", cmd.function),
            ("chain", cmd.chain),
            ("module_type", cmd.module_type),
            ("module_name", cmd.module_name),
            ("kind", cmd.kind),
        ];
        let mut tags = Vec::with_capacity(predicates.len());
        for (key, value) in predicates {
            if let Some(value) = value {
                let key = builder.create_string(key);
                let value = builder.create_string(&value);
                tags.push(fb::CounterTag::create(
                    &mut builder,
                    &fb::CounterTagArgs { key: Some(key), value: Some(value) },
                ));
            }
        }
        let tags = builder.create_vector(&tags);
        let query: Vec<_> = cmd.names.iter().map(|name| builder.create_string(name)).collect();
        let query = builder.create_vector(&query);
        let root = fb::CountersByTagsRequest::create(
            &mut builder,
            &fb::CountersByTagsRequestArgs { tags: Some(tags), query: Some(query) },
        );
        Self::finish(builder, root)
    }
}

#[derive(Debug, Clone, clap::Subcommand)]
pub enum ModeCmd {
    /// Show worker counters.
    Workers,
    /// Show port counters.
    Ports,
}

impl ModeCmd {
    pub fn action(&self) -> &'static str {
        match self {
            ModeCmd::Workers => "show worker counters",
            ModeCmd::Ports => "show port counters",
        }
    }
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.as_ref().map_or("show counters", ModeCmd::action);
    let mut service = Service::connect_for(&cmd.globals.connection, action, COUNTERS_SERVICE, |channel| {
        CountersServiceClient::new(channel)
            .max_decoding_message_size(256 * 1024 * 1024)
            .max_encoding_message_size(256 * 1024 * 1024)
            .send_compressed(CompressionEncoding::Zstd)
            .accept_compressed(CompressionEncoding::Zstd)
            .accept_compressed(CompressionEncoding::Gzip)
    })
    .await?;

    match cmd.mode {
        Some(ModeCmd::Workers) => {
            let response = service
                .unary(action, (), async |client, ()| {
                    let mut builder = FlatBufferBuilder::new();
                    let root = fb::WorkerCountersRequest::create(&mut builder, &fb::WorkerCountersRequestArgs {});
                    client.workers(FlatRequest::finish(builder, root)).await
                })
                .await?;
            let response = response.root();
            output::data(|| response, || format_worker_counters(response));
        }
        Some(ModeCmd::Ports) => {
            let response = service
                .unary(action, (), async |client, ()| {
                    let mut builder = FlatBufferBuilder::new();
                    let root = fb::PortCountersRequest::create(&mut builder, &fb::PortCountersRequestArgs {});
                    client.ports(FlatRequest::finish(builder, root)).await
                })
                .await?;
            let response = response.root();
            output::data(
                || response,
                || {
                    print_yaml(&response);
                    if response.ports().unwrap_or_default().is_empty() {
                        output::empty(format_args!("No port counters found."));
                    }
                },
            );
        }
        None => {
            let response = service
                .unary(action, cmd.by_tags, async |client, filters| {
                    client.by_tags(FlatRequest::from(filters)).await
                })
                .await?;
            let response = response.root();
            output::data(
                || response,
                || {
                    print_yaml(&response);
                    if response.groups().unwrap_or_default().is_empty() {
                        output::empty(format_args!("No counters found."));
                    }
                },
            );
        }
    }

    Ok(())
}

fn print_yaml(response: &impl Serialize) {
    print!(
        "{}",
        serde_yaml::to_string(response).expect("counters YAML serialization must not fail")
    );
}

/// A displayable summary row for one worker in the workers table.
#[derive(Debug, Tabled)]
struct WorkerRow {
    #[tabled(rename = "Worker")]
    worker: u32,
    #[tabled(rename = "Core")]
    core: u32,
    #[tabled(rename = "Device")]
    device: u32,
    #[tabled(rename = "Queue")]
    queue: u32,
    #[tabled(rename = "Weight")]
    weight: u32,
    #[tabled(rename = "Iterations")]
    iterations: String,
    #[tabled(rename = "RX")]
    rx: String,
    #[tabled(rename = "TX")]
    tx: String,
    #[tabled(rename = "Empty %")]
    empty_pct: String,
    #[tabled(rename = "Avg burst")]
    avg_burst: String,
    #[tabled(rename = "Remote RX")]
    remote_rx: String,
    #[tabled(rename = "Remote TX")]
    remote_tx: String,
    #[tabled(rename = "LclTX Drp")]
    local_tx_drops: String,
    #[tabled(rename = "RemTX Drp")]
    remote_tx_drops: String,
    #[tabled(rename = "RX Chn Drp")]
    rx_chained_drops: String,
    #[tabled(rename = "Disposed")]
    disposed: String,
    #[tabled(rename = "RX pool free")]
    rx_pool_free: String,
}

impl From<fb::WorkerCounter<'_>> for WorkerRow {
    fn from(worker: fb::WorkerCounter<'_>) -> Self {
        let bursts = worker.rx_bursts().unwrap_or_default();
        let total_polls: u128 = bursts.iter().map(u128::from).sum();
        let empty_polls = u128::from(bursts.iter().next().unwrap_or(0));
        let non_empty_polls = total_polls - empty_polls;

        let empty_pct = if total_polls > 0 {
            format!("{:.1}%", empty_polls as f64 / total_polls as f64 * 100.0)
        } else {
            "0.0%".to_string()
        };

        let avg_burst = if non_empty_polls > 0 {
            format!("{:.1}", worker.rx_packets() as f64 / non_empty_polls as f64)
        } else {
            "n/a".to_string()
        };

        Self {
            worker: worker.worker_idx(),
            core: worker.core_id(),
            device: worker.device_id(),
            queue: worker.queue_id(),
            weight: worker
                .assignments()
                .unwrap_or_default()
                .iter()
                .next()
                .map_or(1, |assignment| assignment.weight().max(1)),
            iterations: format_compact(worker.iterations()),
            rx: format_traffic(worker.rx_packets(), worker.rx_bytes()),
            tx: format_traffic(worker.tx_packets(), worker.tx_bytes()),
            empty_pct,
            avg_burst,
            remote_rx: format_compact(worker.remote_rx_packets()),
            remote_tx: format_compact(worker.remote_tx_packets()),
            local_tx_drops: format_compact(worker.local_tx_drops()),
            remote_tx_drops: format_compact(worker.remote_tx_drops()),
            rx_chained_drops: format_compact(worker.rx_chained_drops()),
            disposed: format_compact(worker.disposed()),
            rx_pool_free: format_rx_pool_free(worker.rx_mempool()),
        }
    }
}

fn format_traffic(packets: u64, bytes: u64) -> String {
    let packets = format_compact(packets);
    if bytes == 0 {
        return packets;
    }
    format!("{packets} ({})", ByteSize::b(bytes))
}

fn format_rx_pool_free(pool: Option<&fb::WorkerRxMempool>) -> String {
    match pool {
        None => "n/a".to_string(),
        Some(pool) => format!("{}/{}", pool.available(), pool.capacity()),
    }
}

fn format_worker_counters(response: fb::WorkerCountersResponse<'_>) {
    let workers = response.workers().unwrap_or_default();
    if workers.is_empty() {
        output::empty(format_args!("No worker counters found."));
        return;
    }

    display::print_table_from_entries(workers.iter().map(WorkerRow::from));

    for worker in workers {
        print_worker_assignments(worker);
        print_worker_histogram(worker);
    }
}

/// A single queue is already fully described by the summary row.
fn print_worker_assignments(worker: fb::WorkerCounter<'_>) {
    let assignments = worker.assignments().unwrap_or_default();
    if assignments.len() <= 1 {
        return;
    }

    print!("worker {} assignments: ", worker.worker_idx());
    for (idx, assignment) in assignments.iter().enumerate() {
        if idx != 0 {
            print!("; ");
        }
        print!(
            "device {} queue {} weight {}",
            assignment.device_id(),
            assignment.queue_id(),
            assignment.weight().max(1),
        );
    }
    println!();
}

fn print_worker_histogram(worker: fb::WorkerCounter<'_>) {
    let bursts = worker.rx_bursts().unwrap_or_default();
    if bursts.is_empty() {
        return;
    }

    println!("worker {} rx bursts", worker.worker_idx());

    let width = (bursts.len() - 1).to_string().len();
    display::print_bars(
        bursts
            .iter()
            .enumerate()
            .map(|(idx, count)| (format!("{idx:>width$}"), count)),
    );

    println!();
}

/// Format large numbers with thousand separators or K/M/G/T suffixes for very
/// large numbers
fn format_compact(n: u64) -> String {
    const THOUSAND: f64 = 1_000.0;
    const MILLION: f64 = 1_000_000.0;
    const BILLION: f64 = 1_000_000_000.0;
    const TRILLION: f64 = 1_000_000_000_000.0;

    let n_f = n as f64;

    // Use compact notation for numbers >= 100,000 to keep table width
    // manageable
    if n_f >= TRILLION {
        format!("{:.2}T", n_f / TRILLION)
    } else if n_f >= BILLION {
        format!("{:.2}G", n_f / BILLION)
    } else if n_f >= MILLION {
        format!("{:.2}M", n_f / MILLION)
    } else if n_f >= 100_000.0 {
        format!("{:.2}K", n_f / THOUSAND)
    } else {
        metrics::format_number(n)
    }
}

#[cfg(test)]
mod tests {
    use clap::Parser;
    use flatbuffers::FlatBufferBuilder;
    use serde_json::json;
    use ync::rpc::{Decode, Encode, FlatRequest, FlatResponse};

    use super::{Cmd, WorkerRow, fb, format_rx_pool_free};

    #[test]
    fn test_format_rx_pool_free_absent_pool_is_na() {
        assert_eq!("n/a", format_rx_pool_free(None));
    }

    #[test]
    fn test_format_rx_pool_free_full_pool() {
        assert_eq!(
            "16384/16384",
            format_rx_pool_free(Some(&fb::WorkerRxMempool::new(16384, 16384)))
        );
    }

    #[test]
    fn test_format_rx_pool_free_partially_used_pool() {
        assert_eq!(
            "9728/16384",
            format_rx_pool_free(Some(&fb::WorkerRxMempool::new(16384, 9728)))
        );
    }

    #[test]
    fn test_format_rx_pool_free_exhausted_pool() {
        assert_eq!(
            "0/16384",
            format_rx_pool_free(Some(&fb::WorkerRxMempool::new(16384, 0)))
        );
    }

    #[test]
    fn test_by_tags_sends_module_name_and_positional_globs_in_order() {
        let cmd = Cmd::try_parse_from(["counters", "--module-name", "edge", "input", "rx*"]).unwrap();
        let request = FlatRequest::from(cmd.by_tags);
        let bytes = FlatRequest::encode_request(tonic::Request::new(request)).into_inner();
        let request = flatbuffers::root::<fb::CountersByTagsRequest<'_>>(&bytes).unwrap();
        let tags = request.tags().unwrap();
        assert_eq!(1, tags.len());
        assert_eq!(Some("module_name"), tags.get(0).key());
        assert_eq!(Some("edge"), tags.get(0).value());
        assert_eq!(
            ["input", "rx*"],
            request.query().unwrap().iter().collect::<Vec<_>>().as_slice()
        );
    }

    #[test]
    fn test_by_tags_json_preserves_packet_and_byte_counts_and_empty_vectors() {
        let mut builder = FlatBufferBuilder::new();
        let values = builder.create_vector(&[u64::MAX, (1 << 54) + 1]);
        let instance =
            fb::CounterInstanceInfo::create(&mut builder, &fb::CounterInstanceInfoArgs { values: Some(values) });
        let instances = builder.create_vector(&[instance]);
        let name = builder.create_string("input");
        let counter = fb::CounterInfo::create(
            &mut builder,
            &fb::CounterInfoArgs {
                name: Some(name),
                instances: Some(instances),
            },
        );
        let counters = builder.create_vector(&[counter]);
        let group = fb::CounterGroup::create(
            &mut builder,
            &fb::CounterGroupArgs { tags: None, counters: Some(counters) },
        );
        let groups = builder.create_vector(&[group]);
        let root =
            fb::CountersByTagsResponse::create(&mut builder, &fb::CountersByTagsResponseArgs { groups: Some(groups) });
        builder.finish_minimal(root);
        let response = FlatResponse::<fb::CountersByTagsResponse<'static>>::decode_message(
            builder.finished_data().to_vec().into(),
        )
        .unwrap();
        assert_eq!(
            json!({"groups": [{"tags": [], "counters": [{"name": "input", "instances": [{"values": [u64::MAX, (1u64 << 54) + 1]}]}]}]}),
            serde_json::to_value(response.root()).unwrap(),
        );
    }

    #[test]
    fn test_ports_json_preserves_port_identity_and_unsigned_counters() {
        let mut builder = FlatBufferBuilder::new();
        let name = builder.create_string("rx_bytes");
        let counter = fb::PortCounter::create(&mut builder, &fb::PortCounterArgs { name: Some(name), value: u64::MAX });
        let counters = builder.create_vector(&[counter]);
        let name = builder.create_string("eth0");
        let port = fb::PortCountersGroup::create(
            &mut builder,
            &fb::PortCountersGroupArgs {
                port_id: 7,
                port_name: Some(name),
                counters: Some(counters),
            },
        );
        let ports = builder.create_vector(&[port]);
        let root = fb::PortCountersResponse::create(&mut builder, &fb::PortCountersResponseArgs { ports: Some(ports) });
        builder.finish_minimal(root);
        let response =
            FlatResponse::<fb::PortCountersResponse<'static>>::decode_message(builder.finished_data().to_vec().into())
                .unwrap();
        assert_eq!(
            json!({"ports": [{"port_id": 7, "port_name": "eth0", "counters": [{"name": "rx_bytes", "value": u64::MAX}]}]}),
            serde_json::to_value(response.root()).unwrap(),
        );
    }

    #[test]
    fn test_worker_row_reads_histogram_and_first_assignment_without_losing_large_counts() {
        let mut builder = FlatBufferBuilder::new();
        let bursts = builder.create_vector(&[u64::MAX, u64::MAX]);
        let assignments =
            builder.create_vector(&[fb::WorkerAssignment::new(3, 4, 2), fb::WorkerAssignment::new(5, 6, 9)]);
        let worker = fb::WorkerCounter::create(
            &mut builder,
            &fb::WorkerCounterArgs {
                rx_bursts: Some(bursts),
                rx_packets: u64::MAX,
                assignments: Some(assignments),
                ..Default::default()
            },
        );
        let workers = builder.create_vector(&[worker]);
        let root = fb::WorkerCountersResponse::create(
            &mut builder,
            &fb::WorkerCountersResponseArgs { workers: Some(workers) },
        );
        builder.finish_minimal(root);
        let response = FlatResponse::<fb::WorkerCountersResponse<'static>>::decode_message(
            builder.finished_data().to_vec().into(),
        )
        .unwrap();
        let row = WorkerRow::from(response.root().workers().unwrap().get(0));
        assert_eq!(2, row.weight);
        assert_eq!("50.0%", row.empty_pct);
        assert_eq!("1.0", row.avg_burst);
        let json = serde_json::to_value(response.root()).unwrap();
        assert_eq!(json!([u64::MAX, u64::MAX]), json["workers"][0]["rx_bursts"]);
        assert_eq!(
            json!({"device_id": 5, "queue_id": 6, "weight": 9}),
            json["workers"][0]["assignments"][1]
        );
    }
}
