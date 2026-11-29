//! The array object type as a plugin the dataplane loads by its type name.

#![no_std]

yanet_sdk_plugin::export_object!(name = fixture_array, object = yanet_sdk_fixture::scatter::Array);
