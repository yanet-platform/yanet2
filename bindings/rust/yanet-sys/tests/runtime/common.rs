//! Fixture of the runtime reach test: only what the runtime reads, laid out
//! by hand, as the control plane would, in the block arena.
//!
//! It follows no packet rule of C and no rule of the dataplane. The dataplane
//! bench includes it too, so a change here moves the bench's figures.

use alloc::alloc::{alloc_zeroed, dealloc, handle_alloc_error};
use core::{
    alloc::Layout,
    cell::RefCell,
    ffi::{c_int, c_void},
    marker::PhantomData,
    mem::{align_of, offset_of, size_of, size_of_val},
    ptr::NonNull,
};

use yanet_sdk_testing::BlockArena;
use yanet_sys::{
    bindings,
    dp::{
        __private::{CommitRefusal, module_hooks, object_hook, try_commit_module, try_commit_object},
        Module, ModuleConfig, Object,
    },
};

/// Writes `value` at `addr` of a block just allocated in `arena`.
///
/// # Safety
///
/// `addr` must lie in a block of `arena` that holds a `T` there, aligned and
/// referenced by nothing.
pub unsafe fn write<T>(arena: &'static BlockArena, addr: usize, value: T) {
    // SAFETY: the caller states that the block holds a `T` at the address.
    unsafe { arena.root().ptr::<T>(addr).write(value) }
}

/// Lays out a run of values in the blocks, each given by its address and
/// size in bytes, at the address of a descriptor: the descriptor and its
/// table of the blocks, as the control plane writes them. No blocks make
/// the empty run, whatever the length.
///
/// # Safety
///
/// The address must be a descriptor's in a block of `arena` that nothing
/// references.
pub unsafe fn write_vslice(arena: &'static BlockArena, field: usize, blocks: &[(usize, usize)], len: usize) {
    let extents = field + offset_of!(bindings::shm_vmap_desc, extents);
    let table = match blocks {
        [] => extents,
        blocks => arena
            .alloc(blocks.len() * size_of::<bindings::shm_vmap_extent>())
            .as_ptr()
            .addr(),
    };
    let len = if blocks.is_empty() { 0 } else { len };
    // SAFETY: the descriptor's words at the address (caller contract), and
    // each block's pair in the table just allocated.
    unsafe {
        write(arena, field, [0, 0, table as isize - extents as isize, len as isize]);
        for (idx, &(block, bytes)) in blocks.iter().enumerate() {
            let entry = table + idx * size_of::<bindings::shm_vmap_extent>();
            let count = if idx == 0 { blocks.len() } else { 0 };
            write(arena, entry, block as isize - entry as isize);
            write(
                arena,
                entry + offset_of!(bindings::shm_vmap_extent, bytes),
                [bytes as u32, count as u32],
            );
        }
    }
}

thread_local! {
    /// The ranges the stand-in dataplane maps descriptors of several blocks
    /// into and their bytes, by the descriptor's address, which [`mount`]
    /// registers.
    static MOUNTS: RefCell<Vec<(usize, NonNull<u8>, usize)>> = const { RefCell::new(Vec::new()) };
}

/// Maps the descriptor at the address into a block of the given bytes, which
/// stands in for the range the dataplane maps its blocks into, and returns
/// the block.
///
/// The block is not an alias of the descriptor's blocks: what a handler
/// writes through it stays there.
pub fn mount(arena: &'static BlockArena, desc: usize, bytes: usize) -> usize {
    let range = arena.alloc(bytes);
    MOUNTS.with_borrow_mut(|mounts| mounts.push((desc, range, bytes)));
    range.as_ptr().addr()
}

/// The dataplane's lookup of the range a descriptor of several blocks is
/// mapped into, which the shim calls and which a host that runs no dataplane
/// lacks: the block [`mount`] registered for the descriptor and its bytes, or
/// `-EINVAL` with null and zero.
///
/// # Safety
///
/// The base and the bytes are writable.
#[unsafe(no_mangle)]
unsafe extern "C" fn dp_vmap_resolve(
    _: *const bindings::cp_entity,
    desc: *const bindings::shm_vmap_desc,
    base: *mut *mut c_void,
    bytes: *mut u64,
) -> c_int {
    let mounted = MOUNTS.with_borrow(|mounts| {
        mounts
            .iter()
            .find(|&&(addr, ..)| addr == desc.addr())
            .map(|&(.., range, size)| (range.as_ptr().cast(), size as u64))
    });
    let (view, size) = mounted.unwrap_or((core::ptr::null_mut(), 0));
    // SAFETY: the base and the bytes are writable (caller contract).
    unsafe {
        base.write(view);
        bytes.write(size);
    }
    match mounted {
        Some(..) => 0,
        None => -(bindings::EINVAL as c_int),
    }
}

