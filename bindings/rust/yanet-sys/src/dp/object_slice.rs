//! A slice of linked objects, opened together in a call.

use core::{
    marker::PhantomData,
    mem::size_of,
    ptr::{self, NonNull},
};

use yanet_shm::rel::ShmSlice;

use crate::dp::{
    attach::{ObjectEctx, ObjectLinks},
    cx::CommitCx,
    fields::ObjectLink,
    module::Module,
    object::Object,
    open::{Open, View},
};

/// A configuration entry that links one object of type `O`, which a slice of
/// such entries opens: an [`ObjectLink`] itself, or a struct that names its
/// link field.
///
/// The prepare step that makes an [`ObjectSlice`] reads the link of each
/// entry once, and the slice keeps where in an entry it lies. An entry whose
/// link lies outside it, or at another place than the first entry's, makes
/// the step panic, which aborts the dataplane: the link is a field of the
/// entry, the same in every entry.
pub trait AsObjectLink<O: Object> {
    /// The entry's link.
    fn object_link(&self) -> &ObjectLink<O>;
}

impl<O: Object> AsObjectLink<O> for ObjectLink<O> {
    #[inline(always)]
    fn object_link(&self) -> &ObjectLink<O> {
        self
    }
}

/// A module's handle on the objects that a slice of its configuration's
/// entries links, one per entry, for the module's prepared value: the
/// handler's call opens it, with [`Cx::split`](crate::dp::Cx::split), to an
/// [`ObjectsMut`] over the objects' prepared values for the call's worker.
///
/// Made by the prepare step from the entries and the step's context, it
/// holds their addresses and the module context's table of links only, so a
/// slice of any length takes the same bytes of the prepared value. Before the
/// call opens it, only the commit's walk of its claims reads the objects'
/// prepared values, which no worker reaches before the generation is
/// published. Like an [`ObjectRef`](crate::dp::ObjectRef), it is neither
/// `Copy` nor `Clone`.
///
/// It claims each linked object's prepared value and every block that value
/// lends. A prepared value whose claims overlap is not committed: a slice
/// whose entries link one object twice, or that shares an object with another
/// handle of the value, makes the commit hook log it and panic, which aborts
/// the dataplane. The control plane links an object once per type and name,
/// so a producer keeps each object once per slice. A zero-sized prepared
/// value lends no memory and claims nothing, so a slice over objects without
/// one may name an object any number of times.
///
/// A view keeps the opened slice as an [`ObjectsMut`] field, whose prepared
/// twin holds the handle, and a config entry names its link field through
/// [`AsObjectLink`]:
///
/// ```
/// use yanet_sdk::{
///     AsObjectLink, Batch, CommitCx, Counter, Cx, Module, Object, ObjectCommitCx, ObjectLink,
///     ObjectSlice, ObjectsMut, Open, PerWorker, ShmLayout, ShmSlice, Verdict,
/// };
///
/// #[derive(ShmLayout)]
/// #[repr(C)]
/// struct TableConfig {
///     limit: u64,
///     seen: PerWorker<u64>,
/// }
///
/// struct Table;
///
/// impl Object for Table {
///     const TYPE: &'static str = "table";
///     type Config = TableConfig;
///     type Prepared<'p> = yanet_sdk::WorkerSlot<'p, u64>;
///
///     fn prepare<'p>(cx: &ObjectCommitCx<'p, Self>) -> Self::Prepared<'p> {
///         cx.config().seen.handle(cx)
///     }
/// }
///
/// #[derive(ShmLayout)]
/// #[repr(C)]
/// struct Entry {
///     hits: Counter,
///     table: ObjectLink<Table>,
/// }
///
/// impl AsObjectLink<Table> for Entry {
///     fn object_link(&self) -> &ObjectLink<Table> {
///         &self.table
///     }
/// }
///
/// #[derive(ShmLayout)]
/// #[repr(C)]
/// struct Config {
///     entries: ShmSlice<Entry>,
/// }
///
/// #[derive(Open)]
/// struct View<'cx> {
///     tables: ObjectsMut<'cx, Table, Entry>,
/// }
///
/// struct Mine;
///
/// impl Module for Mine {
///     const NAME: &'static str = "mine";
///     type Config = Config;
///     type Prepared<'p> = ViewPrepared<'p>;
///
///     fn handle<'id>(cx: &mut Cx<'id, Self>, batch: &mut Batch<'id>) {
///         let (config, View { mut tables }, cx) = cx.split();
///         let entries = config.entries.as_slice(cx);
///         batch.dispatch(|packet| {
///             let picked = packet.data().first().map(|&byte| usize::from(byte));
///             let Some((table, seen)) = picked.and_then(|idx| tables.get_mut(idx)) else {
///                 return Verdict::Drop;
///             };
///             *seen += 1;
///             if let Some(entry) = picked.and_then(|idx| entries.get(idx)) {
///                 entry.hits.add(cx, 1);
///             }
///             if *seen > table.limit {
///                 Verdict::Drop
///             } else {
///                 Verdict::Pass
///             }
///         });
///     }
///
///     fn prepare<'p>(cx: &CommitCx<'p, Self>) -> ViewPrepared<'p> {
///         ViewPrepared {
///             tables: ObjectSlice::new(&cx.config().entries, cx),
///         }
///     }
/// }
/// ```
///
/// It is the one way to what it opens, so it is not copied:
///
/// ```compile_fail,E0382
/// # use yanet_sys::dp::{Object, ObjectSlice};
/// fn twice<O: Object>(objects: ObjectSlice<'_, O>) -> [ObjectSlice<'_, O>; 2] {
///     [objects, objects]
/// }
/// ```
///
/// Moved once, it is accepted:
///
/// ```
/// # use yanet_sys::dp::{Object, ObjectSlice};
/// fn once<O: Object>(objects: ObjectSlice<'_, O>) -> [ObjectSlice<'_, O>; 1] {
///     [objects]
/// }
/// ```
pub struct ObjectSlice<'p, O: Object, E: AsObjectLink<O> = ObjectLink<O>> {
    entries: &'p [E],
    // Bytes from the start of every entry to its link.
    link: usize,
    links: ObjectLinks,
    _object: PhantomData<fn() -> O>,
}

