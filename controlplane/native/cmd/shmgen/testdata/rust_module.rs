// Three small crates with SDK paths. This input deliberately permits records
// that the SDK's private fields and const constructor prevent in real code.
#![no_std]
#![allow(dead_code)]

#[cfg(shm)]
pub mod opaque {
    #[repr(C)]
    pub struct Opaque<T>(T);
}

#[cfg(shm)]
pub mod rel {
    #[repr(C)]
    pub struct RelPtr<T: ?Sized> {
        offset: isize,
        _target: core::marker::PhantomData<T>,
    }
}

#[cfg(sys)]
pub mod bindings {
    #[allow(non_camel_case_types)]
    #[repr(C)]
    pub struct cp_module([u64; 3]);
    // A wide header leaves room for a real memory context in Go.
    #[allow(non_camel_case_types)]
    #[repr(C)]
    #[cfg(not(wide_header))]
    pub struct cp_object([u64; 5]);
    #[allow(non_camel_case_types)]
    #[repr(C)]
    #[cfg(wide_header)]
    pub struct cp_object([u64; 32]);
}

#[cfg(sys)]
pub mod dp {
    pub mod object {
        #[repr(C)]
        pub struct ObjectConfig<B> {
            header: yanet_shm::opaque::Opaque<crate::bindings::cp_object>,
            body: B,
        }
    }

    pub mod fields {
        #[repr(C)]
        pub struct ObjectLink<O> {
            index: u64,
            marker: core::marker::PhantomData<fn() -> O>,
        }

    }

    pub mod vslice {
        #[repr(C)]
        pub struct VMapExtent {
            block: yanet_shm::rel::RelPtr<u8>,
            bytes: u32,
            extent_count: u32,
        }

        #[repr(C)]
        pub struct VSlice<T> {
            next: yanet_shm::rel::RelPtr<VSlice<u8>>,
            back: yanet_shm::rel::RelPtr<yanet_shm::rel::RelPtr<VSlice<u8>>>,
            extents: yanet_shm::rel::RelPtr<VMapExtent>,
            elem_len: u64,
            _element: core::marker::PhantomData<T>,
        }
    }

    pub mod worker {
        pub trait WorkerShape {
            type Layout;
        }

        impl<T> WorkerShape for T {
            type Layout = Slot<T>;
        }

        #[repr(C)]
        pub struct PerWorker<S: ?Sized + WorkerShape> {
            layout: S::Layout,
        }

        #[repr(C)]
        pub struct Slot<T> {
            slots: yanet_shm::rel::RelPtr<T>,
            workers: u64,
        }
    }

    pub mod module {
        #[repr(C)]
        #[cfg_attr(packed_header, repr(packed))]
        pub struct ModuleConfig<B> {
            header: yanet_shm::opaque::Opaque<crate::bindings::cp_module>,
            body: B,
        }
    }
}

#[cfg(sdk)]
pub mod layout {
    use core::marker::PhantomData;

    use yanet_sys::dp::{fields::ObjectLink, module::ModuleConfig, object::ObjectConfig};

    #[repr(C)]
    pub struct Binding<S, F> {
        facts: F,
        marker: PhantomData<fn() -> S>,
    }

    #[repr(C)]
    pub struct ModuleIdentityV1<M> {
        name: &'static str,
        marker: PhantomData<fn() -> M>,
    }

    #[repr(C)]
    #[cfg_attr(not(packed_header), repr(align(64)))]
    pub struct Body {
        word: u8,
    }

    trait Module {
        type Config;
    }
    struct First;
    struct Second;
    impl Module for First {
        type Config = Body;
    }
    impl Module for Second {
        type Config = Body;
    }
    type Registration<M> = Binding<ModuleConfig<<M as Module>::Config>, ModuleIdentityV1<M>>;

    const fn record<S, M>(name: &'static str) -> Binding<S, ModuleIdentityV1<M>> {
        Binding {
            facts: ModuleIdentityV1 { name, marker: PhantomData },
            marker: PhantomData,
        }
    }

    #[repr(C)]
    struct Constants {
        first_type: Registration<First>,
        second_type: Registration<Second>,
    }
    #[repr(C)]
    struct Single<T> {
        first_type: T,
    }
    static GOOD: Constants = Constants {
        first_type: record("first"),
        second_type: record("second"),
    };
    static DUPLICATE: Constants = Constants {
        first_type: record("first"),
        second_type: record("first"),
    };
    static ONE: Single<Registration<First>> = Single { first_type: record("first") };
    static BARE: Single<&str> = Single { first_type: "first" };
    static WRONG: Single<Binding<Body, ModuleIdentityV1<First>>> = Single { first_type: record("wrong") };
    static INVALID: Single<Registration<First>> = Single { first_type: record("first\0tail") };
    static UNKNOWN: Single<Binding<ModuleConfig<Body>, &str>> = Single {
        first_type: Binding { facts: "first", marker: PhantomData },
    };

