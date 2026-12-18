//! A prepare step's refusal of the generation it prepares.

use core::{
    fmt::{self, Display, Formatter},
    num::NonZeroU16,
};

use crate::bindings;

/// A module's or object type's refusal of the generation its prepare step
/// runs for, as a positive errno.
///
/// The dataplane switches no worker to a generation one of whose contexts
/// refuses. The previous generation stays active, the refused one's contexts
/// are released, and its publisher reports the errno with the module or
/// object type and the worker.
#[derive(Clone, Copy, Debug, PartialEq, Eq)]
pub struct Refusal(NonZeroU16);

impl Refusal {
    /// The refusal of a value the generation cannot be prepared with,
    /// `EINVAL`, as for a prepared value two of whose handles lend one block.
    pub const INVALID: Self = Self(NonZeroU16::new(bindings::EINVAL as u16).unwrap());

    /// A refusal with the errno.
    pub const fn new(errno: NonZeroU16) -> Self {
        Self(errno)
    }

    /// The positive errno of the refusal.
    pub const fn errno(self) -> NonZeroU16 {
        match self {
            Self(errno) => errno,
        }
    }
}

impl Display for Refusal {
    fn fmt(&self, f: &mut Formatter<'_>) -> Result<(), fmt::Error> {
        match self {
            Self(errno) => write!(f, "the generation is refused with errno {errno}"),
        }
    }
}
