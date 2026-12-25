//! FlatBuffers requests and verified responses shared by metrics clients.

use flatbuffers::FlatBufferBuilder;
use ync::{
    client::Connection,
    errors::Error,
    metrics::{Bucket, Histogram, Label, Metric, Value},
    rpc::{FlatRequest, FlatResponse},
};

mod wire {
    include!(concat!(env!("OUT_DIR"), "/metrics_client.rs"));
}

/// Shared RPC roots for services that return the same metric series.
pub use self::wire::common::metricsfb::v_1 as fb;

/// Owns the verified buffer borrowed by the metric names and labels.
pub type Response = FlatResponse<fb::GetMetricsResponse<'static>>;

/// Reads the metrics of a service resolved at runtime.
///
/// # Errors
/// Returns an error if the service path is invalid, the RPC fails or the
/// response fails verification.
pub async fn get_metrics(
    connection: &Connection,
    action: &str,
    service: &str,
    tags: &[Label<'_>],
) -> Result<Response, Error> {
    connection
        .invoke_unary(action, service, "GetMetrics", request(tags))
        .await
}

/// Builds a request for a generated client with its own transport settings.
pub fn request(tags: &[Label<'_>]) -> FlatRequest<fb::GetMetricsRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let tags = tags
        .iter()
        .map(|tag| {
            let name = builder.create_string(tag.name);
            let value = builder.create_string(tag.value);
            fb::MetricTag::create(
                &mut builder,
                &fb::MetricTagArgs { name: Some(name), value: Some(value) },
            )
        })
        .collect::<Vec<_>>();
    let tags = builder.create_vector(&tags);
    let root = fb::GetMetricsRequest::create(&mut builder, &fb::GetMetricsRequestArgs { tags: Some(tags) });
    FlatRequest::finish(builder, root)
}

/// Names and label values borrow the buffer verified by the RPC decoder.
pub fn metrics(response: &Response) -> impl Iterator<Item = Metric<'_>> {
    wire_metrics(response).map(|series| metric(series, value(series)))
}

/// Returns no result on the first non-counter, before copying its labels or
/// histogram buckets.
pub fn counters(response: &Response) -> Option<Vec<Metric<'_>>> {
    wire_metrics(response)
        .map(|series| {
            let counter = series.value_as_counter()?;
            Some(metric(series, Value::Counter(counter.value())))
        })
        .collect()
}

fn wire_metrics(response: &Response) -> impl Iterator<Item = fb::Metric<'_>> {
    response.root().metrics().unwrap_or_default().iter()
}

fn value(series: fb::Metric<'_>) -> Value {
    if let Some(counter) = series.value_as_counter() {
        Value::Counter(counter.value())
    } else if let Some(gauge) = series.value_as_gauge() {
        Value::Gauge(gauge.value())
    } else {
        let histogram = series.value_as_histogram().expect("verified metric has a known value");
        Value::Histogram(Histogram {
            buckets: histogram
                .buckets()
                .unwrap_or_default()
                .iter()
                .map(|bucket| Bucket {
                    count: bucket.count(),
                    upper_bound: bucket.upper_bound(),
                })
                .collect(),
            total_count: histogram.total_count(),
        })
    }
}

