//! The C LPM as a shared-memory field type.
//!
//! [`Lpm`] mirrors `struct lpm` with its embedded memory context opaque, so
//! a reference to it stays sound while C rewrites the context's sibling
//! link. Its pages are a [`VSlice`], which a prepare step resolves once a
//! generation to the [`LpmRef`] the handler looks keys up through. The lookup
//! is a Rust port of the C one over the pages the control plane builds.
//!
//! The table's tree starts at its first page. The pages may hold a forest:
//! further trees, each from a root page of its own, which
//! [`LpmRef::lookup_from`] walks from the root the control plane names.

use core::{
    borrow::Borrow,
    hint::cold_path,
    mem::{align_of, offset_of, size_of},
    net::{Ipv4Addr, Ipv6Addr},
};

use yanet_shm::{
    opaque::Opaque,
    shm::{MAX_ALIGN, ShmLayout},
};

use crate::{
    bindings,
    dp::{PrepareCx, Refusal, VSlice},
};

/// One LPM trie page: 256 slots indexed by a key byte.
///
/// A slot with the flag holds a value shifted past it. One without holds the
/// index of its child page shifted past it, counted from the first page,
/// whichever root the walk started from.
type Page = [u32; PAGE_LEN];
const PAGE_LEN: usize = 256;

/// The flag of a slot that holds a value.
const FLAG: u32 = bindings::LPM_VALUE_FLAG;

/// Longest-prefix-match table over big-endian keys of `K` bytes, as a
/// configuration holds it.
///
/// Its pages lie in one block or in several, which the dataplane maps into
/// one range. A table no build wrote is zeroed: it holds no page and finds
/// nothing.
#[repr(C)]
pub struct Lpm<const K: usize> {
    /// The allocator context of the table's blocks. C rewrites its sibling
    /// link after publish when another context under the same parent is
    /// finalised.
    _memory_context: Opaque<bindings::memory_context>,
    pages: VSlice<Page>,
}

impl<const K: usize> Lpm<K> {
    /// The table as the handler's calls read it, for the context's prepared
    /// value: its pages at the address the dataplane maps them to.
    ///
    /// A zeroed table resolves to one of no pages. Refuses the generation
    /// with `EINVAL` for pages whose blocks do not hold them or which have
    /// no address.
    #[inline]
    pub fn resolve<'p>(&'p self, cx: &impl PrepareCx<'p>) -> Result<LpmRef<'p, K>, Refusal> {
        Ok(LpmRef { pages: self.pages.resolve(cx)? })
    }
}

// SAFETY: `Lpm` is a `#[repr(C)]` mirror of the C struct whose size and
// field offsets are asserted equal to the bindings' and leave no padding.
// Every pattern is valid: the opaque context is never read by Rust, and the
// descriptor is frozen relative pointers, an unsigned count and a raw pointer.
// Dropping is a no-op and the alignment is 8.
unsafe impl<const K: usize> ShmLayout for Lpm<K> {}

const _: () = {
    type C = bindings::lpm;
    type Rust = Lpm<4>;
    assert!(size_of::<Rust>() == size_of::<C>());
    assert!(align_of::<Rust>() == align_of::<C>());
    assert!(offset_of!(Rust, _memory_context) == offset_of!(C, memory_context));
    assert!(offset_of!(Rust, pages) == offset_of!(C, pages));
    // The fields leave no padding.
    assert!(size_of::<Rust>() == size_of::<bindings::memory_context>() + size_of::<bindings::shm_vmap_desc>());
    assert!(align_of::<Rust>() <= MAX_ALIGN);
    assert!(size_of::<Page>() == size_of::<bindings::lpm_page>());
    assert!(align_of::<Page>() == align_of::<bindings::lpm_page>());
};

// The mirrored fields keep the C types, not only their places.
const _: fn(&bindings::lpm) -> (&bindings::memory_context, &bindings::shm_vmap_desc) =
    |lpm| (&lpm.memory_context, &lpm.pages);
const _: fn(&bindings::lpm_page) -> &Page = |page| &page.values;