/// The shim's lookup of the range a module context's dataplane maps a
/// descriptor into, which Miri cannot run as C: the stand-in dataplane's.
#[cfg(miri)]
#[unsafe(no_mangle)]
extern "C" fn yanet_sys_dp_module_vmap_resolve(
    _: *mut bindings::module_ectx,
    desc: *const bindings::shm_vmap_desc,
    base: *mut *mut c_void,
    bytes: *mut u64,
) -> c_int {
    // SAFETY: the runtime passes a writable base and bytes.
    unsafe { dp_vmap_resolve(core::ptr::null_mut(), desc, base, bytes) }
}

/// The shim's lookup of the range an object context's dataplane maps a
/// descriptor into, which Miri cannot run as C: the stand-in dataplane's.
#[cfg(miri)]
#[unsafe(no_mangle)]
extern "C" fn yanet_sys_dp_object_vmap_resolve(
    _: *mut bindings::object_ectx,
    desc: *const bindings::shm_vmap_desc,
    base: *mut *mut c_void,
    bytes: *mut u64,
) -> c_int {
    // SAFETY: the runtime passes a writable base and bytes.
    unsafe { dp_vmap_resolve(core::ptr::null_mut(), desc, base, bytes) }
}

/// Runs the commit hook an object type's plugin export registers over the
/// object's context, as the dataplane does before it commits a module
/// context linking the object; a type without a prepared value registers
/// none, and nothing runs.
///
/// # Safety
///
/// The context and the configuration must lie in `arena`, laid out for `O`,
/// the context's prepared buffer allocated when `O` has a prepared value.
pub unsafe fn commit_object<O: Object>(arena: &'static BlockArena, object_ectx: usize, object: usize) {
    // SAFETY: the caller's contract is the one of the hook's status.
    let status = unsafe { object_hook_status::<O>(arena, object_ectx, object) };
    assert_eq!(0, status, "the commit hook refuses the object context");
}

/// The status the commit hook of an object type returns over the object's
/// context, as [`commit_object`] runs it: zero, or the negative errno of its
/// refusal. Zero for a type that registers no hook.
///
/// # Safety
///
/// As for [`commit_object`].
pub unsafe fn object_hook_status<O: Object>(arena: &'static BlockArena, object_ectx: usize, object: usize) -> c_int {
    let Some(commit) = object_hook::<O>() else {
        return 0;
    };
    let root = arena.root();
    // SAFETY: the context lies in the arena, whose root it is, laid out for
    // the type with its buffer (caller contract).
    unsafe { commit(root.ptr(object_ectx), root.ptr(object)) }
}

/// Runs the commit an object type's hook runs over the object's context,
/// returning its refusal of the prepared value instead of the hook's status.
///
/// # Safety
///
/// As for [`commit_object`].
pub unsafe fn try_commit_object_of<O: Object>(
    arena: &'static BlockArena,
    object_ectx: usize,
    object: usize,
) -> Result<(), CommitRefusal> {
    let root = arena.root();
    // SAFETY: as for the hook (caller contract).
    unsafe { try_commit_object::<O>(root.ptr(object_ectx), root.ptr(object)) }
}

/// Bytes from the start of a generation to its count of worker contexts, as
/// C lays out a generation: its number and two addresses before the count.
const GEN_ECTX_COUNT: usize = 3 * size_of::<u64>();

/// Bytes from the start of a generation to its table of worker contexts,
/// right after the count.
const GEN_ECTXS: usize = GEN_ECTX_COUNT + size_of::<u64>();

/// Lays out a generation of a context per worker, as C builds one, and
/// returns each worker's context, at the worker's index, so the dataplane
/// shim's lookup finds that worker for a module context of it.
///
/// Every reference is a self-relative offset, as C stores it; a generation
/// context names its generation from its first word, and the table holds an
/// entry per worker, at the worker's index.
fn lay_out_generation(arena: &'static BlockArena, count: u64) -> Vec<usize> {
    let alloc = |size: usize| arena.alloc(size).as_ptr().addr();
    let header = alloc(GEN_ECTXS + size_of::<isize>());
    let table = alloc(count as usize * size_of::<isize>());
    let contexts: Vec<usize> = (0..count)
        .map(|_| alloc(size_of::<bindings::config_gen_ectx>()))
        .collect();
    // SAFETY: every write lands in a block just allocated for its words.
    unsafe {
        for (idx, context) in contexts.iter().enumerate() {
            let entry = table + idx * size_of::<isize>();
            write(arena, entry, *context as isize - entry as isize);
            write(arena, *context, header as isize - *context as isize);
        }
        write(arena, header + GEN_ECTX_COUNT, count);
        write(
            arena,
            header + GEN_ECTXS,
            table as isize - (header + GEN_ECTXS) as isize,
        );
    }
    contexts
}

