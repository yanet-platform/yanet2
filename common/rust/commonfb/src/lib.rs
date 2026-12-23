//! Shared FlatBuffers network types.

#[allow(clippy::derivable_impls, clippy::extra_unused_lifetimes)]
mod generated {
    include!(concat!(env!("OUT_DIR"), "/all_generated.rs"));
}

pub use generated::common::commonfb::v_1::*;
