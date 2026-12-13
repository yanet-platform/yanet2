// Three small crates with SDK paths. This input deliberately permits records
// that the SDK's private fields and const constructor prevent in real code.
#![no_std]
#![allow(dead_code)]

#[cfg(shm)]
pub mod opaque {
    #[repr(C)]
    pub struct Opaque<T>(T);
}

#[cfg(sys)]
pub mod bindings {
    #[allow(non_camel_case_types)]
    #[repr(C)]
    pub struct cp_module([u64; 3]);
}

#[cfg(sys)]
pub mod dp {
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

    use yanet_sys::dp::module::ModuleConfig;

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

    #[unsafe(no_mangle)]
    pub extern "C" fn retain() {
        core::hint::black_box((&GOOD, &DUPLICATE, &ONE, &BARE, &WRONG, &INVALID, &UNKNOWN));
    }
}

#[cfg(sdk)]
#[panic_handler]
fn panic(_: &core::panic::PanicInfo<'_>) -> ! {
    loop {
        core::hint::spin_loop()
    }
}