// SAFETY: the handle is addresses and touches nothing by itself; only the
// call opens it, on the handle's worker, whose module context the table of
// links is. The entries are shared configuration, and the objects' prepared
// values are `Send`.
unsafe impl<O: Object, E: AsObjectLink<O> + Sync> Send for ObjectSlice<'_, O, E> {}

impl<'p, O: Object, E: AsObjectLink<O>> ObjectSlice<'p, O, E> {
    /// A handle on the objects the entries link, for the context's worker.
    ///
    /// Reads each entry's link once, to find where the entries hold it.
    ///
    /// # Panics
    ///
    /// When an entry holds its link outside itself or elsewhere than the
    /// first entry: see [`AsObjectLink`].
    #[inline]
    pub fn new<M: Module>(entries: &'p ShmSlice<E>, cx: &CommitCx<'p, M>) -> Self {
        let entries = entries.as_slice(cx);
        let link = match entries.split_first() {
            Some((first, rest)) => {
                let link = link_offset(first);
                assert!(
                    rest.iter().all(|entry| link_offset(entry) == link),
                    "entries hold their object links at different places"
                );
                link
            }
            None => 0,
        };
        Self {
            entries,
            link,
            links: cx.object_links(),
            _object: PhantomData,
        }
    }
}

/// Bytes from the start of the entry to its link, which must lie in the
/// entry.
fn link_offset<O: Object, E: AsObjectLink<O>>(entry: &E) -> usize {
    let offset = ptr::from_ref(entry.object_link())
        .addr()
        .wrapping_sub(ptr::from_ref(entry).addr());
    assert!(
        offset
            .checked_add(size_of::<ObjectLink<O>>())
            .is_some_and(|end| end <= size_of::<E>()),
        "an entry's object link outside the entry"
    );
    offset
}

/// The context of the object the entry links.
///
/// # Safety
///
/// The entry is one of an [`ObjectSlice`]'s, whose prepare step found the
/// entry's link at `link` bytes into it, and the table and the generation
/// are the slice's, frozen and unreclaimed for `'a`.
#[inline(always)]
unsafe fn object<'a, O: Object, E: AsObjectLink<O>>(links: ObjectLinks, link: usize, entry: &E) -> &'a ObjectEctx {
    // SAFETY: the prepare step found a link of `O` there, inside the entry,
    // whose frozen bytes the reference covers (caller contract).
    let link = unsafe { &*ptr::from_ref(entry).byte_add(link).cast::<ObjectLink<O>>() };
    // SAFETY: a link the module's configuration holds, of the slice's table
    // (caller contract).
    unsafe { links.object(link.index()) }
}

