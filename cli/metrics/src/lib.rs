//! FlatBuffers requests and verified responses shared by metrics clients.

use flatbuffers::{FlatBufferBuilder, ForwardsUOffset, Vector};
use serde::{Serialize, Serializer, ser::SerializeStruct};
use ync::{
    client::Connection,
    errors::Error,
    metrics::Label,
    rpc::{FlatRequest, FlatResponse},
};

mod wire {
    include!(concat!(env!("OUT_DIR"), "/metrics_client.rs"));
}

/// Shared RPC roots for services that return the same metric series.
pub use self::wire::common::metricsfb::v_1 as fb;

/// Owns the verified buffer borrowed by the metric names and labels.
pub type Response = FlatResponse<fb::GetMetricsResponse<'static>>;

/// Series in response order, borrowed from the verified buffer.
pub type Metrics<'a> = Vector<'a, ForwardsUOffset<fb::Metric<'a>>>;

/// Labels in wire order, including duplicates.
pub type Labels<'a> = Vector<'a, ForwardsUOffset<fb::Label<'a>>>;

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

/// A response without a series vector represents an empty result.
pub fn metrics(response: &Response) -> Metrics<'_> {
    response.root().metrics().unwrap_or_default()
}

/// Rejects the whole response if any series is not a counter.
pub fn counters(response: &Response) -> Option<Metrics<'_>> {
    let metrics = metrics(response);
    metrics
        .iter()
        .all(|metric| metric.value_type() == fb::Value::Counter)
        .then_some(metrics)
}

impl<'a> fb::Metric<'a> {
    /// Returns the first matching label, including an explicitly empty value.
    pub fn label_value(&self, name: &str) -> Option<&'a str> {
        self.labels()?
            .iter()
            .find(|label| label.name().unwrap_or_default() == name)
            .map(|label| label.value().unwrap_or_default())
    }
}

impl Serialize for fb::Metric<'_> {
    fn serialize<S>(&self, serializer: S) -> Result<S::Ok, S::Error>
    where
        S: Serializer,
    {
        // CLI output tags the value with its kind and flattens scalar tables.
        #[derive(Serialize)]
        #[serde(rename_all = "snake_case")]
        enum Value<'a> {
            Counter(u64),
            Gauge(f64),
            Histogram(fb::Histogram<'a>),
        }

        let value = if let Some(counter) = self.value_as_counter() {
            Value::Counter(counter.value())
        } else if let Some(gauge) = self.value_as_gauge() {
            Value::Gauge(gauge.value())
        } else {
            Value::Histogram(self.value_as_histogram().expect("verified metric has a known value"))
        };
        let mut metric = serializer.serialize_struct("Metric", 3)?;
        metric.serialize_field("name", self.name().unwrap_or_default())?;
        metric.serialize_field("labels", &self.labels().unwrap_or_default())?;
        metric.serialize_field("value", &value)?;
        metric.end()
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
        let counter = counters.get(0);
        assert_eq!(Some("rx"), counter.name());
        assert_eq!(Some("eth0"), counter.label_value("port"));
        assert_eq!(None, counter.label_value("missing"));
        assert_eq!(u64::MAX, counter.value_as_counter().unwrap().value());
    }

    #[test]
    fn test_counters_reject_mixed_series() {
        for kind in [fb::Value::Gauge, fb::Value::Histogram] {
            let response = sample_response(&[fb::Value::Counter, kind]);
            assert_matches!(counters(&response), None);
        }
    }

    #[test]
    fn test_label_value_keeps_the_first_empty_value_for_a_repeated_name() {
        let mut builder = FlatBufferBuilder::new();
        let name = Some(builder.create_string("port"));
        let labels = [None, Some(builder.create_string("eth0"))]
            .map(|value| fb::Label::create(&mut builder, &fb::LabelArgs { name, value }));
        let labels = builder.create_vector(&labels);
        let counter = fb::Counter::create(&mut builder, &fb::CounterArgs::default());
        let metric = fb::Metric::create(
            &mut builder,
            &fb::MetricArgs {
                name: None,
                labels: Some(labels),
                value_type: fb::Value::Counter,
                value: Some(counter.as_union_value()),
            },
        );
        builder.finish_minimal(metric);
        let metric = flatbuffers::root::<fb::Metric>(builder.finished_data()).unwrap();

        assert_eq!(Some(""), metric.label_value("port"));
        assert_eq!(
            r#"[{"name":"port","value":""},{"name":"port","value":"eth0"}]"#,
            serde_json::to_string(&metric.labels().unwrap()).unwrap()
        );
    }

    #[test]
    fn test_metrics_json_preserves_series_order_and_value_kinds() {
        let response = sample_response(&[fb::Value::Counter, fb::Value::Gauge, fb::Value::Histogram]);
        assert_eq!(
            concat!(
                r#"[{"name":"rx","labels":[{"name":"port","value":"eth0"}],"value":{"counter":18446744073709551615}},"#,
                r#"{"name":"depth","labels":[{"name":"port","value":"eth0"}],"value":{"gauge":0.0}},"#,
                r#"{"name":"latency","labels":[{"name":"port","value":"eth0"}],"value":{"histogram":{"buckets":["#,
                r#"{"count":4,"upper_bound":1.5},{"count":2,"upper_bound":null}],"total_count":6}}}]"#,
            ),
            serde_json::to_string(&metrics(&response)).unwrap()
        );
    }

    #[test]
    fn test_metric_json_preserves_empty_name_labels_and_buckets() {
        let mut builder = FlatBufferBuilder::new();
        let histogram = fb::Histogram::create(&mut builder, &fb::HistogramArgs::default());
        let metric = fb::Metric::create(
            &mut builder,
            &fb::MetricArgs {
                value_type: fb::Value::Histogram,
                value: Some(histogram.as_union_value()),
                ..Default::default()
            },
        );
        builder.finish_minimal(metric);
        let metric = flatbuffers::root::<fb::Metric>(builder.finished_data()).unwrap();

        assert_eq!(
            r#"{"name":"","labels":[],"value":{"histogram":{"buckets":[],"total_count":0}}}"#,
            serde_json::to_string(&metric).unwrap()
        );
    }
}
