//! Shared metrics domain types for module CLIs.
//!
//! The domain `Metric` mirrors the wire message for display code. Grouping
//! and rendering stay in each CLI, since label sets and grouping keys differ.

use core::fmt::NumBuffer;

use serde::Serialize;

#[derive(Debug, Serialize)]
pub struct Label<'a> {
    pub name: &'a str,
    pub value: &'a str,
}

#[derive(Debug, Serialize)]
pub struct Metric<'a> {
    pub name: &'a str,
    pub labels: Vec<Label<'a>>,
    pub value: Value,
}

impl<'a> Metric<'a> {
    /// Returns the first matching label, including an explicitly empty value.
    pub fn label_value(&self, name: &str) -> Option<&'a str> {
        self.labels
            .iter()
            .find(|label| label.name == name)
            .map(|label| label.value)
    }
}

#[derive(Debug, Serialize)]
#[serde(rename_all = "snake_case")]
pub enum Value {
    Counter(u64),
    Gauge(f64),
    Histogram(Histogram),
}

#[derive(Debug, Serialize)]
pub struct Histogram {
    pub buckets: Vec<Bucket>,
    pub total_count: u64,
}

#[derive(Debug, Serialize)]
pub struct Bucket {
    pub count: u64,
    pub upper_bound: f64,
}

/// Formats `n` with thousands separators, e.g. `1234567` -> `1,234,567`.
pub fn format_number(n: u64) -> String {
    let mut buffer = NumBuffer::new();
    let digits = n.format_into(&mut buffer);
    let mut result = String::with_capacity(digits.len() + (digits.len() - 1) / 3);
    let first_group = (digits.len() - 1) % 3 + 1;
    result.push_str(&digits[..first_group]);
    for start in (first_group..digits.len()).step_by(3) {
        result.push(',');
        result.push_str(&digits[start..start + 3]);
    }
    result
}

#[cfg(test)]
mod test {
    use super::*;

    #[test]
    fn metric_json_preserves_counter_precision_and_histogram_bounds() {
        let metric = Metric {
            name: "rx",
            labels: vec![Label { name: "port", value: "p0" }],
            value: Value::Counter(u64::MAX),
        };
        assert_eq!(
            r#"{"name":"rx","labels":[{"name":"port","value":"p0"}],"value":{"counter":18446744073709551615}}"#,
            serde_json::to_string(&metric).unwrap()
        );
        let value = Value::Histogram(Histogram {
            buckets: vec![Bucket { count: 1, upper_bound: f64::INFINITY }],
            total_count: 1,
        });
        assert_eq!(
            r#"{"histogram":{"buckets":[{"count":1,"upper_bound":null}],"total_count":1}}"#,
            serde_json::to_string(&value).unwrap()
        );
    }

    #[test]
    fn test_format_number_groups_thousands() {
        assert_eq!("0", format_number(0));
        assert_eq!("999", format_number(999));
        assert_eq!("1,000", format_number(1000));
        assert_eq!("9,999", format_number(9999));
        assert_eq!("10,000", format_number(10000));
        assert_eq!("99,999", format_number(99999));
        assert_eq!("100,000", format_number(100000));
        assert_eq!("999,999", format_number(999999));
        assert_eq!("1,000,000", format_number(1000000));
        assert_eq!("1,234,567", format_number(1234567));
    }

    #[test]
    fn test_format_number_max_counter() {
        assert_eq!("18,446,744,073,709,551,615", format_number(u64::MAX));
    }
}
