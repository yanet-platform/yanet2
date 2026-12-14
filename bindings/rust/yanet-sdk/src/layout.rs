//! Build-time facts for `shmgen`. Keep these values in the layout target's
//! constants static, never in the shared-memory allocation.

use core::marker::PhantomData;

use crate::{Module, ModuleConfig, Object, ObjectConfig};

/// Facts about one concrete storage type. Only the facts occupy bytes.
#[repr(C)]
pub struct Binding<Subject, Facts> {
    facts: Facts,
    _subject: PhantomData<fn() -> Subject>,
}

/// A module registration. Two modules can share a configuration type.
#[repr(C)]
pub struct ModuleIdentityV1<M> {
    name: &'static str,
    _module: PhantomData<fn() -> M>,
}

/// The registered name and complete allocation of `M`.
pub type ModuleBinding<M> = Binding<ModuleConfig<<M as Module>::Config>, ModuleIdentityV1<M>>;

/// Bind `M` to the same name and body as its exported plugin.
#[must_use]
pub const fn module<M>() -> ModuleBinding<M>
where
    M: Module,
{
    yanet_sys::dp::__private::check_module::<M>();
    Binding {
        facts: ModuleIdentityV1 { name: M::NAME, _module: PhantomData },
        _subject: PhantomData,
    }
}

/// The identity of a linked object is `O`, not its configuration type.
#[repr(C)]
pub struct ObjectIdentityV1<O> {
    name: &'static str,
    _object: PhantomData<fn() -> O>,
}

/// The registered type and complete allocation of `O`.
pub type ObjectBinding<O> = Binding<ObjectConfig<<O as Object>::Config>, ObjectIdentityV1<O>>;

/// Bind `O` to the same type and body as its exported plugin.
#[must_use]
pub const fn object<O>() -> ObjectBinding<O>
where
    O: Object,
{
    yanet_sys::dp::__private::check_object::<O>();
    Binding {
        facts: ObjectIdentityV1 { name: O::TYPE, _object: PhantomData },
        _subject: PhantomData,
    }
}