/// The address of the prepared value of `P` of the object, dangling for a
/// zero-sized one.
///
/// # Safety
///
/// The object's type declares a prepared value of `P`.
#[inline(always)]
unsafe fn prepared<P>(object: &ObjectEctx, links: ObjectLinks) -> NonNull<P> {
    if size_of::<P>() == 0 {
        return NonNull::dangling();
    }
    // SAFETY: a prepared value of some bytes, of the object's type (caller
    // contract).
    unsafe { object.prepared(links.root()) }
}

// SAFETY: it claims, per entry, the linked object's prepared value, which it
// lends, and every block that value lends, as an `ObjectRef` of the object
// does; it reads each entry's link at one place of the frozen entries, so
// every walk reports the same blocks.
unsafe impl<'p, O: Object, E: AsObjectLink<O>> Open for ObjectSlice<'p, O, E> {
    type Opened<'a>
        = ObjectsMut<'a, O, E>
    where
        Self: 'a;

    #[inline(always)]
    unsafe fn open<'a>(&'a mut self) -> ObjectsMut<'a, O, E> {
        ObjectsMut {
            entries: self.entries,
            link: self.link,
            links: self.links,
            _objects: PhantomData,
        }
    }

    fn claims(&self, claim: &mut dyn FnMut(usize, usize)) {
        for entry in self.entries {
            // SAFETY: the slice's own entry, link and table, of the
            // generation being committed.
            let object = unsafe { object::<O, E>(self.links, self.link, entry) };
            // SAFETY: the link names an object of type `O` (attach: binding).
            let value = unsafe { prepared::<O::Prepared<'p>>(object, self.links) };
            claim(value.addr().get(), size_of::<O::Prepared<'p>>());
            // SAFETY: the module's prepare step made the handle, and its
            // commit reads it: the object's value of the generation being
            // committed, written by the object's commit before the module's
            // and reached by no worker before the generation is published
            // (attach: call, publish).
            unsafe { value.as_ref() }.claims(claim);
        }
    }
}

/// The objects an [`ObjectSlice`] links, opened for the handler's call: by
/// index, all of them in turn, or in two parts, each object's configuration
/// with its prepared value opened for the call's worker.
///
/// What it gives borrows it mutably, so the opened value of one object is
/// not given twice at once; values of different objects are given together
/// by [`Self::iter_mut`] and by the parts of [`Self::split_at_mut`]. The
/// commit proved that no two of the objects' values, nor any block they lend,
/// overlap.
///
/// The object's configuration it gives lives for the view, not for the
/// call's invocation: its plain fields are read in place, but a relative
/// field resolves only through a configuration of the invocation's lifetime,
/// as [`ShmSlice::as_slice`] or [`ShmBox::get`](yanet_shm::rel::ShmBox::get)
/// takes it. That configuration, like anything else that takes a module's
/// entry with the invocation's lifetime, such as a counter's add, comes from
/// the entry itself, read from the module's slice with
/// [`ShmSlice::as_slice`]: the entry's [`ObjectLink::get`] gives the object's
/// configuration of that lifetime.
///
/// The opened value of one object is given once at a time:
///
/// ```compile_fail,E0499
/// # use yanet_sys::dp::{Object, ObjectsMut, Open};
/// fn both<O: Object>(objects: &mut ObjectsMut<'_, O>) {
///     let first = objects.get_mut(0);
///     let second = objects.get_mut(0);
///     drop((first, second));
/// }
/// ```
///
/// Once the first is last used, the next is taken:
///
/// ```
/// # use yanet_sys::dp::{Object, ObjectsMut, Open};
/// fn both<O: Object>(objects: &mut ObjectsMut<'_, O>) {
///     let first = objects.get_mut(0);
///     drop(first);
///     let second = objects.get_mut(0);
///     drop(second);
/// }
/// ```
pub struct ObjectsMut<'cx, O: Object, E: AsObjectLink<O> = ObjectLink<O>> {
    entries: &'cx [E],
    // Bytes from the start of every entry to its link.
    link: usize,
    // A raw table, so the view is neither `Send` nor `Sync`: what it opens
    // is the worker's.
    links: ObjectLinks,
    // The objects' prepared values, lent to the view for the call.
    _objects: PhantomData<&'cx mut O>,
}

