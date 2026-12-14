//! An external module's shared-memory types, with no layout derives.

use core::{marker::PhantomData, sync::atomic::AtomicU64};

use yanet_shm::rel::ShmBox;

/// One routing decision in the configuration's owned slice.
#[repr(C)]
pub struct Route {
    prefix: [u8; 16],
    port: u32,
    weight: u16,
}

/// A tagged decision with a payload whose offset comes from DWARF.
#[repr(C, u8)]
pub enum Action {
    Drop,
    Forward { port: u32 },
}

/// An explicitly aligned payload owned by the module.
#[repr(C, align(64))]
pub struct Config {
    enabled: u32,
    generation: AtomicU64,
    routes: ShmBox<[Route]>,
    fallbacks: ShmBox<[ShmBox<[Route]>; 2]>,
    action: Action,
    marker: PhantomData<Route>,
}

/// Values consumed by the control plane from the same DWARF artifact.
#[repr(u64)]
pub enum Limits {
    MaxRoutes = 1024,
    Ready = 0x8000_0000_0000_0001,
}

/// Independent compiler facts for the example's parity check.
pub fn facts() -> String {
    use core::mem::{align_of, offset_of, size_of};
    format!(
        "{{\"size\":{},\"align\":{},\"enabled\":{},\"generation\":{},\"routes\":{},\"route_size\":{}}}",
        size_of::<Config>(),
        align_of::<Config>(),
        offset_of!(Config, enabled),
        offset_of!(Config, generation),
        offset_of!(Config, routes),
        size_of::<Route>(),
    )
}
