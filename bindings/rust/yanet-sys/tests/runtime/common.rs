//! Fixture of the runtime reach test: only what the runtime reads, laid out
//! by hand, as the control plane would, in the block arena.
//!
//! It follows no packet rule of C and no rule of the dataplane. The dataplane
//! bench includes it too, so a change here moves the bench's figures.

use alloc::alloc::{alloc_zeroed, dealloc, handle_alloc_error};
use core::{
    alloc::Layout,
    marker::PhantomData,
    mem::{align_of, size_of, size_of_val},
    ptr::NonNull,
};

use yanet_sdk_testing::BlockArena;
use yanet_sys::{
    bindings,
    dp::{
        __private::{ClaimOverlap, module_hooks, object_hook, try_commit_module, try_commit_object},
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
    if let Some(commit) = object_hook::<O>() {
        let root = arena.root();
        // SAFETY: the context lies in the arena, whose root it is, laid out
        // for the type with its buffer (caller contract).
        unsafe { commit(root.ptr(object_ectx), root.ptr(object)) };
    }
}

/// Runs the commit an object type's hook runs over the object's context,
/// returning its refusal of the prepared value instead of aborting.
///
/// # Safety
///
/// As for [`commit_object`].
pub unsafe fn try_commit_object_of<O: Object>(
    arena: &'static BlockArena,
    object_ectx: usize,
    object: usize,
) -> Result<(), ClaimOverlap> {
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

/// Lays out a generation of a context per worker up to the given one, as C
/// builds one, and returns the given worker's context, so the dataplane
/// shim's lookup finds that worker for a module context of it.
///
/// Every reference is a self-relative offset, as C stores it; a generation
/// context names its generation from its first word, and the table holds an
/// entry per worker, at the worker's index.
fn lay_out_generation(arena: &'static BlockArena, worker: u64) -> usize {
    let alloc = |size: usize| arena.alloc(size).as_ptr().addr();
    let count = worker + 1;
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
    contexts[worker as usize]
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
        // SAFETY: the caller's contract is the one of the layout.
        let (ectx, cp_module) = unsafe { Self::lay_out(worker, config, setup) };
        let root = ectx.arena.root();
        let (_, commit) = module_hooks::<M>();
        let commit = commit.expect("a module registers its commit hook");
        // SAFETY: the context lies in the arena, whose root it is, and its
        // configuration is a published one of the module (caller contract).
        unsafe { commit(root.ptr(ectx.ectx), root.ptr(cp_module)) };
        ectx
    }

    /// Context of a module laid out as [`Self::on_worker`] lays it out, and
    /// committed by the commit the module's hook runs, which returns its
    /// refusal of the prepared value instead of aborting.
    ///
    /// # Safety
    ///
    /// As for [`Self::on_worker`].
    pub unsafe fn try_on_worker(
        worker: u64,
        config: &[u64],
        setup: impl FnOnce(&'static BlockArena, usize, &mut bindings::module_ectx),
    ) -> Result<Self, ClaimOverlap> {
        // SAFETY: the caller's contract is the one of the layout.
        let (ectx, cp_module) = unsafe { Self::lay_out(worker, config, setup) };
        let root = ectx.arena.root();
        // SAFETY: as for the hook in `on_worker`.
        unsafe { try_commit_module::<M>(root.ptr(ectx.ectx), root.ptr(cp_module)) }?;
        Ok(ectx)
    }

    /// The context of a module, not yet committed, and its configuration's
    /// address, laid out as [`Self::on_worker`] describes.
    ///
    /// # Safety
    ///
    /// As for [`Self::on_worker`].
    unsafe fn lay_out(
        worker: u64,
        config: &[u64],
        setup: impl FnOnce(&'static BlockArena, usize, &mut bindings::module_ectx),
    ) -> (Self, usize) {
        const {
            assert!(
                align_of::<ModuleConfig<M::Config>>() <= 64,
                "the configuration is aligned beyond a block of the arena"
            )
        };
        let (handler, _) = module_hooks::<M>();
        assert!(
            size_of_val(config) <= size_of::<M::Config>(),
            "the words exceed the body"
        );
        let arena = BlockArena::new();
        let root = arena.root();
        let alloc = |size: usize| arena.alloc(size).as_ptr().addr();
        let cp_module = alloc(size_of::<ModuleConfig<M::Config>>());
        // SAFETY: inside the configuration block just allocated, whose body
        // holds the words (size checked above).
        unsafe {
            root.ptr::<u64>(cp_module + ModuleConfig::<M::Config>::BODY_OFFSET)
                .copy_from_nonoverlapping(config.as_ptr(), config.len())
        };
        let mut context = bindings::module_ectx {
            abs_cp_module: root.ptr(cp_module),
            abs_config_gen_ectx: root.ptr(lay_out_generation(arena, worker)),
            ..Default::default()
        };
        if size_of::<M::Prepared<'static>>() != 0 {
            context.abs_module_prepared = root.ptr(alloc(size_of::<M::Prepared<'static>>()));
        }
        setup(arena, cp_module + ModuleConfig::<M::Config>::BODY_OFFSET, &mut context);
        let ectx = alloc(size_of::<bindings::module_ectx>());
        // SAFETY: the context block was just allocated.
        unsafe { write(arena, ectx, context) };
        let ectx = Self {
            arena,
            ectx,
            worker: bindings::dp_worker { idx: worker, ..Default::default() },
            handler,
            _module: PhantomData,
        };
        (ectx, cp_module)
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
