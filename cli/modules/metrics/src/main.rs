//! Generic metrics probe CLI.

use clap::{CommandFactory, Parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use metrics_client::{Labels, Metrics, fb};
use tabled::Tabled;
use ync::{
    GlobalArgs,
    client::{self, Connection},
    discovery::Family,
    display,
    errors::Error,
    metrics::Label,
    output,
};

/// The family of metrics services this CLI probes and discovers.
const METRICS: Family = Family::new("MetricsService", "metrics", "metrics");

/// Reads metrics of the gateway services.
///
/// Connects to the gateway and invokes `/<FQN>/GetMetrics` using tonic's
/// dynamic dispatcher with the shared FlatBuffers message types. No
/// per-service generated client is needed. The service to probe is resolved
/// against the gateway registry. A single service's metrics can already be a
/// large payload, so naming none is a usage error whose hint lists the
/// available services rather than dumping them all.
#[derive(Debug, Clone, Parser)]
#[command(version = ync::version(), about)]
#[command(flatten_help = true)]
pub struct Cmd {
    /// Metrics service to probe: either a fully-qualified gRPC service name
    /// (e.g. `operators.route.operatorfb.v1.MetricsService`) or a short
    /// alias matched against the discovered services (e.g. `route`).
    ///
    /// Omitting it lists the available services as a usage error.
    #[arg(value_name = "SERVICE", add = ArgValueCandidates::new(service_candidates))]
    pub name: Option<String>,
    /// Server-side tag filter: `NAME=VALUE`, repeatable — a metric is
    /// returned only if it satisfies every tag (logical AND).
    ///
    /// An empty `VALUE` requires the label to be absent, `*` requires it to
    /// be present with any value, and any other string requires an exact
    /// value match. Shells typically expand `*`, so quote it, e.g.
    /// `--tag 'config=*'`.
    #[arg(long = "tag", short = 't', value_name = "NAME=VALUE", global = true)]
    pub tags: Vec<String>,
    #[command(flatten)]
    pub globals: GlobalArgs,
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

/// Run the metrics probe against the named service.
///
/// A service must be named: probing every one is never attempted, since a
/// single service can already emit an enormous number of metrics. Naming
/// none is therefore a usage error whose hint lists the services to choose
/// from.
async fn run(cmd: Cmd) -> Result<(), Error> {
    let Some(name) = cmd.name.clone() else {
        return Err(require_service(&cmd).await);
    };

    let endpoint = client::resolve_label(&cmd.globals.connection, "metrics")?;

    METRICS.require_name(&endpoint, &name)?;

    let tags = cmd
        .tags
        .iter()
        .map(|entry| parse_tag(entry))
        .collect::<Result<Vec<_>, String>>()
        .map_err(|message| Error::invalid_argument("metrics", endpoint, message))?;

    let connection = Connection::connect_for(&cmd.globals.connection, "metrics").await?;

    let name = METRICS.resolve(&connection, &name).await?;

    run_probe(&connection, &name, &tags).await
}

/// Parses a `NAME=VALUE` tag entry into a [`Label`].
///
/// An entry without `=` is bad input — the message is turned into an
/// invalid-argument [`Error`] once at the call site.
fn parse_tag(entry: &str) -> Result<Label<'_>, String> {
    let Some((name, value)) = entry.split_once('=') else {
        return Err(format!("invalid --tag \"{entry}\": expected NAME=VALUE"));
    };

    Ok(Label { name, value })
}

/// Builds the error shown when the command names no metrics service.
///
/// A service is required — probing every one is never attempted — so this is
/// an invalid-argument error, and the discovered services become its hint so
/// the caller can pick one. Discovery is best-effort: a gateway that is down
/// or slower than the budget simply leaves the error hintless, since the
/// usage mistake stands on its own.
async fn require_service(cmd: &Cmd) -> Error {
    let endpoint = match client::resolve_label(&cmd.globals.connection, "metrics") {
        Ok(endpoint) => endpoint,
        Err(err) => return err,
    };
    let err = Error::invalid_argument("metrics", endpoint, "no metrics service specified");

    METRICS.suggest_within(&cmd.globals.connection, err).await
}

/// Probes one metrics service's `GetMetrics` over the shared connection, and
/// suggests the services that do exist when the probe finds none under that
/// name.
async fn run_probe(connection: &Connection, name: &str, tags: &[Label<'_>]) -> Result<(), Error> {
    let response = match metrics_client::get_metrics(connection, "metrics", name, tags).await {
        Ok(response) => response,
        Err(err) => return Err(METRICS.suggest(connection, err).await),
    };

    let metrics = metrics_client::metrics(&response);
    output::data(|| metrics, || print_metrics(name, metrics));

    Ok(())
}

fn service_candidates() -> Vec<CompletionCandidate> {
    METRICS.candidates(Cmd::command)
}

#[derive(Tabled)]
struct MetricRow<'a> {
    #[tabled(rename = "Name")]
    name: &'a str,
    #[tabled(rename = "Labels")]
    labels: String,
    #[tabled(rename = "Type")]
    kind: &'static str,
    #[tabled(rename = "Value")]
    value: String,
}

fn print_metrics(service: &str, metrics: Metrics<'_>) {
    if metrics.is_empty() {
        output::empty(format_args!("No metrics found for {service}."));
        return;
    }

    let mut rows = Vec::new();
    let mut histograms = Vec::new();
    for metric in metrics {
        let (kind, value) = if let Some(counter) = metric.value_as_counter() {
            ("counter", counter.value().to_string())
        } else if let Some(gauge) = metric.value_as_gauge() {
            ("gauge", gauge.value().to_string())
        } else {
            histograms.push(metric);
            continue;
        };

        let name = metric.name().unwrap_or_default();
        let mut labels = format_labels(metric.labels().unwrap_or_default());
        if labels.is_empty() {
            labels.push('-');
        }
        rows.push(MetricRow { name, labels, kind, value });
    }

    if !rows.is_empty() {
        rows.sort_by_key(|row| row.name);
        display::print_table_from_entries(rows);
    }

    if !histograms.is_empty() {
        println!();
        println!("Histograms");
        println!();

        histograms.sort_by_key(|metric| metric.name().unwrap_or_default());
        for metric in histograms {
            print_histogram(metric);
        }
    }

    println!("summary: {} metrics", metrics.len());
}

fn format_labels(labels: Labels<'_>) -> String {
    let mut result = String::new();
    for label in labels {
        if !result.is_empty() {
            result.push_str(", ");
        }
        result.push_str(label.name().unwrap_or_default());
        result.push('=');
        result.push_str(label.value().unwrap_or_default());
    }
    result
}

/// Formats `value` as a human-readable bound string.
///
/// `+Inf`/`-Inf` become `"inf"`/`"-inf"`, whole numbers become their integer
/// form, and all other values use the default `f64` display.
fn format_bound(value: f64) -> String {
    if value.is_infinite() {
        if value.is_sign_negative() {
            return "-inf".to_string();
        }

        return "inf".to_string();
    }

    if value.fract() == 0.0 {
        return format!("{}", value as i64);
    }

    format!("{value}")
}

fn print_histogram(metric: fb::Metric<'_>) {
    let name = metric.name().unwrap_or_default();
    let labels = format_labels(metric.labels().unwrap_or_default());
    if labels.is_empty() {
        println!("{name}");
    } else {
        println!("{name} {{{labels}}}");
    }

    let histogram = metric.value_as_histogram().expect("verified metric has a known value");
    let buckets = histogram.buckets().unwrap_or_default();

    let mut bounds = Vec::with_capacity(buckets.len() + 1);
    bounds.push(String::from("0"));
    bounds.extend(buckets.iter().map(|bucket| format_bound(bucket.upper_bound())));
    let wl = bounds[..buckets.len()].iter().map(String::len).max().unwrap_or(0);
    let wu = bounds[1..].iter().map(String::len).max().unwrap_or(0);

    display::print_bars(
        buckets
            .iter()
            .zip(bounds.array_windows())
            .map(|(bucket, [lower, upper])| (format!("{lower:>wl$} .. {upper:>wu$}"), bucket.count())),
    );

    println!("  count = {}", histogram.total_count());
    println!();
}

#[cfg(test)]
mod test {
    use super::*;

    #[test]
    fn a_tag_entry_splits_on_the_first_equals() {
        let tag = parse_tag("config=my-acl").expect("a well-formed tag must parse");

        assert_eq!("config", tag.name);
        assert_eq!("my-acl", tag.value);
    }

    #[test]
    fn an_empty_tag_value_requires_the_label_absent() {
        let tag = parse_tag("config=").expect("an empty value must parse");

        assert_eq!("config", tag.name);
        assert_eq!("", tag.value);
    }

    #[test]
    fn a_tag_entry_without_equals_is_rejected() {
        let err = parse_tag("config").expect_err("a bare tag name must be rejected");

        assert!(err.contains("NAME=VALUE"));
    }
}
