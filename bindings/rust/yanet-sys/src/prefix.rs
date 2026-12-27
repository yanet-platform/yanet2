//! Prefix lookups over the pages resolved for one generation.

#![forbid(unsafe_code)]

use core::borrow::Borrow;

use crate::{bindings, common::lpm::LpmKey};

/// One LPM trie page: 256 slots indexed by a key byte.
///
/// A slot with the flag holds a value shifted past it. One without holds the
/// index of its child page shifted past it, counted from the first page,
/// whichever root the walk started from.
pub type Page = [u32; PAGE_LEN];
const PAGE_LEN: usize = 256;

/// The flag of a slot that holds a value.
const FLAG: u32 = bindings::LPM_VALUE_FLAG;

/// Borrows the mapped pages without exposing a constructor to module code.
pub fn view<const K: usize>(pages: &[Page]) -> LpmRef<'_, K> {
    LpmRef { pages }
}

/// A longest-prefix-match table as the handler's calls read it: the pages a
/// prepare step resolved with
/// [`Lpm::resolve`](crate::common::lpm::Lpm::resolve).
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
            core::hint::cold_path();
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
            let Some(child) = self.child(slot) else {
                core::hint::cold_path();
                return None;
            };
            page = child;
        }
        let value = slot >> 1;
        (value != bindings::LPM_VALUE_INVALID).then_some(value)
    }

    // A child slot encodes twice the page index. Scale that even
    // word directly so the next dependent load needs only one shift.
    #[inline]
    fn child(&self, slot: u32) -> Option<&'p Page> {
        let start = slot as usize * (PAGE_LEN / 2);
        self.pages.as_flattened().get(start..start + PAGE_LEN)?.try_into().ok()
    }
}

/// Active searches return the stored value or the invalid marker on a miss.
/// Disabled searches return zero without reading a slot.
///
/// Passing eight key pointers and a mask across a call boundary costs
/// most on short groups that need both halves of an IPv6 address.
#[inline(always)]
pub fn lookup_batch<const K: usize, const N: usize>(
    table: &LpmRef<'_, K>,
    keys: [&[u8; K]; N],
    active: [bool; N],
) -> [u32; N] {
    const { assert!(K >= 1 && K <= 16) };
    let Some(root) = table.pages.first() else {
        return active.map(|on| if on { bindings::LPM_VALUE_INVALID } else { 0 });
    };

    // An inactive search starts at a leaf of value zero.
    let mut slots: [u32; N] = core::array::from_fn(|i| if active[i] { root[usize::from(keys[i][0])] } else { FLAG });

    // Issue independent page loads before following their children.
    // Finished searches keep their leaves until the last search ends.
    for depth in 1..K {
        let mut advanced = false;
        for (slot, key) in slots.iter_mut().zip(keys) {
            if *slot & FLAG == 0 {
                *slot = table
                    .child(*slot)
                    .map_or(u32::MAX, |page| page[usize::from(key[depth])]);
                advanced = true;
            }
        }
        if !advanced {
            break;
        }
    }
    slots.map(|slot| slot >> 1)
}
