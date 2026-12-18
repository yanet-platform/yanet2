//! The replica module as a plugin the dataplane loader picks up by its file
//! name.

#![no_std]

yanet_sdk_plugin::export_module!(name = replica, module = yanet_sdk_fixture::replica::Replica);
