//! Shared FlatBuffers network types, target identifiers and timestamps.

#[allow(clippy::derivable_impls, clippy::extra_unused_lifetimes, clippy::missing_safety_doc)]
mod generated {
    include!(concat!(env!("OUT_DIR"), "/all_generated.rs"));
}

pub use generated::common::commonfb::v_1::*;
