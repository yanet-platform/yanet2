//! Human-readable age formatting shared across CLI crates.

use core::time::Duration;
use std::time::{SystemTime, UNIX_EPOCH};

const SECONDS_PER_MINUTE: u64 = 60;
const SECONDS_PER_HOUR: u64 = 60 * SECONDS_PER_MINUTE;
const SECONDS_PER_DAY: u64 = 24 * SECONDS_PER_HOUR;

/// Formats the time elapsed since the Unix second `seconds` relative to
/// `now`, capped at two units.
///
/// A negative second count reads as an age counted from the epoch.
pub fn age_since(seconds: i64, now: SystemTime) -> String {
    let now_secs = now.duration_since(UNIX_EPOCH).unwrap_or_default().as_secs();
    let ts_secs = seconds.max(0) as u64;
    let age = now_secs.saturating_sub(ts_secs);

    let rendered = humantime::format_duration(Duration::from_secs(round_age(age))).to_string();
    rendered.split_whitespace().take(2).collect::<Vec<_>>().join(" ")
}

/// Rounds an age in seconds down, dropping precision finer than the
/// displayed units.
///
/// Second-level precision is noise once an age grows large: seconds are
/// kept under a minute, dropped under a day, and minutes are dropped too
/// beyond a day.
fn round_age(seconds: u64) -> u64 {
    if seconds < SECONDS_PER_MINUTE {
        seconds
    } else if seconds < SECONDS_PER_DAY {
        seconds - seconds % SECONDS_PER_MINUTE
    } else {
        seconds - seconds % SECONDS_PER_HOUR
    }
}

#[cfg(test)]
mod test {
    use super::*;

    #[test]
    fn round_age_sub_minute_keeps_seconds() {
        assert_eq!(0, round_age(0));
        assert_eq!(45, round_age(45));
        assert_eq!(59, round_age(59));
    }

    #[test]
    fn round_age_minute_band_drops_seconds() {
        assert_eq!(60, round_age(60));
        assert_eq!(12 * SECONDS_PER_MINUTE, round_age(12 * SECONDS_PER_MINUTE + 34));
        assert_eq!(
            23 * SECONDS_PER_HOUR + 59 * SECONDS_PER_MINUTE,
            round_age(SECONDS_PER_DAY - 1)
        );
    }

    #[test]
    fn round_age_day_band_rounds_to_hours() {
        assert_eq!(
            3 * SECONDS_PER_DAY + 5 * SECONDS_PER_HOUR,
            round_age(3 * SECONDS_PER_DAY + 5 * SECONDS_PER_HOUR + 40 * SECONDS_PER_MINUTE)
        );
        assert_eq!(SECONDS_PER_DAY, round_age(SECONDS_PER_DAY));
    }

    #[test]
    fn test_age_since_future_timestamp_saturates_to_zero() {
        assert_eq!("0s", age_since(60, UNIX_EPOCH));
    }

    #[test]
    fn test_age_since_large_age_caps_at_two_units() {
        let now = UNIX_EPOCH + Duration::from_secs(400 * SECONDS_PER_DAY);
        assert!(age_since(0, now).split_whitespace().count() <= 2);
    }
}