fn metric(series: fb::Metric<'_>, value: Value) -> Metric<'_> {
    Metric {
        name: series.name().unwrap_or_default(),
        labels: series
            .labels()
            .unwrap_or_default()
            .iter()
            .map(|label| Label {
                name: label.name().unwrap_or_default(),
                value: label.value().unwrap_or_default(),
            })
            .collect(),
        value,
    }
}

#[cfg(test)]
mod tests {
    use core::assert_matches;

    use tonic::Request;
    use ync::rpc::{Decode, Encode};

    use super::*;

    #[test]
    fn test_request_preserves_repeated_tags_and_empty_values() {
        let tags = ["", "*", "a=b"].map(|value| Label { name: "device", value });
        let bytes = FlatRequest::encode_request(Request::new(request(&tags))).into_inner();
        let request = flatbuffers::root::<fb::GetMetricsRequest>(&bytes).unwrap();
        let encoded = request.tags().unwrap();
        assert_eq!(tags.len(), encoded.len());
        for (tag, encoded) in tags.iter().zip(encoded) {
            assert_eq!(Some(tag.name), encoded.name());
            assert_eq!(Some(tag.value), encoded.value());
        }
    }

    /// Builds one labelled series per selected kind, with counters first.
    fn sample_response(kinds: &[fb::Value]) -> Response {
        let mut builder = FlatBufferBuilder::new();
        let key = builder.create_string("port");
        let value = builder.create_string("eth0");
        let label = fb::Label::create(&mut builder, &fb::LabelArgs { name: Some(key), value: Some(value) });
        let labels = builder.create_vector(&[label]);
        let counter = fb::Counter::create(&mut builder, &fb::CounterArgs { value: u64::MAX });
        let gauge = fb::Gauge::create(&mut builder, &fb::GaugeArgs { value: 0.0 });
        let buckets = builder.create_vector(&[fb::Bucket::new(4, 1.5), fb::Bucket::new(2, f64::INFINITY)]);
        let histogram = fb::Histogram::create(
            &mut builder,
            &fb::HistogramArgs {
                buckets: Some(buckets),
                total_count: 6,
            },
        );
        let series = [
            ("rx", fb::Value::Counter, counter.as_union_value()),
            ("depth", fb::Value::Gauge, gauge.as_union_value()),
            ("latency", fb::Value::Histogram, histogram.as_union_value()),
        ]
        .into_iter()
        .filter(|(_, kind, _)| kinds.contains(kind))
        .map(|(name, value_type, value)| {
            let name = builder.create_string(name);
            fb::Metric::create(
                &mut builder,
                &fb::MetricArgs {
                    name: Some(name),
                    labels: Some(labels),
                    value_type,
                    value: Some(value),
                },
            )
        })
        .collect::<Vec<_>>();
        let series = builder.create_vector(&series);
        let root = fb::GetMetricsResponse::create(&mut builder, &fb::GetMetricsResponseArgs { metrics: Some(series) });
        builder.finish_minimal(root);
        Response::decode_message(builder.finished_data().to_vec().into()).unwrap()
    }

    #[test]
    fn test_counters_preserve_labels_and_full_precision() {
        let response = sample_response(&[fb::Value::Counter]);
        let counters = counters(&response).unwrap();
        assert_eq!(1, counters.len());
        assert_eq!("rx", counters[0].name);
        assert_eq!(Some("eth0"), counters[0].label_value("port"));
        assert_matches!(counters[0].value, Value::Counter(u64::MAX));
    }

    #[test]
    fn test_counters_reject_mixed_series() {
        for kind in [fb::Value::Gauge, fb::Value::Histogram] {
            let response = sample_response(&[fb::Value::Counter, kind]);
            assert_matches!(counters(&response), None);
        }
    }

    #[test]
    fn test_metrics_preserve_labels_and_all_value_kinds() {
        let response = sample_response(&[fb::Value::Counter, fb::Value::Gauge, fb::Value::Histogram]);
        let mut series = metrics(&response);
        let counter = series.next().unwrap();
        assert_eq!("rx", counter.name);
        assert_eq!(Some("eth0"), counter.label_value("port"));
        assert_eq!(None, counter.label_value("missing"));
        assert_matches!(counter.value, Value::Counter(u64::MAX));
        assert_matches!(series.next().unwrap().value, Value::Gauge(0.0));
        let Value::Histogram(histogram) = series.next().unwrap().value else {
            panic!("expected a histogram");
        };
        assert_eq!(6, histogram.total_count);
        assert_eq!(2, histogram.buckets.len());
        assert_eq!(4, histogram.buckets[0].count);
        assert_eq!(1.5, histogram.buckets[0].upper_bound);
        assert_eq!(2, histogram.buckets[1].count);
        assert_eq!(f64::INFINITY, histogram.buckets[1].upper_bound);
        assert!(series.next().is_none());
    }
}
