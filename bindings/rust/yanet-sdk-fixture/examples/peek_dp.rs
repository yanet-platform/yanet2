//! The peek module with the shelf object type it links, as a plugin the
//! dataplane loader picks up by its file name.

#![no_std]

yanet_sdk_plugin::export_module!(
    name = peek,
    module = yanet_sdk_fixture::shelf::Peek,
    objects = [shelf = yanet_sdk_fixture::shelf::Shelf],
);
