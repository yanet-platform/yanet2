use core::slice;

use super::RelPtr;
use crate::resolve::Resolve;

/// An owned block of the published graph.
///
/// `ShmBox<T>` holds a non-null relative pointer to one `T`, including
/// when `T` is a fixed array. `ShmBox<[T]>` also stores the element count.
/// Its pointer is null exactly when the slice is empty.
///
/// The element must itself have a shared-memory layout:
///
/// ```compile_fail,E0277
/// use yanet_shm::{rel::ShmBox, shm::ShmLayout};
/// fn field<T: ShmLayout>() {}
/// field::<ShmBox<[String]>>();
/// ```
///
/// Copying a descriptor would change the origin of its relative pointer:
///
/// ```compile_fail,E0507
/// use yanet_shm::rel::ShmBox;
/// fn detach(edge: &ShmBox<[u8]>) -> ShmBox<[u8]> { *edge }
/// ```
#[repr(C)]
pub struct ShmBox<S: ?Sized + BoxShape> {
    layout: S::Layout,
}

impl<S: ?Sized + BoxShape> ShmBox<S> {
    /// Byte offset of the relative pointer, the first word of both layouts.
    pub const PTR_OFFSET: usize = core::mem::offset_of!(Self, layout);

    /// Borrows the block through the context that keeps the graph live.
    ///
    /// ```compile_fail
    /// use yanet_shm::{rel::ShmBox, resolve::Resolve};
    /// fn escape<'g>(edge: &'g ShmBox<[u8]>, cx: &impl Resolve<'g>) -> &'static [u8] {
    ///     edge.resolve(cx)
    /// }
    /// ```
    #[inline(always)]
    pub fn resolve<'g>(&'g self, cx: &impl Resolve<'g>) -> &'g S {
        S::borrow(&self.layout, cx)
    }
}

impl<T> ShmBox<[T]> {
    /// Byte offset of the element count inside the slot pair.
    pub const LEN_OFFSET: usize = core::mem::offset_of!(Self, layout.len);

    /// Element count.
    #[inline(always)]
    pub fn len(&self) -> usize {
        self.layout.len as usize
    }

    /// Reports whether the slice is empty.
    #[inline(always)]
    pub fn is_empty(&self) -> bool {
        self.layout.len == 0
    }

    /// Stored offset of the first element.
    #[inline(always)]
    pub fn offset(&self) -> isize {
        self.layout.ptr.offset
    }
}

// Only the SDK can pair a shape with the descriptor shmgen reads.
pub trait BoxShape {
    type Layout;

    fn borrow<'g>(layout: &'g Self::Layout, cx: &impl Resolve<'g>) -> &'g Self;
}

#[repr(C)]
pub struct Single<T> {
    ptr: RelPtr<T>,
}

impl<T> BoxShape for T {
    type Layout = Single<T>;

    #[inline(always)]
    fn borrow<'g>(layout: &'g Single<T>, cx: &impl Resolve<'g>) -> &'g T {
        // SAFETY: a published single block points to one aligned, live
        // T, frozen for 'g. The root supplies the mapping provenance.
        unsafe { &*layout.ptr.target(cx) }
    }
}

#[repr(C)]
pub struct Slice<T> {
    ptr: RelPtr<T>,
    len: u64,
}

impl<T> BoxShape for [T] {
    type Layout = Slice<T>;

    #[inline(always)]
    fn borrow<'g>(layout: &'g Slice<T>, cx: &impl Resolve<'g>) -> &'g [T] {
        if layout.ptr.offset == 0 {
            return &[];
        }
        // SAFETY: a non-null slice points to len aligned, live elements
        // in one block, frozen for 'g by the graph token.
        unsafe { slice::from_raw_parts(layout.ptr.target(cx), layout.len as usize) }
    }
}

const _: () = {
    assert!(core::mem::offset_of!(Single<u64>, ptr) == 0);
    assert!(core::mem::offset_of!(Slice<u64>, ptr) == 0);
    assert!(size_of::<ShmBox<u64>>() == 8);
    assert!(align_of::<ShmBox<u64>>() == 8);
    assert!(size_of::<ShmBox<[u64; 4]>>() == 8);
    assert!(size_of::<ShmBox<[u64]>>() == 16);
    assert!(align_of::<ShmBox<[u64]>>() == 8);
    assert!(ShmBox::<[u64]>::LEN_OFFSET == 8);
};
