//! Lookups over plain page arrays, laid out as the control plane builds
//! them, and the tables of the classifier tests.

use core::{
    array,
    net::{Ipv4Addr, Ipv6Addr},
};

use crate::{
    bindings,
    prefix::{Page, lookup_batch, view as table},
};

/// The leaf slot of a value, shifted past the flag as the Go builder
/// stores it.
const fn leaf(value: u32) -> u32 {
    (value << 1) | bindings::LPM_VALUE_FLAG
}

/// The slot of the child page of an index.
const fn child(index: u32) -> u32 {
    index << 1
}

/// A page of leaves: a key byte maps to its value.
pub fn leaves(value: impl Fn(u8) -> u32) -> Page {
    array::from_fn(|byte| leaf(value(byte as u8)))
}

/// Three pages. Keys that start with bytes 10, 0 map to 5 on page 1, keys
/// that start with 10, 1 reach page 2, whose every slot maps to 9, and every
/// other slot is the invalid mark.
///
/// Every key ends on a leaf within three bytes, so the pages make a table of
/// any key of three bytes or more.
fn three_pages() -> [Page; 3] {
    let mut pages = [[u32::MAX; 256]; 3];
    pages[0][10] = child(1);
    pages[1][0] = leaf(5);
    pages[1][1] = child(2);
    pages[2] = [leaf(9); 256];
    pages
}

/// The keys of the tests: both leaves and both misses.
const KEYS: [[u8; 4]; 4] = [[10, 0, 7, 7], [10, 1, 3, 4], [11, 0, 0, 0], [10, 2, 0, 0]];

/// verifies that only a table of no pages is empty, while a root page
/// that maps no value is not.
#[test]
fn test_is_empty_only_without_pages() {
    let root = [[u32::MAX; 256]];
    let pages = three_pages();

    assert!(table::<4>(&[]).is_empty());
    assert!(!table::<4>(&root).is_empty());
    assert!(!table::<4>(&pages).is_empty());
}

/// verifies that the lookup walks the pages to the leaf of each key, or to
/// none.
#[test]
fn test_lookup_walks_pages() {
    let pages = three_pages();
    let lpm = table::<4>(&pages);
    assert_eq!(
        [Some(5), Some(9), None, None],
        KEYS.each_ref().map(|key| lpm.lookup(key))
    );
}

/// verifies that one missing page does not end other searches in the group.
#[test]
fn test_lookup_batch_keeps_independent_misses() {
    let mut pages = three_pages();
    pages[0][11] = child(3);
    let invalid = bindings::LPM_VALUE_INVALID;
    let lpm = table(&pages);
    assert_eq!([5, 9, invalid, invalid], lookup_batch(&lpm, KEYS.each_ref(), [true; 4]));

    let active = [false, true, false, true];
    assert_eq!([0, 9, 0, invalid], lookup_batch(&lpm, KEYS.each_ref(), active));
    assert_eq!(
        [0, invalid, 0, invalid],
        lookup_batch(&table(&[]), KEYS.each_ref(), active)
    );
}

#[test]
fn test_lookup_batch_stops_at_last_byte_even_on_a_child() {
    let mut pages = three_pages();
    pages[2][3] = child(3);
    let keys = [[10, 0, 0], [10, 1, 3], [10, 1, 4], [11, 0, 0]];
    assert_eq!(
        [5, 3, 9, bindings::LPM_VALUE_INVALID],
        lookup_batch(&table(&pages), keys.each_ref(), [true; 4])
    );
}

#[test]
fn test_lookup_by_mut_array_finds_what_a_shared_one_finds() {
    let pages = three_pages();
    let lpm = table::<4>(&pages);
    let mut keys = KEYS;

    let by_shared = keys.each_ref().map(|key| lpm.lookup(key));
    assert_eq!(by_shared, keys.each_mut().map(|key| lpm.lookup(key)));
}

#[test]
fn test_lpm4_lookup_by_address_finds_what_its_octets_find() {
    let pages = three_pages();
    let lpm = table::<4>(&pages);
    let keys = KEYS.map(Ipv4Addr::from);

    let by_octets = keys.map(|key| lpm.lookup(key.octets()));
    assert_eq!([Some(5), Some(9), None, None], by_octets);
    assert_eq!(by_octets, keys.map(|key| lpm.lookup(key)));
}

#[test]
fn test_lpm6_lookup_by_address_finds_what_its_octets_find() {
    let pages = three_pages();
    let lpm = table::<16>(&pages);
    let keys = [
        Ipv6Addr::new(0x0a00, 0x0707, 0, 0, 0, 0, 0, 1),
        Ipv6Addr::new(0x0a01, 0x0304, 0, 0, 0, 0, 0, 1),
        Ipv6Addr::new(0x0b00, 0, 0, 0, 0, 0, 0, 0),
        Ipv6Addr::new(0x0a02, 0, 0, 0, 0, 0, 0, 0),
    ];

    let by_octets = keys.map(|key| lpm.lookup(key.octets()));
    assert_eq!([Some(5), Some(9), None, None], by_octets);
    assert_eq!(by_octets, keys.map(|key| lpm.lookup(key)));
}

/// verifies that a key reaching a child past the pages finds nothing, while
/// the other keys keep their leaves.
#[test]
fn test_lookup_past_the_pages_finds_nothing() {
    let mut pages = three_pages();
    pages[1][1] = child(3);
    let lpm = table::<4>(&pages);
    assert_eq!([Some(5), None, None, None], KEYS.each_ref().map(|key| lpm.lookup(key)));
}

/// verifies that a lookup from each root of a forest walks only that root's
/// tree, its children counted from the first page.
#[test]
fn test_lookup_from_each_root_walks_its_own_tree() {
    let [first, second, third] = three_pages();
    let mut root = [u32::MAX; 256];
    root[10] = child(4);
    let pages = [first, second, third, root, leaves(|_| 7)];
    let lpm = table::<4>(&pages);

    let from_first = KEYS.each_ref().map(|key| lpm.lookup_from(0, key));
    let from_second = KEYS.each_ref().map(|key| lpm.lookup_from(3, key));

    assert_eq!([Some(5), Some(9), None, None], from_first);
    assert_eq!(from_first, KEYS.each_ref().map(|key| lpm.lookup(key)));
    assert_eq!([Some(7), Some(7), None, Some(7)], from_second);
}

/// verifies that a lookup from a root past the pages finds nothing, as does
/// every root of a table of no pages.
#[test]
fn test_lookup_from_a_root_past_the_pages_finds_nothing() {
    let pages = three_pages();
    let lpm = table::<4>(&pages);
    let empty = table::<4>(&[]);

    assert_eq!([None; 4], KEYS.each_ref().map(|key| lpm.lookup_from(3, key)));
    assert_eq!([None; 4], KEYS.each_ref().map(|key| empty.lookup_from(0, key)));
}
