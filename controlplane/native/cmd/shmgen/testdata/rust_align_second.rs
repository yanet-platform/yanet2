#![no_std]

#[repr(C, align(16))]
pub struct Shared {
    value: [u64; 2],
}

#[repr(u8)]
pub enum Mode {
    Value = 2,
}
#[repr(u8)]
pub enum SignedMode {
    Value = 1,
}
#[repr(C, u8)]
pub enum Tagged {
    Empty = 0,
    Value { value: u32 } = 2,
}
#[repr(C, u8)]
pub enum Payload {
    Empty,
    Value { value: f32 },
}

#[unsafe(no_mangle)]
pub extern "C" fn second() {
    core::hint::black_box((&SAME, &DIFFERENT, &SIGNEDNESS));
    core::hint::black_box(core::ptr::null::<(Shared, Mode, SignedMode, Tagged, Payload)>());
}

#[repr(C)]
pub struct Constants {
    value: u64,
}
pub static SAME: Constants = Constants { value: 11 };
pub static DIFFERENT: Constants = Constants { value: 22 };

#[repr(C)]
pub struct SignedConstants {
    value: i64,
}
pub static SIGNEDNESS: SignedConstants = SignedConstants { value: 11 };
