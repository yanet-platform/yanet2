#![no_std]

#[repr(C, align(8))]
pub struct Shared {
    value: [u64; 2],
}

#[repr(u8)]
pub enum Mode {
    Value = 1,
}
#[repr(i8)]
pub enum SignedMode {
    Value = 1,
}
#[repr(C, u8)]
pub enum Tagged {
    Empty = 0,
    Value { value: u32 } = 1,
}
#[repr(C, u8)]
pub enum Payload {
    Empty,
    Value { value: u32 },
}

#[repr(C)]
pub struct Holder {
    mode: Mode,
}
#[repr(C)]
pub struct SignedHolder {
    mode: SignedMode,
}

#[unsafe(no_mangle)]
pub extern "C" fn first() {
    core::hint::black_box((&SAME, &DIFFERENT, &SIGNEDNESS));
    core::hint::black_box(core::ptr::null::<(
        Shared,
        Mode,
        SignedMode,
        Tagged,
        Payload,
        Holder,
        SignedHolder,
    )>());
}

#[repr(C)]
pub struct Constants {
    value: u64,
}
pub static SAME: Constants = Constants { value: 11 };
pub static DIFFERENT: Constants = Constants { value: 11 };
pub static SIGNEDNESS: Constants = Constants { value: 11 };