impl<'cx, O: Object, E: AsObjectLink<O>> ObjectsMut<'cx, O, E> {
    /// The number of objects, one per entry.
    #[inline(always)]
    pub fn len(&self) -> usize {
        self.entries.len()
    }

    /// Whether the slice links no object.
    #[inline(always)]
    pub fn is_empty(&self) -> bool {
        self.entries.is_empty()
    }

    /// The configuration and the opened prepared value of the object the
    /// entry at the index links, `None` past the entries.
    ///
    /// Resolves the object at the call: the entry's link, the module's table
    /// of links, the object's context and its prepared value.
    #[inline(always)]
    pub fn get_mut(&mut self, index: usize) -> Option<(&'cx O::Config, <O::Prepared<'cx> as Open>::Opened<'_>)> {
        let entry = self.entries.get(index)?;
        // SAFETY: an entry of the view, opened under its mutable borrow.
        Some(unsafe { open(self.links, self.link, entry) })
    }

    /// The configuration and the opened prepared value of each object, in
    /// the entries' order, all alive at once.
    #[inline]
    pub fn iter_mut(
        &mut self,
    ) -> impl ExactSizeIterator<Item = (&'cx O::Config, <O::Prepared<'cx> as Open>::Opened<'_>)> + DoubleEndedIterator
    {
        let Self { entries, link, links, .. } = *self;
        // SAFETY: each entry of the view once, under its mutable borrow; the
        // commit found the slice's claims, every object's prepared value and
        // the blocks it lends, disjoint.
        entries.iter().map(move |entry| unsafe { open(links, link, entry) })
    }

    /// The objects in two parts, those of the entries before the index and
    /// the others.
    ///
    /// # Panics
    ///
    /// When the index is past the entries, as a slice's split does.
    #[inline]
    pub fn split_at_mut(&mut self, index: usize) -> (ObjectsMut<'_, O, E>, ObjectsMut<'_, O, E>) {
        let (first, second) = self.entries.split_at(index);
        let part = |entries| ObjectsMut {
            entries,
            link: self.link,
            links: self.links,
            _objects: PhantomData,
        };
        (part(first), part(second))
    }
}

/// The configuration and the opened prepared value of the object the entry
/// links.
///
/// # Safety
///
/// The entry is one of an [`ObjectsMut`]'s, opened from its committed
/// [`ObjectSlice`] by the call of the slice's worker, and for `'a` nothing
/// else reaches the object's prepared value or a block it claims.
#[inline(always)]
unsafe fn open<'cx: 'a, 'a, O: Object, E: AsObjectLink<O>>(
    links: ObjectLinks,
    link: usize,
    entry: &E,
) -> (&'cx O::Config, <O::Prepared<'cx> as Open>::Opened<'a>) {
    // SAFETY: the view's entry, link and table, of the call's generation,
    // which outlives the call (attach: reclaim).
    let object = unsafe { object::<O, E>(links, link, entry) };
    // SAFETY: the object is of the type the link names (attach: binding,
    // frozen).
    let config = unsafe { object.config::<O>(links.root()) };
    // SAFETY: the link names an object of type `O` (attach: binding).
    let value = unsafe { prepared::<O::Prepared<'cx>>(object, links) };
    // SAFETY: the object's prepared value of the call's worker, committed
    // before the module's (attach: call, publish) and frozen since. The value
    // and every block it claims are among the slice's claims, which the
    // commit found disjoint, and the caller lends them to `'a` alone. Its
    // handles were made for the worker of its context, the call's, in the
    // call's generation.
    let opened = unsafe { (&mut *value.as_ptr()).open() };
    (config, opened)
}

impl<O: Object, E: AsObjectLink<O>> View for ObjectsMut<'_, O, E> {
    type Prepared<'p>
        = ObjectSlice<'p, O, E>
    where
        Self: 'p;
}
