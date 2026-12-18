//! The module trait: one impl per module binds its name, configuration,
//! prepared value and handler.

use core::mem::{align_of, size_of};

use yanet_shm::{opaque::Opaque, shm::ShmLayout};

use crate::{
    bindings,
    dp::{
        batch::Batch,
        cx::{CommitCx, Cx},
        open::Open,
        refusal::Refusal,
    },
};

/// A dataplane module written in Rust.
///
/// One impl feeds both the generated plugin and the layout target the Go
/// views of the control plane are generated from, so the body the control
/// plane builds and the body the handler reads are one type.
pub trait Module: Sized + 'static {
    /// Module type name, as the dataplane registers the module.
    const NAME: &'static str;

    /// Configuration body, frozen for a generation and shared by workers; the
    /// control plane builds it through the Go views generated from its layout.
    type Config: ShmLayout + Sync;

    /// Per-worker value of each placement and generation, made by the
    /// prepare step; the unit type when unused.
    ///
    /// Holds plain values and the handles only the prepare context makes,
    /// which carry the lifetime `'p`, so none outlives the context that made
    /// it. The handler's call opens it with [`Cx::split`], as its [`Open`]
    /// implementation says: mostly the module's view, a struct of the call's
    /// lifetime whose `#[derive(Open)]` generates this value. It is made on the
    /// assigner thread and read on the worker, so it is `Send`; a value that
    /// may not change threads is refused:
    ///
    /// ```compile_fail,E0277
    /// use core::marker::PhantomData;
    /// use yanet_sys::dp::{Batch, CommitCx, Cx, Module, Refusal, Verdict};
    /// struct Local(PhantomData<*const ()>);
    /// # unsafe impl yanet_sys::dp::Open for Local {
    /// #     type Opened<'a> = &'a Self;
    /// #     unsafe fn open(&mut self) -> &Self { self }
    /// #     fn claims(&self, _: &mut dyn FnMut(usize, usize)) {}
    /// # }
    /// struct Mine;
    /// impl Module for Mine {
    ///     const NAME: &'static str = "mine";
    ///     type Config = u64;
    ///     type Prepared<'p> = Local;
    ///     fn handle(_: &mut Cx<Self>, batch: &mut Batch) {
    ///         batch.dispatch(|_| Verdict::Pass);
    ///     }
    ///     fn prepare(_: &CommitCx<'_, Self>) -> Result<Local, Refusal> {
    ///         Ok(Local(PhantomData))
    ///     }
    /// }
    /// ```
    ///
    /// It needs no drop and must not be aligned beyond what the block
    /// allocator guarantees; `export_module!` fails the build otherwise:
    ///
    /// ```compile_fail,E0080
    /// use yanet_sys::dp::{Batch, CommitCx, Cx, Module, Refusal, Verdict};
    /// #[repr(align(128))]
    /// struct Wide(u64);
    /// # unsafe impl yanet_sys::dp::Open for Wide {
    /// #     type Opened<'a> = &'a Self;
    /// #     unsafe fn open(&mut self) -> &Self { self }
    /// #     fn claims(&self, _: &mut dyn FnMut(usize, usize)) {}
    /// # }
    /// struct Mine;
    /// impl Module for Mine {
    ///     const NAME: &'static str = "mine";
    ///     type Config = u64;
    ///     type Prepared<'p> = Wide;
    ///     fn handle(_: &mut Cx<Self>, batch: &mut Batch) {
    ///         batch.dispatch(|_| Verdict::Pass);
    ///     }
    ///     fn prepare(_: &CommitCx<'_, Self>) -> Result<Wide, Refusal> {
    ///         Ok(Wide(0))
    ///     }
    /// }
    /// yanet_sys::export_module!(name = mine, module = Mine);
    /// ```
    ///
    /// A zero-sized prepared value is never made, so its type must have one:
    ///
    /// ```compile_fail,E0080
    /// use yanet_sys::dp::{Batch, CommitCx, Cx, Module, Refusal, Verdict};
    /// enum Never {}
    /// # unsafe impl yanet_sys::dp::Open for Never {
    /// #     type Opened<'a> = &'a Self;
    /// #     unsafe fn open(&mut self) -> &Self { self }
    /// #     fn claims(&self, _: &mut dyn FnMut(usize, usize)) {}
    /// # }
    /// struct Mine;
    /// impl Module for Mine {
    ///     const NAME: &'static str = "mine";
    ///     type Config = u64;
    ///     type Prepared<'p> = Never;
    ///     fn handle(_: &mut Cx<Self>, batch: &mut Batch) {
    ///         batch.dispatch(|_| Verdict::Pass);
    ///     }
    ///     fn prepare(_: &CommitCx<'_, Self>) -> Result<Never, Refusal> {
    ///         panic!()
    ///     }
    /// }
    /// yanet_sys::export_module!(name = mine, module = Mine);
    /// ```
    ///
    /// A prepared value within the allocator's alignment is accepted:
    ///
    /// ```
    /// use yanet_sys::dp::{Batch, CommitCx, Cx, Module, Refusal, Verdict};
    /// #[repr(align(64))]
    /// struct Line(u64);
    /// # unsafe impl yanet_sys::dp::Open for Line {
    /// #     type Opened<'a> = &'a Self;
    /// #     unsafe fn open(&mut self) -> &Self { self }
    /// #     fn claims(&self, _: &mut dyn FnMut(usize, usize)) {}
    /// # }
    /// struct Mine;
    /// impl Module for Mine {
    ///     const NAME: &'static str = "mine";
    ///     type Config = u64;
    ///     type Prepared<'p> = Line;
    ///     fn handle(_: &mut Cx<Self>, batch: &mut Batch) {
    ///         batch.dispatch(|_| Verdict::Pass);
    ///     }
    ///     fn prepare(_: &CommitCx<'_, Self>) -> Result<Line, Refusal> {
    ///         Ok(Line(0))
    ///     }
    /// }
    /// yanet_sys::export_module!(name = mine, module = Mine);
    /// ```
    type Prepared<'p>: Open + Send;

    /// Handles one batch of packets.
    ///
    /// Every input packet is passed, dropped or routed to a device (module:
    /// drain); a packet ends where its verdict puts it.
    fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>);

    /// Makes the prepared value from the configuration and the context's
    /// worker, or refuses the generation.
    ///
    /// Runs on the dataplane's assigner thread once per worker context of a
    /// generation, before the context reaches its worker, which may still run
    /// the previous generation; the runtime writes the value into the
    /// context's buffer. A zero-sized prepared value has no buffer, and C
    /// runs no commit hook for a context without one, so for it this is not
    /// called.
    /// It resolves what the handler would otherwise resolve per call, as a C
    /// module's commit handler does, and does not reach a worker's memory:
    /// the handles it makes only hold addresses, which only the call opens.
    /// A refusal keeps every worker on the previous generation, and the
    /// publisher of the refused one reports its errno with the module and the
    /// worker. A value with two handles lending one block, as a field
    /// resolved twice or two links naming one object make, is not committed:
    /// the commit hook refuses the generation with [`Refusal::INVALID`],
    /// which the publisher reports in the same way. A module without a
    /// prepared value returns the unit value.
    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Self::Prepared<'p>, Refusal>;
}

/// Module configuration block: the C module header, then the module body.
///
/// The C header stays opaque: C changes its registry reference count
/// while workers run the configuration, raising it under the configuration
/// lock and dropping it by a relaxed atomic without the lock when the last
/// reader pinning a retired generation releases it.
#[repr(C)]
pub struct ModuleConfig<B> {
    header: Opaque<bindings::cp_module>,
    body: B,
}

// SAFETY: the opaque header accepts every bit pattern and needs no drop.
// The body upholds the shared-memory contract, including its alignment.
unsafe impl<B> ShmLayout for ModuleConfig<B> where B: ShmLayout {}

impl<B> ModuleConfig<B> {
    /// Offset of the body inside the block.
    pub const BODY_OFFSET: usize = core::mem::offset_of!(Self, body);

    /// Module body.
    #[inline(always)]
    pub fn body(&self) -> &B {
        &self.body
    }
}

const _: () = assert!(core::mem::offset_of!(ModuleConfig<u64>, header) == 0);
const _: () = assert!(size_of::<Opaque<bindings::cp_module>>() == size_of::<bindings::cp_module>());
const _: () = assert!(align_of::<Opaque<bindings::cp_module>>() == align_of::<bindings::cp_module>());
