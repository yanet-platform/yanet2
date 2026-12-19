//! The layout target of the fixture modules: retains the roots whose Go views
//! shmgen generates from this executable's DWARF, and the constants it
//! generates beside them.
//!
//! The roots stay in one structure, retained with the constants by one
//! `black_box`, which optimization keeps whole. The build uses the plugins'
//! profile and target, with full debug info for this crate alone, so its
//! DWARF holds the layouts the plugins were compiled with.

use core::{hint::black_box, ptr};

use yanet_sdk::{
    Module, ModuleConfig, Object, ObjectConfig, ShmLayout,
    layout::{ModuleBinding, ObjectBinding, module, object},
};
use yanet_sdk_fixture::{
    FIXTURE_MODE_ALLOC_PREPEND, FIXTURE_MODE_CLONE, FIXTURE_MODE_EMIT, FIXTURE_MODE_FORGET, FIXTURE_MODE_FORWARD,
    FIXTURE_MODE_FREE, FIXTURE_MODE_PARITY, FIXTURE_MODE_PASS, FIXTURE_MODE_REENTER, FIXTURE_MODE_RESOLVE,
    FIXTURE_MODE_RESOLVE_INPUT, FIXTURE_MODE_SHUFFLE, FIXTURE_MODE_WORKER, Fib, Fixture, Stash, State, Tally,
    assign::Assign,
    hosts::Hosts,
    replica::Replica,
    shelf::{Peek, Shelf},
    sweep::Sweep,
};
use yanet_sys::bindings::{RTE_PKTMBUF_HEADROOM, packet};

/// The roots that live in shared memory, one field each.
///
/// The derive refuses a field whose type is not a shared-memory type, so no
/// view is generated for a type that never lives there.
#[derive(ShmLayout)]
#[repr(C)]
struct ShmRoots {
    config: ModuleConfig<<Fixture as Module>::Config>,
    tally: ModuleConfig<<Tally as Module>::Config>,
    route_fib: ModuleConfig<<Fib as Module>::Config>,
    assign: ModuleConfig<<Assign as Module>::Config>,
    hosts: ModuleConfig<<Hosts as Module>::Config>,
    stash: ModuleConfig<<Stash as Module>::Config>,
    sweep: ModuleConfig<<Sweep as Module>::Config>,
    replica: ModuleConfig<<Replica as Module>::Config>,
    peek: ModuleConfig<<Peek as Module>::Config>,
    shelf: ObjectConfig<<Shelf as Object>::Config>,
    state: ObjectConfig<<State as Object>::Config>,
}

/// The values the control plane takes as Go constants, one field each.
#[repr(C)]
pub struct Constants {
    plugin_dir: &'static str,
    plugin_hashes: &'static str,
    prepend_room: u64,
    fixture_type: ModuleBinding<Fixture>,
    tally_type: ModuleBinding<Tally>,
    fib_type: ModuleBinding<Fib>,
    assign_type: ModuleBinding<Assign>,
    hosts_type: ModuleBinding<Hosts>,
    stash_type: ModuleBinding<Stash>,
    sweep_type: ModuleBinding<Sweep>,
    replica_type: ModuleBinding<Replica>,
    peek_type: ModuleBinding<Peek>,
    tally_body_offset: usize,
    state_type: ObjectBinding<State>,
    shelf_type: ObjectBinding<Shelf>,
    fixture_mode_pass: u64,
    fixture_mode_forget: u64,
    fixture_mode_shuffle: u64,
    fixture_mode_parity: u64,
    fixture_mode_worker: u64,
    fixture_mode_forward: u64,
    fixture_mode_resolve: u64,
    fixture_mode_resolve_input: u64,
    fixture_mode_reenter: u64,
    fixture_mode_emit: u64,
    fixture_mode_clone: u64,
    fixture_mode_alloc_prepend: u64,
    fixture_mode_free: u64,
}

/// The constants, which shmgen reads from this executable's data.
pub static CONSTANTS: Constants = Constants {
    plugin_dir: match option_env!("YANET_SDK_PLUGIN_DIR") {
        Some(dir) => dir,
        None => "",
    },
    plugin_hashes: match option_env!("YANET_SDK_PLUGIN_HASHES") {
        Some(hashes) => hashes,
        None => "",
    },
    prepend_room: RTE_PKTMBUF_HEADROOM as u64 - size_of::<packet>() as u64,
    fixture_type: module::<Fixture>(),
    tally_type: module::<Tally>(),
    fib_type: module::<Fib>(),
    assign_type: module::<Assign>(),
    hosts_type: module::<Hosts>(),
    stash_type: module::<Stash>(),
    sweep_type: module::<Sweep>(),
    replica_type: module::<Replica>(),
    peek_type: module::<Peek>(),
    tally_body_offset: ModuleConfig::<<Tally as Module>::Config>::BODY_OFFSET,
    state_type: object::<State>(),
    shelf_type: object::<Shelf>(),
    fixture_mode_pass: FIXTURE_MODE_PASS,
    fixture_mode_forget: FIXTURE_MODE_FORGET,
    fixture_mode_shuffle: FIXTURE_MODE_SHUFFLE,
    fixture_mode_parity: FIXTURE_MODE_PARITY,
    fixture_mode_worker: FIXTURE_MODE_WORKER,
    fixture_mode_forward: FIXTURE_MODE_FORWARD,
    fixture_mode_resolve: FIXTURE_MODE_RESOLVE,
    fixture_mode_resolve_input: FIXTURE_MODE_RESOLVE_INPUT,
    fixture_mode_reenter: FIXTURE_MODE_REENTER,
    fixture_mode_emit: FIXTURE_MODE_EMIT,
    fixture_mode_clone: FIXTURE_MODE_CLONE,
    fixture_mode_alloc_prepend: FIXTURE_MODE_ALLOC_PREPEND,
    fixture_mode_free: FIXTURE_MODE_FREE,
};

fn main() {
    black_box((ptr::null::<ShmRoots>(), &CONSTANTS));
}
