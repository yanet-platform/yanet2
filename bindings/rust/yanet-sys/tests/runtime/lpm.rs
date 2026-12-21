//! An LPM table a prepare step resolves: its pages in the range the
//! dataplane maps their blocks into, and a zeroed table of no pages.

use core::mem::{offset_of, size_of};

use yanet_sys::{
    bindings,
    common::lpm::{Lpm4, LpmRef},
    dp::{Batch, CommitCx, Cx, Lend, Module, Refusal, Verdict},
};

use crate::common::{Ectx, mount, write, write_vslice};

/// Bytes of an LPM page.
const PAGE: usize = size_of::<bindings::lpm_page>();

/// A module of one IPv4 table, which its prepare step resolves.
struct Routes;

impl Module for Routes {
    const NAME: &'static str = "routes";
    type Config = Lpm4;
    type Prepared<'p> = Lend<LpmRef<'p, 4>>;

    fn handle<'id>(_: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
        batch.dispatch(|_| Verdict::Pass);
    }

    fn prepare<'p>(cx: &CommitCx<'p, Self>) -> Result<Lend<LpmRef<'p, 4>>, Refusal> {
        Ok(Lend(cx.config().resolve(cx)?))
    }
}

/// The table a context's prepare step resolved.
fn routes(ectx: &Ectx<Routes>) -> LpmRef<'static, 4> {
    let Lend(routes) = ectx.prepared();
    *routes
}

/// verifies that a table of two blocks resolves to the range the dataplane
/// maps them into, whose pages its lookups walk.
///
/// The root maps keys from 10 to page 1, which maps those from 10, 1 to 5,
/// and every other slot is the invalid mark.
#[test]
fn test_table_resolves_to_its_mapped_pages() {
    // SAFETY: the descriptor of the zeroed table's pages, and the pages of
    // the mapped range, are laid out in blocks of the arena.
    let ectx = unsafe {
        Ectx::<Routes>::new(&[], |arena, body, _| {
            let pages = body + offset_of!(bindings::lpm, pages);
            let blocks = [arena.alloc(PAGE).as_ptr().addr(), arena.alloc(PAGE).as_ptr().addr()];
            write_vslice(arena, pages, &[(blocks[0], PAGE), (blocks[1], PAGE)], 2);
            let range = mount(arena, pages, 2 * PAGE);
            let mut words = [[u32::MAX; 256]; 2];
            words[0][10] = 1 << 1;
            words[1][1] = (5 << 1) | bindings::LPM_VALUE_FLAG;
            write(arena, range, words);
        })
    };

    let routes = routes(&ectx);
    assert_eq!(
        [Some(5), None, None],
        [[10, 1, 0, 0], [10, 2, 0, 0], [11, 1, 0, 0]].map(|key| routes.lookup(key))
    );
}

/// verifies that a table no build wrote, which stays zeroed, resolves to
/// an empty table of no pages that finds nothing.
#[test]
fn test_zeroed_table_finds_nothing() {
    // SAFETY: the zeroed table is a valid one of no pages.
    let ectx = unsafe { Ectx::<Routes>::new(&[], |_, _, _| {}) };

    let routes = routes(&ectx);
    assert!(routes.is_empty());
    assert_eq!([None, None], [[0; 4], [0xff; 4]].map(|key| routes.lookup(key)));
}
