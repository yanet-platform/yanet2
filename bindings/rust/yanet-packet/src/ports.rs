use zerocopy::{FromBytes, Immutable, KnownLayout, Unaligned, byteorder::network_endian::U16};

use crate::{ParseError, split_header};

/// The first four bytes shared by TCP and UDP headers.
#[derive(Debug, Clone, Copy, PartialEq, Eq, FromBytes, KnownLayout, Immutable, Unaligned)]
#[repr(C)]
pub struct Ports {
    src: U16,
    dst: U16,
}

impl Ports {
    /// Splits off the ports even when the rest of the header is absent.
    ///
    /// # Errors
    ///
    /// [`ParseError::Truncated`] if either port is incomplete.
    #[inline]
    pub fn from_prefix(buf: &[u8]) -> Result<(&Self, &[u8]), ParseError> {
        split_header(buf)
    }

    /// Source port, in host byte order.
    #[inline]
    pub fn src_port(&self) -> u16 {
        self.src.get()
    }

    /// Destination port, in host byte order.
    #[inline]
    pub fn dst_port(&self) -> u16 {
        self.dst.get()
    }
}

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_ports_from_prefix_consumes_only_the_two_network_order_ports() {
        let bytes = [0x12, 0x34, 0xab, 0xcd, 0xff];
        let (ports, rest) = Ports::from_prefix(&bytes).unwrap();
        assert_eq!((0x1234, 0xabcd), (ports.src_port(), ports.dst_port()));
        assert_eq!([0xff], rest);
    }

    #[test]
    fn test_ports_from_prefix_refuses_partial_destination() {
        let expected = ParseError::Truncated { needed: 4, available: 3 };
        assert_eq!(expected, Ports::from_prefix(&[0; 3]).unwrap_err());
    }
}
