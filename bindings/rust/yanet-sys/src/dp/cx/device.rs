//! Device classification at module preparation, before any packet arrives.

use yanet_shm::shm::{MAX_ALIGN, ShmLayout};

use crate::{
    bindings,
    dp::{CommitCx, Module, Refusal},
    value::Line,
};

/// Devices matched by the same set of rules share a class.
#[repr(C)]
pub struct DeviceAttr {
    /// Maps a module-local device index to its class in this classifier.
    line: Line,
}

impl DeviceAttr {
    /// Class of the device whose pipeline runs this module.
    ///
    /// The table must use this module's device numbering. An unlinked
    /// device or one outside the table uses the first entry, not a fixed
    /// class. Returns [`Refusal::INVALID`] for an empty table or a null
    /// values pointer.
    pub fn class<'p, M>(&'p self, cx: &CommitCx<'p, M>) -> Result<u32, Refusal>
    where
        M: Module,
    {
        self.line
            .get_or_first(cx, cx.ectx.module_device())
            .ok_or(Refusal::INVALID)
    }
}

const _: () = {
    type C = bindings::classify_attr_device;
    assert!(size_of::<DeviceAttr>() == size_of::<C>());
    assert!(align_of::<DeviceAttr>() == align_of::<C>());
    assert!(align_of::<DeviceAttr>() <= MAX_ALIGN);
    assert!(core::mem::offset_of!(DeviceAttr, line) == core::mem::offset_of!(C, line));
};

const _: fn(&bindings::classify_attr_device) -> &bindings::vline = |attr| &attr.line;

// SAFETY: the sole field mirrors the C line without padding. Its integer
// and relative offset slots accept every bit pattern and need no drop.
unsafe impl ShmLayout for DeviceAttr {}
