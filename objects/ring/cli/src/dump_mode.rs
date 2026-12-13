//! The packet list a record was taken from, as a capture mode bitmap.
//!
//! The bits are the capture modes the dataplane defines. A config carries
//! them as its mode and every record as its queue.

/// The dataplane's capture queue bits, read from its header at build time.
///
/// They are carried unchanged in the config mode and in every record's
/// queue.
mod mode {
    include!(concat!(env!("OUT_DIR"), "/pdump_mode.rs"));
}

/// The input queue: the packets a worker took in.
pub const INPUT: u32 = mode::PDUMP_INPUT;
/// The drops queue: the packets a worker dropped.
pub const DROPS: u32 = mode::PDUMP_DROPS;

pub fn to_str(mode: u32) -> &'static str {
    let input = mode & INPUT != 0;
    let drops = mode & DROPS != 0;

    // This match covers all combinations to avoid allocations
    match (input, drops) {
        (false, false) => "UNKNOWN",
        (false, true) => "DROPS",
        (true, false) => "INPUT",
        (true, true) => "INPUT|DROPS",
    }
}

pub fn to_char(mode: u32) -> char {
    let input = mode & INPUT != 0;
    let drops = mode & DROPS != 0;
    match (input, drops) {
        (true, false) => 'I',
        (false, true) => 'D',
        _ => 'U', // Multiple modes active or unknown mode, return 'U' for 'UNKNOWN'
    }
}