/// IPv4 LPM.
pub type Lpm4 = Lpm<4>;
/// IPv6 LPM.
pub type Lpm6 = Lpm<16>;

/// A longest-prefix-match table as the handler's calls read it: the pages a
/// prepare step resolved with [`Lpm::resolve`].
///
/// # Examples
///
/// ```
/// // A module resolves its table once a generation and looks the
/// // destination of each packet up through it.
/// use core::net::Ipv4Addr;
///
/// use yanet_sys::{
///     common::lpm::{Lpm4, LpmRef},
///     dp::{Batch, CommitCx, Cx, Lend, Module, Refusal, Verdict},
/// };
///
/// struct Routes;
///
/// impl Module for Routes {
///     const NAME: &'static str = "routes";
///     type Config = Lpm4;
///     type Prepared<'p> = Lend<LpmRef<'p, 4>>;
///
///     fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
///         let (_, Lend(routes), _) = cx.split();
///         batch.dispatch(|packet| {
///             let Some(dst) = packet.data().first_chunk::<4>() else {
///                 return Verdict::Drop;
///             };
///             match routes.lookup(Ipv4Addr::from(*dst)) {
///                 Some(..) => Verdict::Pass,
///                 None => Verdict::Drop,
///             }
///         });
///     }
///
///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Lend<LpmRef<'p, 4>>, Refusal> {
///         Ok(Lend(cx.config().resolve(cx)?))
///     }
/// }
/// ```
#[derive(Clone, Copy)]
pub struct LpmRef<'p, const K: usize> {
    pages: &'p [Page],
}

impl<'p, const K: usize> LpmRef<'p, K> {
    /// Reports whether the table holds no page, as a zeroed one that no
    /// build wrote resolves.
    ///
    /// Every key of such a table finds `None`, so a module whose control
    /// plane builds a tree only when it has ranges to insert can skip its
    /// lookups. A built tree holds at least its root page, even with no
    /// range inserted.
    #[inline(always)]
    pub fn is_empty(&self) -> bool {
        self.pages.is_empty()
    }

    /// Looks a big-endian key up, bit for bit like the C `lpm_lookup`, and
    /// finds `None` when no inserted range covers it.
    ///
    /// Walks one page per key byte from the root until a leaf slot, each hop
    /// one load from the pages' base. The value of the last visited slot is
    /// returned shifted past the flag, as C does when the key ends on an
    /// intermediate node. The invalid mark reads as `None`, as does every key
    /// of a table of no pages and a key that reaches a child past the pages,
    /// which the control plane never builds.
    #[doc(alias = "lpm_lookup")]
    #[inline(always)]
    pub fn lookup(&self, key: impl LpmKey<K>) -> Option<u32> {
        let page = self.pages.first()?;
        self.walk(page, key)
    }

    /// Looks a key up as [`lookup`](Self::lookup) does, in the tree of a
    /// root page the control plane built in the same pages, bit for bit like
    /// the C `lpm_lookup_from`.
    ///
    /// A forest keeps several trees in one table, each from its own root,
    /// and their children count from the first page, so only the start of
    /// the walk differs. A root past the pages finds `None`, as does every
    /// root of a table of no pages.
    #[doc(alias = "lpm_lookup_from")]
    #[inline(always)]
    pub fn lookup_from(&self, root: u32, key: impl LpmKey<K>) -> Option<u32> {
        let Some(page) = self.pages.get(root as usize) else {
            cold_path();
            return None;
        };
        self.walk(page, key)
    }

