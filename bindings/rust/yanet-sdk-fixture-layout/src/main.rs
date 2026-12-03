//! The layout target of the fixture modules: retains the roots whose Go views
//! shmgen generates from this executable's DWARF.
//!
//! The roots stay in one tuple, which optimization keeps whole. The build
//! uses the plugins' profile and target, with full debug info for this crate
//! alone, so its DWARF holds the layouts the plugins were compiled with.

#![allow(missing_docs, reason = "the modes are documented on the constants they name")]

use core::{hint::black_box, ptr};

use yanet_sdk::ObjectConfig;
use yanet_sdk_fixture::{
    Config, RouteFib, StashConfig, StateConfig, TallyConfig, assign::AssignConfig, hosts::HostsConfig,
};

/// The modes of the fixture module, as Go constants.
#[repr(u64)]
pub enum FixtureMode {
    Pass = yanet_sdk_fixture::FIXTURE_MODE_PASS,
    Forget = yanet_sdk_fixture::FIXTURE_MODE_FORGET,
    Shuffle = yanet_sdk_fixture::FIXTURE_MODE_SHUFFLE,
    Parity = yanet_sdk_fixture::FIXTURE_MODE_PARITY,
    Worker = yanet_sdk_fixture::FIXTURE_MODE_WORKER,
    Forward = yanet_sdk_fixture::FIXTURE_MODE_FORWARD,
    Resolve = yanet_sdk_fixture::FIXTURE_MODE_RESOLVE,
    ResolveInput = yanet_sdk_fixture::FIXTURE_MODE_RESOLVE_INPUT,
    Reenter = yanet_sdk_fixture::FIXTURE_MODE_REENTER,
    Emit = yanet_sdk_fixture::FIXTURE_MODE_EMIT,
    Clone = yanet_sdk_fixture::FIXTURE_MODE_CLONE,
    AllocPrepend = yanet_sdk_fixture::FIXTURE_MODE_ALLOC_PREPEND,
    Free = yanet_sdk_fixture::FIXTURE_MODE_FREE,
}

type LayoutRoots = (
    Config,
    TallyConfig,
    RouteFib,
    AssignConfig,
    HostsConfig,
    StashConfig,
    ObjectConfig<StateConfig>,
    FixtureMode,
);

fn main() {
    black_box(ptr::null::<LayoutRoots>());
}