    #[repr(C)]
    struct ObjectIdentityV1<O> {
        name: &'static str,
        marker: PhantomData<fn() -> O>,
    }
    // A one-byte body after the header leaves seven bytes of tail padding.
    #[repr(C)]
    struct StateBody {
        word: u8,
    }
    type State<O, B = Body> = Binding<ObjectConfig<B>, ObjectIdentityV1<O>>;
    const fn object<S, O>(name: &'static str) -> Binding<S, ObjectIdentityV1<O>> {
        Binding {
            facts: ObjectIdentityV1 { name, marker: PhantomData },
            marker: PhantomData,
        }
    }
    #[repr(C)]
    struct Pair<A, B> {
        left_type: A,
        right_type: B,
    }
    #[repr(C)]
    struct Linked {
        state: ObjectLink<Second>,
    }
    #[repr(C)]
    struct Table<T>(T);
    #[repr(C)]
    struct Resources {
        tables: [[Table<u64>; 2]; 1],
        other: [Table<i64>; 2],
    }
    static RESOURCES: Pair<State<First, Resources>, State<Second, Resources>> = Pair {
        left_type: object("first"),
        right_type: object("right"),
    };
    static OBJECTS: Pair<State<First>, State<Second>> = Pair {
        left_type: object("first"),
        right_type: object("right"),
    };
    static PADDED: Pair<State<First, StateBody>, State<Second, StateBody>> = Pair {
        left_type: object("first"),
        right_type: object("right"),
    };
    static REPEATED: Pair<State<First>, State<First>> = Pair {
        left_type: object("a"),
        right_type: object("b"),
    };
    static CLASH: Pair<State<First>, State<Second>> = Pair {
        left_type: object("a"),
        right_type: object("a"),
    };
    static WRONG_KIND: Pair<Registration<First>, State<Second>> = Pair {
        left_type: record("a"),
        right_type: object("b"),
    };
    static WRONG_ROOT: Pair<Binding<ModuleConfig<Body>, ObjectIdentityV1<First>>, State<Second>> = Pair {
        left_type: object("a"),
        right_type: object("b"),
    };
    static UNBOUND: Single<Binding<ModuleConfig<Linked>, ModuleIdentityV1<First>>> =
        Single { first_type: record("linked") };
    static DIRECT: Single<Binding<ModuleConfig<ObjectLink<Second>>, ModuleIdentityV1<First>>> =
        Single { first_type: record("direct") };
    static LEFT: SingleObject<State<First>> = SingleObject { left_type: object("first") };

    /// A component's record, which a Go package mirrors generically.
    pub mod slab {
        #[repr(C)]
        pub struct Storage<T> {
            free: u64,
            slots: yanet_sys::dp::vslice::VSlice<T>,
        }
    }
    #[repr(C)]
    struct Peer {
        address: [u8; 16],
    }
    /// A worker's record that owns two runs of values and a component.
    #[repr(C)]
    struct Flow {
        order: yanet_sys::dp::vslice::VSlice<u64>,
        keys: yanet_sys::dp::vslice::VSlice<u32>,
        peers: slab::Storage<Peer>,
        count: u64,
    }
    #[repr(C)]
    struct Fleet {
        flows: yanet_sys::dp::worker::PerWorker<Flow>,
        counts: yanet_sys::dp::worker::PerWorker<u64>,
        slabs: yanet_sys::dp::worker::PerWorker<slab::Storage<u32>>,
    }
    static WORKERS: SingleObject<State<First, Fleet>> = SingleObject { left_type: object("fleet") };
    #[repr(C)]
    struct SingleObject<T> {
        left_type: T,
    }

    #[unsafe(no_mangle)]
    pub extern "C" fn retain() {
        core::hint::black_box((&GOOD, &DUPLICATE, &ONE, &BARE, &WRONG, &INVALID, &UNKNOWN));
        core::hint::black_box((&OBJECTS, &REPEATED, &CLASH, &WRONG_KIND, &WRONG_ROOT, &UNBOUND));
        core::hint::black_box((&DIRECT, &LEFT, &PADDED, &RESOURCES, &WORKERS));
    }
}

#[cfg(sdk)]
#[panic_handler]
fn panic(_: &core::panic::PanicInfo<'_>) -> ! {
    loop {
        core::hint::spin_loop()
    }
}
