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
    core::hint::black_box(core::ptr::null::<(Shared, Mode, SignedMode, Tagged, Payload)>());
}