    /// Walks the key from the page, its root, to the value of its leaf.
    #[inline(always)]
    fn walk(&self, mut page: &'p Page, key: impl LpmKey<K>) -> Option<u32> {
        const { assert!(K >= 1 && K <= 16, "LPM keys are 1 to 16 bytes") };
        let mut slot = u32::MAX;
        let octets = key.into_octets();
        for (hop, &byte) in octets.borrow().iter().enumerate() {
            slot = page[usize::from(byte)];
            if slot & FLAG != 0 || hop + 1 == K {
                break;
            }
            // A child slot encodes twice the page index. Scale that even
            // word directly so the next dependent load needs only one shift.
            let start = slot as usize * (PAGE_LEN / 2);
            let Some(child) = self
                .pages
                .as_flattened()
                .get(start..start + PAGE_LEN)
                .and_then(|words| words.try_into().ok())
            else {
                cold_path();
                return None;
            };
            page = child;
        }
        let value = slot >> 1;
        (value != bindings::LPM_VALUE_INVALID).then_some(value)
    }
}

/// A key of an LPM table: its octets in network order, as many as the table's
/// key width.
///
/// An array of that many bytes, by value or by reference, is a key, an IPv4
/// address is a key of an IPv4 table and an IPv6 address of an IPv6 one, so an
/// address read from a header is looked up as it is. A key of another width
/// does not compile. A key type of a module may implement the trait; the walk
/// takes the octets as the key gives them, so a key in host order looks up
/// another range.
///
/// # Examples
///
/// ```
/// // An address is a key of the table of its width.
/// use core::net::Ipv4Addr;
///
/// use yanet_sys::common::lpm::LpmRef;
///
/// fn route(routes: &LpmRef<'_, 4>, dst: Ipv4Addr) -> Option<u32> {
///     routes.lookup(dst)
/// }
/// ```
///
/// ```compile_fail,E0277
/// // An address of another width is not.
/// use core::net::Ipv6Addr;
///
/// use yanet_sys::common::lpm::LpmRef;
///
/// fn route(routes: &LpmRef<'_, 4>, dst: Ipv6Addr) -> Option<u32> {
///     routes.lookup(dst)
/// }
/// ```
///
/// ```compile_fail,E0277
/// // Nor is an array of another width.
/// use yanet_sys::common::lpm::LpmRef;
///
/// fn route(routes: &LpmRef<'_, 16>, dst: &[u8; 4]) -> Option<u32> {
///     routes.lookup(dst)
/// }
/// ```
///
/// ```
/// // A key type of a module hands over its octets.
/// use yanet_sys::common::lpm::{LpmKey, LpmRef};
///
/// struct Destination([u8; 4]);
///
/// impl LpmKey<4> for Destination {
///     type Octets = [u8; 4];
///
///     fn into_octets(self) -> [u8; 4] {
///         match self {
///             Self(octets) => octets,
///         }
///     }
/// }
///
/// fn route(routes: &LpmRef<'_, 4>, dst: Destination) -> Option<u32> {
///     routes.lookup(dst)
/// }
/// ```
pub trait LpmKey<const K: usize> {
    /// The octets as the key holds them: an array reference stays a
    /// reference, so the walk reads the bytes it reaches where they are.
    type Octets: Borrow<[u8; K]>;

    /// The octets of the key, the first one selecting the slot of the first
    /// page.
    fn into_octets(self) -> Self::Octets;
}

impl<const K: usize> LpmKey<K> for [u8; K] {
    type Octets = Self;

    #[inline(always)]
    fn into_octets(self) -> Self {
        self
    }
}

impl<'a, const K: usize> LpmKey<K> for &'a [u8; K] {
    type Octets = &'a [u8; K];

    #[inline(always)]
    fn into_octets(self) -> &'a [u8; K] {
        self
    }
}

impl<'a, const K: usize> LpmKey<K> for &'a mut [u8; K] {
    type Octets = &'a [u8; K];

    #[inline(always)]
    fn into_octets(self) -> &'a [u8; K] {
        self
    }
}

impl LpmKey<4> for Ipv4Addr {
    type Octets = [u8; 4];

    #[inline(always)]
    fn into_octets(self) -> [u8; 4] {
        self.octets()
    }
}

impl LpmKey<16> for Ipv6Addr {
    type Octets = [u8; 16];

    #[inline(always)]
    fn into_octets(self) -> [u8; 16] {
        self.octets()
    }
}

#[cfg(test)]
pub mod tests;