/// The address a self-relative offset at the given address names, null for
/// a zero offset, as C resolves one.
///
/// # Safety
///
/// The address holds an offset, aligned and initialized.
#[cfg(miri)]
unsafe fn addr_of<T>(field: *const isize) -> *const T {
    // SAFETY: the caller states that the address holds an offset.
    let offset = unsafe { field.read() };
    if offset == 0 {
        return core::ptr::null();
    }
    field.wrapping_byte_offset(offset).cast()
}

/// The shim's lookup of a module context's worker, which Miri cannot run as
/// C: the index of the context's generation context among its generation's
/// worker contexts, as the shim searches them.
#[cfg(miri)]
#[unsafe(no_mangle)]
extern "C" fn yanet_sys_dp_module_worker_idx(context: *mut bindings::module_ectx) -> u64 {
    // SAFETY: the harness lays out every module context of a generation it
    // builds, whose words this reads as C does.
    unsafe {
        let own = (*context).abs_config_gen_ectx.cast_const();
        let generation = addr_of::<u8>(own.cast());
        let count = generation.add(GEN_ECTX_COUNT).cast::<u64>().read();
        let table = addr_of::<isize>(generation.add(GEN_ECTXS).cast());
        (0..count)
            .find(|&idx| addr_of::<bindings::config_gen_ectx>(table.add(idx as usize)) == own)
            .unwrap_or(bindings::YANET_SYS_DP_WORKER_IDX_NONE)
    }
}

/// Fake dataplane state for calling a module's handler.
pub struct Ectx<M> {
    pub arena: &'static BlockArena,
    /// Address of the execution context, which the entries take as the root
    /// of the mapping.
    ectx: usize,
    /// Address of the configuration the context commits.
    cp_module: usize,
    worker: bindings::dp_worker,
    /// The handler the module's descriptor registers.
    handler: bindings::module_handler,
    _module: PhantomData<fn() -> M>,
}

