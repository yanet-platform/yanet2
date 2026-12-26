//! Dense value lines shared by packet classifiers and module preparation.

use core::ptr;

use yanet_shm::{opaque::Opaque, rel::RelPtr, resolve::Resolve};

use crate::bindings;

/// Memory context the control plane frees with the table or line.
pub type ContextSlot = RelPtr<Opaque<bindings::memory_context>>;

/// C's `struct vline`: one contiguous block of words indexed from zero.
#[repr(C)]
pub struct Line {
    _memory_context: ContextSlot,
    size: u32,
    _pad: u32,
    values: RelPtr<u32>,
}

impl Line {
    pub fn len(&self) -> u32 {
        self.size
    }

    /// Out-of-domain keys use the first word. Empty lines and missing
    /// storage have no default.
    pub fn get_or_first<'g>(&'g self, cx: &impl Resolve<'g>, index: u32) -> Option<u32> {
        if self.size == 0 || self.values.offset() == 0 {
            return None;
        }
        let index = if index < self.size { index } else { 0 };
        // SAFETY: both the requested word and the fallback are in bounds
        // when selected, and the block is present.
        Some(unsafe { self.get_unchecked(cx, index) })
    }

    /// Reads a word from the frozen block written by the control plane.
    ///
    /// # Safety
    /// The line must have storage and the index must be below its length.
    #[inline(always)]
    pub unsafe fn get_unchecked<'g>(&'g self, cx: &impl Resolve<'g>, index: u32) -> u32 {
        let values: *const u32 = cx
            .graph()
            .root()
            .rel(ptr::from_ref(&self.values).addr(), self.values.offset());
        // SAFETY: the caller selects an initialized word within the block,
        // which the resolving context keeps frozen for the read.
        unsafe { values.add(index as usize).read() }
    }
}

const _: () = {
    type C = bindings::vline;
    assert!(size_of::<Line>() == size_of::<C>());
    assert!(align_of::<Line>() == align_of::<C>());
    assert!(core::mem::offset_of!(Line, _memory_context) == core::mem::offset_of!(C, memory_context));
    assert!(core::mem::offset_of!(Line, size) == core::mem::offset_of!(C, size));
    assert!(core::mem::offset_of!(Line, values) == core::mem::offset_of!(C, values));
    // The fields leave no padding.
    assert!(size_of::<Line>() == size_of::<ContextSlot>() + 2 * size_of::<u32>() + size_of::<RelPtr<u32>>());
};

const _: fn(&bindings::vline) -> (*mut bindings::memory_context, u32, *mut u32) =
    |line| (line.memory_context, line.size, line.values);
