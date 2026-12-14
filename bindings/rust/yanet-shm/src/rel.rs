//! Relative-pointer field types of shared-memory graphs.
//!
//! A slot stores `target - slot` (zero means NULL), exactly as the C
//! `ADDR_OF` family does. Every type here has private fields, no
//! constructor and no `Copy`/`Clone`: safe code only ever sees a shared
//! reference to a slot in place, so an offset is never separated from the
//! address it is relative to and never re-based by a move. The control plane
//! writes slots at their destination address. Resolution goes through a context
//! holding the provenance root (`Resolve`), passed to the edge's method, never
//! through the slot reference.
//!
//! `ShmBox` owns a block of the configuration graph. `RelPtr` is the slot type
//! of C offset pointers the SDK reads through its mirrors of C structs, such as
//! the internal pointers of C data structures; it is not a configuration field
//! type, since a configuration graph owns every block it points to.

mod owned;

use core::marker::PhantomData;

pub use owned::ShmBox;

use crate::resolve::Resolve;

/// Nullable relative pointer: the slot of a C offset pointer, and the
/// pointer word of the owning edges.
#[repr(C)]
pub struct RelPtr<T> {
    offset: isize,
    _target: PhantomData<T>,
}

impl<T> RelPtr<T> {
    /// Stored offset; the target is the slot address plus the offset.
    #[inline(always)]
    pub fn offset(&self) -> isize {
        self.offset
    }

    #[inline(always)]
    fn target<'g>(&'g self, cx: &impl Resolve<'g>) -> *const T {
        let slot = core::ptr::from_ref(self).addr();
        let ptr = cx.graph().root().rel::<T>(slot, self.offset);
        debug_assert!(ptr.is_aligned(), "misaligned relative target");
        ptr
    }
}

const _: () = assert!(size_of::<RelPtr<u64>>() == size_of::<*const u8>());