impl<M: Module> Ectx<M> {
    /// Committed context of a module whose configuration starts with the
    /// words, on worker 0, as [`Self::on_worker`] makes it.
    ///
    /// # Safety
    ///
    /// As for [`Self::on_worker`].
    pub unsafe fn new(
        config: &[u64],
        setup: impl FnOnce(&'static BlockArena, usize, &mut bindings::module_ectx),
    ) -> Self {
        // SAFETY: the caller's contract is the one of the worker's commit.
        unsafe { Self::on_worker(0, config, setup) }
    }

    /// Committed context of a module whose configuration starts with the
    /// words, in a generation of a context per worker up to the given one,
    /// as that worker's, which the calls run on; `setup` fills the context
    /// before the commit, with the counter storage and the device targets the
    /// module reads, and may write blocks the body, at the address it is
    /// given, points to.
    ///
    /// # Safety
    ///
    /// The words, laid out from the start of the configuration body, must
    /// form a valid `M::Config`, with zeros valid for the rest of it, and the
    /// counter ids in it must be below the number of slots `setup` provides.
    /// Every per-worker field in it must hold a slot or region for the worker.
    /// The handler must not redirect a packet: the targets have no routing
    /// state.
    pub unsafe fn on_worker(
        worker: u64,
        config: &[u64],
        setup: impl FnOnce(&'static BlockArena, usize, &mut bindings::module_ectx),
    ) -> Self {
        // SAFETY: the caller's contract is the one of the hook's status.
        let (ectx, status) = unsafe { Self::hook_status(worker, config, setup) };
        assert_eq!(0, status, "the commit hook refuses the context");
        ectx
    }

    /// Context of a module laid out as [`Self::on_worker`] lays it out, and
    /// the status the module's commit hook returns for it: zero, or the
    /// negative errno of its refusal.
    ///
    /// # Safety
    ///
    /// As for [`Self::on_worker`].
    pub unsafe fn hook_status(
        worker: u64,
        config: &[u64],
        setup: impl FnOnce(&'static BlockArena, usize, &mut bindings::module_ectx),
    ) -> (Self, c_int) {
        // SAFETY: the caller's contract is the one of the layout.
        let ectx = unsafe { Self::lay_out(worker, config, setup) };
        let root = ectx.arena.root();
        let (_, commit) = module_hooks::<M>();
        let commit = commit.expect("a module registers its commit hook");
        // SAFETY: the context lies in the arena, whose root it is, and its
        // configuration is a published one of the module (caller contract).
        let status = unsafe { commit(root.ptr(ectx.ectx), root.ptr(ectx.cp_module)) };
        (ectx, status)
    }

    /// Context of a module laid out as [`Self::on_worker`] lays it out, and
    /// committed by the commit the module's hook runs, which returns its
    /// refusal of the prepared value instead of the hook's status.
    ///
    /// # Safety
    ///
    /// As for [`Self::on_worker`].
    pub unsafe fn try_on_worker(
        worker: u64,
        config: &[u64],
        setup: impl FnOnce(&'static BlockArena, usize, &mut bindings::module_ectx),
    ) -> Result<Self, CommitRefusal> {
        // SAFETY: the caller's contract is the one of the layout.
        let ectx = unsafe { Self::lay_out(worker, config, setup) };
        // SAFETY: as for the hook in `on_worker`.
        unsafe { ectx.try_commit() }?;
        Ok(ectx)
    }

    /// Contexts of a module, one per worker of a generation of the given
    /// number, over one configuration in one arena, each committed by the
    /// commit the module's hook runs, which returns its refusal of a prepared
    /// value instead of the hook's status. `setup` writes the configuration's
    /// body, at the address it is given, and the blocks it points to,
    /// before the first commit.
    ///
    /// # Safety
    ///
    /// As for [`Self::on_worker`], for every worker of the generation, with
    /// contexts of no counters, devices or links.
    pub unsafe fn try_on_workers(
        count: u64,
        config: &[u64],
        setup: impl FnOnce(&'static BlockArena, usize),
    ) -> Result<Vec<Self>, CommitRefusal> {
        let arena = BlockArena::new();
        // SAFETY: the caller's contract is the one of the configuration.
        let cp_module = unsafe { lay_out_config::<M>(arena, config) };
        setup(arena, cp_module + ModuleConfig::<M::Config>::BODY_OFFSET);
        let generation = lay_out_generation(arena, count);
        (0..count)
            .map(|worker| {
                let context = bindings::module_ectx {
                    abs_cp_module: arena.root().ptr(cp_module),
                    ..Default::default()
                };
                // SAFETY: a context of the configuration, of no counters,
                // devices or links (caller contract).
                let ectx =
                    unsafe { Self::lay_out_context(arena, cp_module, generation[worker as usize], worker, context) };
                // SAFETY: as for the hook in `on_worker`.
                unsafe { ectx.try_commit() }?;
                Ok(ectx)
            })
            .collect()
    }

    /// The context of the same worker and configuration in a generation that
    /// follows this context's, laid out in the same arena and not yet
    /// committed. It keeps this context's counters, devices and links and has
    /// a prepared buffer of its own.
    pub fn next_generation(&self) -> Pending<M> {
        let generation = lay_out_generation(self.arena, self.worker.idx + 1);
        // SAFETY: the context lies in the arena, committed, and written by
        // nothing while the copy is read.
        let context = unsafe { self.arena.root().ptr::<bindings::module_ectx>(self.ectx).read() };
        // SAFETY: the configuration is this context's, committed for the
        // worker, and the copy keeps what its commit relied on.
        let ectx = unsafe {
            Self::lay_out_context(
                self.arena,
                self.cp_module,
                generation[self.worker.idx as usize],
                self.worker.idx,
                context,
            )
        };
        Pending { ectx }
    }

    /// The context of a module, not yet committed, laid out as
    /// [`Self::on_worker`] describes.
    ///
    /// # Safety
    ///
    /// As for [`Self::on_worker`].
    unsafe fn lay_out(
        worker: u64,
        config: &[u64],
        setup: impl FnOnce(&'static BlockArena, usize, &mut bindings::module_ectx),
    ) -> Self {
        let arena = BlockArena::new();
        // SAFETY: the caller's contract is the one of the configuration.
        let cp_module = unsafe { lay_out_config::<M>(arena, config) };
        let mut context = bindings::module_ectx {
            abs_cp_module: arena.root().ptr(cp_module),
            ..Default::default()
        };
        setup(arena, cp_module + ModuleConfig::<M::Config>::BODY_OFFSET, &mut context);
        let generation = lay_out_generation(arena, worker + 1);
        // SAFETY: the caller's contract is the one of the context.
        unsafe { Self::lay_out_context(arena, cp_module, generation[worker as usize], worker, context) }
    }

    /// The given context of the worker of a generation, with a prepared
    /// buffer of its own, written to a block of the arena.
    ///
    /// # Safety
    ///
    /// The context names the configuration at the address, laid out for the
    /// module, and the generation context is the worker's.
    unsafe fn lay_out_context(
        arena: &'static BlockArena,
        cp_module: usize,
        generation: usize,
        worker: u64,
        mut context: bindings::module_ectx,
    ) -> Self {
        let (handler, ..) = module_hooks::<M>();
        let root = arena.root();
        let alloc = |size: usize| arena.alloc(size).as_ptr().addr();
        context.abs_config_gen_ectx = root.ptr(generation);
        if size_of::<M::Prepared<'static>>() != 0 {
            context.abs_module_prepared = root.ptr(alloc(size_of::<M::Prepared<'static>>()));
        }
        let ectx = alloc(size_of::<bindings::module_ectx>());
        // SAFETY: the context block was just allocated.
        unsafe { write(arena, ectx, context) };
        Self {
            arena,
            ectx,
            cp_module,
            worker: bindings::dp_worker { idx: worker, ..Default::default() },
            handler,
            _module: PhantomData,
        }
    }

    /// Runs the commit the module's hook runs over the context, returning its
    /// refusal of the prepared value instead of the hook's status.
    ///
    /// # Safety
    ///
    /// As for the hook in [`Self::on_worker`].
    unsafe fn try_commit(&self) -> Result<(), CommitRefusal> {
        let root = self.arena.root();
        // SAFETY: the context lies in the arena, whose root it is, and its
        // configuration is a published one of the module (caller contract).
        unsafe { try_commit_module::<M>(root.ptr(self.ectx), root.ptr(self.cp_module)) }
    }

    /// The prepared value the commit entry wrote into the context's buffer.
    pub fn prepared(&self) -> &M::Prepared<'static> {
        assert_ne!(0, size_of::<M::Prepared<'static>>(), "a zero-sized value has no buffer");
        let root = self.arena.root();
        // SAFETY: the context and its buffer lie in the arena, committed at
        // construction and written by nothing while the borrow lives.
        unsafe {
            let context = &*root.ptr::<bindings::module_ectx>(self.ectx);
            &*root.ptr::<M::Prepared<'static>>(context.abs_module_prepared.addr())
        }
    }

    /// Sets the round time before the next synchronous callback.
    pub fn set_time(&mut self, now: u64) {
        self.worker.current_time = now;
    }

    /// Calls the handler on the packets as the input list of a front.
    ///
    /// The packets are borrowed mutably because the call rewrites their
    /// `next` links.
    pub fn run(&mut self, packets: &mut [Packet]) {
        let mut front = bindings::packet_front::default();
        if let (Some(first), Some(last)) = (packets.first(), packets.last()) {
            for pair in packets.windows(2) {
                // SAFETY: live buffers of the caller, read by nothing else now.
                unsafe { (*pair[0].packet()).next = pair[1].packet() };
            }
            // SAFETY: as above.
            let end = unsafe { &raw mut (*last.packet()).next };
            front.input = bindings::packet_list { first: first.packet(), last: end };
            front.input_count = packets.len() as u64;
            front.input_bytes = u64::from(FRAME) * packets.len() as u64;
        }
        let handler = self.handler.expect("a module registers its handler");
        // SAFETY: the context lies in the arena, whose root it is, committed
        // at construction; the worker, front and packets are live and ours.
        unsafe { handler(&raw mut self.worker, self.arena.root().ptr(self.ectx), &raw mut front) };
    }
}

/// Lays out a configuration block of a module whose body starts with the
/// words, and returns its address.
///
/// # Safety
///
/// The words, laid out from the start of the configuration body, must form a
/// valid `M::Config` once the caller has written what they leave to it, with
/// zeros valid for the rest of it.
unsafe fn lay_out_config<M>(arena: &'static BlockArena, config: &[u64]) -> usize
where
    M: Module,
{
    const {
        assert!(
            align_of::<ModuleConfig<M::Config>>() <= 64,
            "the configuration is aligned beyond a block of the arena"
        )
    };
    assert!(
        size_of_val(config) <= size_of::<M::Config>(),
        "the words exceed the body"
    );
    let cp_module = arena.alloc(size_of::<ModuleConfig<M::Config>>()).as_ptr().addr();
    // SAFETY: inside the configuration block just allocated, whose body
    // holds the words (size checked above).
    unsafe {
        arena
            .root()
            .ptr::<u64>(cp_module + ModuleConfig::<M::Config>::BODY_OFFSET)
            .copy_from_nonoverlapping(config.as_ptr(), config.len())
    };
    cp_module
}

/// The context of a later generation of a committed one, laid out but not
/// yet committed. Committing it may run at any time, a handler's call of the
/// earlier generation included, as a control plane publishes a generation
/// while workers still run the one before.
pub struct Pending<M> {
    ectx: Ectx<M>,
}

impl<M> Pending<M>
where
    M: Module,
{
    /// Commits the context by the commit the module's hook runs, which
    /// returns its refusal of the prepared value instead of the hook's status.
    pub fn try_commit(self) -> Result<Ectx<M>, CommitRefusal> {
        // SAFETY: the context copies a committed one of the same worker and
        // configuration. Nothing has changed the configuration's descriptors
        // and copied values since, only the worker values they lend.
        unsafe { self.ectx.try_commit() }?;
        Ok(self.ectx)
    }
}

/// Size of the mbuf at the start of a packet allocation.
const MBUF: usize = size_of::<bindings::rte_mbuf>();

/// Bytes of the frame of every packet.
const FRAME: u16 = 60;

/// Offset of the frame in the buffer: the descriptor shares the buffer, so
/// the packet has no headroom past it.
const DATA_OFF: u16 = size_of::<bindings::packet>() as u16;

/// Layout of a packet allocation.
const LAYOUT: Layout =
    match Layout::from_size_align(MBUF + (DATA_OFF + FRAME) as usize, align_of::<bindings::rte_mbuf>()) {
        Ok(layout) => layout,
        Err(_) => panic!("the packet exceeds the address space"),
    };

/// A non-IP packet over one allocation: the mbuf, then the descriptor and
/// the frame, as the dataplane lays them out.
///
/// The allocation ends with the frame, so an SDK write past it leaves the
/// allocation and Miri reports it.
pub struct Packet {
    base: NonNull<u8>,
}

impl Packet {
    /// Packet whose frame is `first` repeated.
    fn new(first: u8) -> Self {
        // SAFETY: the layout has a non-zero size.
        let base = NonNull::new(unsafe { alloc_zeroed(LAYOUT) }).unwrap_or_else(|| handle_alloc_error(LAYOUT));
        // SAFETY: the mbuf and the descriptor are aligned and the frame lies
        // in the buffer, all inside the zeroed allocation.
        unsafe {
            let buffer = base.add(MBUF);
            let mut mbuf = bindings::rte_mbuf {
                buf_addr: buffer.as_ptr().cast(),
                ..Default::default()
            };
            // The offset and lengths, through the unions that alias them.
            mbuf.__bindgen_anon_1.__bindgen_anon_1.data_off = DATA_OFF;
            mbuf.__bindgen_anon_2.__bindgen_anon_1.data_len = FRAME;
            mbuf.__bindgen_anon_2.__bindgen_anon_1.pkt_len = FRAME.into();
            mbuf.__bindgen_anon_2.__bindgen_anon_1.buf_len = DATA_OFF + FRAME;
            base.cast().write(mbuf);
            let packet = bindings::packet {
                mbuf: base.as_ptr().cast(),
                data_len: FRAME,
                ..Default::default()
            };
            buffer.cast().write(packet);
            buffer.add(DATA_OFF.into()).write_bytes(first, FRAME.into());
        }
        Self { base }
    }

    /// The descriptor, at the start of the buffer.
    fn packet(&self) -> *mut bindings::packet {
        // SAFETY: inside the allocation, where the descriptor was written.
        unsafe { self.base.add(MBUF) }.as_ptr().cast()
    }
}

impl Drop for Packet {
    fn drop(&mut self) {
        // SAFETY: allocated in `new` with this layout; no handler is running.
        unsafe { dealloc(self.base.as_ptr(), LAYOUT) }
    }
}

/// Packets of 60 bytes, the first byte of packet `n` being `n`.
pub fn numbered(count: usize) -> Vec<Packet> {
    (0..count).map(|idx| Packet::new(idx as u8)).collect()
}
