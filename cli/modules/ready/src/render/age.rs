//! The staleness predicate.

use core::time::Duration;
use std::time::{SystemTime, UNIX_EPOCH};

use crate::rpc::SecondsNanos;

/// A missing instant or the zero sentinel has no display age.
pub fn format_age(instant: Option<&SecondsNanos>, now: SystemTime) -> Option<String> {
    let instant = instant.filter(|value| value.seconds != 0 || value.nanos != 0)?;
    Some(ync::humanfmt::age_since(instant.seconds, now))
}

/// Returns whether a scope's staleness tag should be shown.
///
/// A scope with an observation contract goes stale once the time since its
/// last observation exceeds the contract times the configured multiplier. A
/// scope without a contract has no natural heartbeat and is never judged stale.
pub fn is_stale(
    observed_at: Option<&SecondsNanos>,
    expected_interval: Option<&SecondsNanos>,
    now: SystemTime,
    multiple: u32,
) -> bool {
    let Some(expected_interval) = expected_interval else {
        return false;
    };

    let Some(observed_at) = observed_at else {
        return false;
    };

    let threshold = observation_threshold(expected_interval, multiple);
    if threshold.is_zero() {
        return false;
    }

    // Preserve subsecond precision so thresholds between whole seconds are
    // not crossed early.
    //
    // The clock's nanosecond count saturates into the signed arithmetic range
    // rather than truncating, so calculations remain valid past the unsigned
    // 64-bit nanosecond horizon.
    let now_nanos = i128::try_from(now.duration_since(UNIX_EPOCH).unwrap_or_default().as_nanos()).unwrap_or(i128::MAX);
    let observed_nanos = i128::from(observed_at.seconds)
        .saturating_mul(1_000_000_000)
        .saturating_add(i128::from(observed_at.nanos));
    let age_nanos = now_nanos.saturating_sub(observed_nanos).max(0);
    let age = Duration::from_nanos(u64::try_from(age_nanos).unwrap_or(u64::MAX));

    age > threshold
}

/// A non-positive observation contract disables staleness detection.
fn observation_threshold(expected_interval: &SecondsNanos, multiple: u32) -> Duration {
    let seconds = expected_interval.seconds;
    let nanos = expected_interval.nanos;
    if seconds < 0 || nanos < 0 {
        return Duration::ZERO;
    }

    // Saturating nanosecond arithmetic avoids rounding and overflow for any
    // realistic contract and multiplier.
    let total_nanos = (seconds as i128)
        .saturating_mul(1_000_000_000)
        .saturating_add(i128::from(nanos));
    let threshold_nanos = total_nanos.saturating_mul(i128::from(multiple));
    if threshold_nanos <= 0 || threshold_nanos > u64::MAX as i128 {
        return Duration::ZERO;
    }

    Duration::from_nanos(threshold_nanos as u64)
}

#[cfg(test)]
mod test {
    use super::*;

    // Returns a fixed reference time for deterministic age calculations.
    fn now() -> SystemTime {
        UNIX_EPOCH + Duration::from_secs(10_000)
    }

    // Returns a timestamp at the requested age before the reference time.
    fn observed_at(age: Duration) -> SecondsNanos {
        let observed = now().duration_since(UNIX_EPOCH).unwrap() - age;
        SecondsNanos {
            seconds: observed.as_secs() as i64,
            nanos: observed.subsec_nanos() as i32,
        }
    }

    // Returns a whole-second observation contract.
    fn interval(seconds: i64) -> SecondsNanos {
        SecondsNanos { seconds, nanos: 0 }
    }

    #[test]
    fn test_is_stale_requires_age_strictly_past_exact_boundary() {
        let boundary = observed_at(Duration::from_secs(600));
        let past = observed_at(Duration::from_nanos(600_000_000_001));

        assert!(!is_stale(Some(&boundary), Some(&interval(300)), now(), 2));
        assert!(is_stale(Some(&past), Some(&interval(300)), now(), 2));
    }

    #[test]
    fn test_is_stale_uses_distinct_interval_per_scope() {
        let observed = observed_at(Duration::from_secs(130));

        assert!(is_stale(Some(&observed), Some(&interval(30)), now(), 4));
        assert!(!is_stale(Some(&observed), Some(&interval(300)), now(), 4));
    }

    #[test]
    fn test_is_stale_false_without_observation_contract() {
        let observed = observed_at(Duration::from_secs(1_000));

        assert!(!is_stale(Some(&observed), None, now(), 3));
    }

    #[test]
    fn test_is_stale_false_without_observation() {
        assert!(!is_stale(None, Some(&interval(30)), now(), 3));
    }

    #[test]
    fn test_is_stale_false_when_multiplier_is_zero() {
        let observed = observed_at(Duration::from_secs(1_000));

        assert!(!is_stale(Some(&observed), Some(&interval(30)), now(), 0));
    }

    #[test]
    fn test_is_stale_preserves_nanosecond_timestamp_precision() {
        let within = observed_at(Duration::from_nanos(1_999_999_999));
        let past = observed_at(Duration::from_nanos(2_000_000_001));

        assert!(!is_stale(Some(&within), Some(&interval(1)), now(), 2));
        assert!(is_stale(Some(&past), Some(&interval(1)), now(), 2));
    }
}
