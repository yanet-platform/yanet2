//! One's-complement checksum arithmetic.
//!
//! The incremental helpers port the C checksum helpers bit for bit. All values
//! are numeric 16-bit words read in network byte order; the C code keeps the
//! same values in host order, which is a byte swap of the same arithmetic.
//! They update a checksum for covered bytes no header type names, such as TCP
//! options or a payload; a header's own fields change through its mutation.

use core::net::{Ipv4Addr, Ipv6Addr};

use crate::{fold, no_zero};

/// Unfolded one's-complement sum of the bytes as native-order 16-bit words.
///
/// The sum is independent of byte order (RFC 1071, section 2): folded, it is
/// the sum of the big-endian words in network byte order, which one
/// conversion makes numeric, and the loop stays a plain widening add that
/// vectorizes. An odd trailing byte is the high byte of a final big-endian
/// word. The 32-bit words halve the additions and fold to the same value as
/// 16-bit ones, as 2^16 is 1 modulo 0xffff. The 64-bit accumulator cannot
/// overflow below 16 GiB of data, unlike the 32-bit C one.
#[inline]
fn partial_sum(data: &[u8]) -> u64 {
    let (chunks, remainder) = data.as_chunks::<4>();
    let mut acc: u64 = chunks.iter().map(|&chunk| u64::from(u32::from_ne_bytes(chunk))).sum();
    match *remainder {
        [] => {}
        [hi] => acc += u64::from(u16::from_ne_bytes([hi, 0])),
        [hi, lo] => acc += u64::from(u16::from_ne_bytes([hi, lo])),
        [b0, b1, hi, ..] => acc += u64::from(u16::from_ne_bytes([b0, b1])) + u64::from(u16::from_ne_bytes([hi, 0])),
    }
    acc
}

/// Folded one's-complement sum of the bytes, not complemented.
///
/// Equals the C sum of the same bytes up to a byte swap of the result.
#[inline]
pub fn sum(data: &[u8]) -> u16 {
    u16::from_be(fold(partial_sum(data)))
}

/// Folded one's-complement sum of the slices' bytes taken in order as one
/// run, not complemented: [`sum`] of their concatenation, without copying it.
///
/// Sums a run that lies in several buffers, such as the segments of a chained
/// packet.
pub fn sum_slices<'a>(slices: impl IntoIterator<Item = &'a [u8]>) -> u16 {
    let mut checksum = InternetChecksum::new();
    for slice in slices {
        checksum.write(slice);
    }
    u16::from_be(checksum.folded())
}

/// One's-complement addition with end-around carry.
fn plus(val0: u16, val1: u16) -> u16 {
    let sum = val0.wrapping_add(val1);
    if sum < val0 { sum.wrapping_add(1) } else { sum }
}

/// One's-complement subtraction with end-around borrow.
fn minus(val0: u16, val1: u16) -> u16 {
    let sum = val0.wrapping_sub(val1);
    if sum > val0 { sum.wrapping_sub(1) } else { sum }
}

fn replace_words(cksum: u16, old: &[u8], new: &[u8]) -> u16 {
    let (olds, _) = old.as_chunks::<2>();
    let (news, _) = new.as_chunks::<2>();
    let mut acc = !cksum;
    for (&old, &new) in olds.iter().zip(news) {
        acc = minus(acc, u16::from_be_bytes(old));
        acc = plus(acc, u16::from_be_bytes(new));
    }
    acc
}

/// Replaces one word covered by a checksum and returns the new checksum.
///
/// Port of the DSCP rewrite of the C code, which is the form used for IPv4
/// header checksums: the complement of an all-ones sum is stored as zero.
pub fn update(cksum: u16, old: u16, new: u16) -> u16 {
    !plus(minus(!cksum, old), new)
}

/// Same as [`update`], but never produces zero.
///
/// Port of the MSS clamp of the C code: an all-ones sum is kept as all-ones.
/// Required for UDP, where a zero checksum means "no checksum".
pub fn update_no_zero(cksum: u16, old: u16, new: u16) -> u16 {
    no_zero(plus(minus(!cksum, old), new))
}

/// Replaces a run of consecutive covered words by new ones.
///
/// Both runs are read as whole big-endian words, a shorter run limits the
/// count and an odd tail byte is ignored. Used for 4- and 16-byte addresses.
pub fn update_bytes(cksum: u16, old: &[u8], new: &[u8]) -> u16 {
    !replace_words(cksum, old, new)
}

/// Same as [`update_bytes`], but never produces zero.
pub fn update_bytes_no_zero(cksum: u16, old: &[u8], new: &[u8]) -> u16 {
    no_zero(replace_words(cksum, old, new))
}

/// Unfolded sum of the IPv4 pseudo header as native-order words; only its
/// [`fold`] is meaningful.
///
/// The protocol and the length enter as their words in network byte order.
#[inline]
fn pseudo_sum_ipv4(src: [u8; 4], dst: [u8; 4], protocol: u8, l4_len: u16) -> u64 {
    partial_sum(&src) + partial_sum(&dst) + u64::from(u16::from(protocol).to_be()) + u64::from(l4_len.to_be())
}

/// Unfolded sum of the IPv6 pseudo header as native-order words; only its
/// [`fold`] is meaningful.
///
/// The length and the next header enter as their 32-bit words in network
/// byte order.
#[inline]
fn pseudo_sum_ipv6(src: [u8; 16], dst: [u8; 16], next_header: u8, l4_len: u32) -> u64 {
    partial_sum(&src) + partial_sum(&dst) + u64::from(l4_len.to_be()) + u64::from(u32::from(next_header).to_be())
}

/// Streaming Internet checksum of the bytes written, taken in order as one
/// run, after an optional IPv4 or IPv6 pseudo header.
///
/// The run's words start at its even bytes, so a write that starts at an odd
/// byte holds each byte in the other half of a word than its own sum reads it
/// in: that sum is the byte swap of the write's share (RFC 1071, section 2).
/// The writes that start at odd bytes are summed together, and their sum is
/// folded before the one swap, which keeps its carries. The value holds no
/// bytes, and its sums cannot overflow below 16 GiB of writes.
#[derive(Clone, Debug, Default)]
pub struct InternetChecksum {
    /// Unfolded sum of the pseudo header and of the writes that start at even
    /// bytes of the run.
    even: u64,
    /// Unfolded sum of the writes that start at odd bytes, as their own sums
    /// read them.
    odd: u64,
    /// Whether the run written so far is odd in length.
    odd_len: bool,
}

impl InternetChecksum {
    /// Starts an empty run without a pseudo header.
    #[inline]
    pub const fn new() -> Self {
        Self { even: 0, odd: 0, odd_len: false }
    }

    /// Starts a run with the IPv4 pseudo header of an upper-layer segment of
    /// the length.
    ///
    /// The length is the upper-layer length the pseudo header carries,
    /// normally the total of the writes that follow. A run whose writes add
    /// up to another total is summed against the length as given. The length
    /// contributes its low 16 bits: a segment longer than 65535 bytes cannot
    /// be an IPv4 one.
    #[inline]
    pub fn new4(src: Ipv4Addr, dst: Ipv4Addr, protocol: u8, len: usize) -> Self {
        Self {
            even: pseudo_sum_ipv4(src.octets(), dst.octets(), protocol, len as u16),
            ..Self::new()
        }
    }

    /// Starts a run with the IPv6 pseudo header of an upper-layer segment of
    /// the length.
    ///
    /// The length is the upper-layer length the pseudo header carries,
    /// normally the total of the writes that follow. A run whose writes add
    /// up to another total is summed against the length as given. The length
    /// contributes its low 32 bits. The protocol is the upper-layer one, which
    /// follows any extension headers, not the next header field of the fixed
    /// header.
    #[inline]
    pub fn new6(src: Ipv6Addr, dst: Ipv6Addr, protocol: u8, len: usize) -> Self {
        Self {
            even: pseudo_sum_ipv6(src.octets(), dst.octets(), protocol, len as u32),
            ..Self::new()
        }
    }

    /// Appends the bytes to the run, whatever the parity of its length.
    ///
    /// Returns the accumulator itself, so that writes chain into one
    /// expression.
    #[inline]
    pub fn write(&mut self, bytes: &[u8]) -> &mut Self {
        let sum = partial_sum(bytes);
        if self.odd_len {
            self.odd += sum;
        } else {
            self.even += sum;
        }
        self.odd_len ^= !bytes.len().is_multiple_of(2);
        self
    }

    /// The numeric checksum of a run written with its checksum field zero,
    /// which the field stores in network byte order.
    ///
    /// A UDP checksum that computes to zero is sent as `0xffff`, as zero in
    /// the UDP field means no checksum (RFC 768). The caller maps it.
    #[inline]
    pub fn finish(&self) -> u16 {
        !u16::from_be(self.folded())
    }

    /// Whether a run written with its received checksum field verifies.
    ///
    /// It does when the run and the pseudo header sum to all-ones, which
    /// reads the same in either byte order.
    #[inline]
    pub fn is_valid(&self) -> bool {
        self.folded() == 0xffff
    }

    /// The folded sum of the run as native-order words, the share of the
    /// writes at odd bytes swapped into place.
    #[inline]
    fn folded(&self) -> u16 {
        fold(self.even + u64::from(fold(self.odd).swap_bytes()))
    }
}

#[cfg(test)]
mod tests {
    use proptest::{collection::vec, prelude::*, sample::Index};

    use super::*;
    use crate::testing::{self, Family};

    /// The slices the cuts split the bytes into, in order; repeated cuts make
    /// empty slices.
    fn split<'a>(data: &'a [u8], cuts: &[Index]) -> Vec<&'a [u8]> {
        let mut ends: Vec<usize> = cuts.iter().map(|cut| cut.index(data.len() + 1)).collect();
        ends.sort_unstable();
        let mut start = 0;
        let mut parts = Vec::with_capacity(ends.len() + 1);
        for end in ends {
            parts.push(&data[start..end]);
            start = end;
        }
        parts.push(&data[start..]);
        parts
    }

    /// The C reducer: folds a 32-bit accumulator with two end-around
    /// carries; the second fold cannot overflow 16 bits.
    fn reduce(cksum: u32) -> u16 {
        let cksum = (cksum >> 16) + (cksum & 0xffff);
        let cksum = (cksum >> 16) + (cksum & 0xffff);
        cksum as u16
    }

    /// The C checksum of the bytes: little-endian words, reduced, in host
    /// order.
    fn c_csum(data: &[u8]) -> u16 {
        let mut result: u32 = 0;
        let mut rest = data;
        while let [a, b, tail @ ..] = rest {
            result = result.wrapping_add(u32::from(u16::from_le_bytes([*a, *b])));
            rest = tail;
        }
        if let [a] = rest {
            result = result.wrapping_add(u32::from(*a));
        }
        reduce(result)
    }

    /// The C one's-complement addition, the oracle for `plus`.
    fn c_plus(val0: u16, val1: u16) -> u16 {
        let mut sum = val0.wrapping_add(val1);
        if sum < val0 {
            sum += 1;
        }
        sum
    }

    /// The C one's-complement subtraction, the oracle for `minus`.
    fn c_minus(val0: u16, val1: u16) -> u16 {
        let mut sum = val0.wrapping_sub(val1);
        if sum > val0 {
            sum -= 1;
        }
        sum
    }

    /// A TCP segment over IPv4 from `192.0.2.1:49152` to `198.51.100.2:443`
    /// with the data "hello!", its checksum field zero, and its checksum,
    /// computed word by word outside this code.
    fn known_tcp_ipv4() -> (Ipv4Addr, Ipv4Addr, [u8; 26], u16) {
        let segment = [
            0xc0, 0x00, 0x01, 0xbb, 0x00, 0x00, 0x00, 0x01, 0x00, 0x00, 0x00, 0x01, 0x50, 0x18, 0xff, 0xff, 0x00, 0x00,
            0x00, 0x00, b'h', b'e', b'l', b'l', b'o', b'!',
        ];
        let (src, dst) = (Ipv4Addr::new(192, 0, 2, 1), Ipv4Addr::new(198, 51, 100, 2));
        (src, dst, segment, 0xbdde)
    }

    /// A UDP datagram over IPv6 from `[2001:db8::1]:53` to
    /// `[2001:db8::2]:33000` with the data "hello", odd in length, its checksum
    /// field zero, and its checksum, computed word by word outside this code.
    fn known_udp_ipv6() -> (Ipv6Addr, Ipv6Addr, [u8; 13], u16) {
        let segment = [
            0x00, 0x35, 0x80, 0xe8, 0x00, 0x0d, 0x00, 0x00, b'h', b'e', b'l', b'l', b'o',
        ];
        let src = Ipv6Addr::new(0x2001, 0xdb8, 0, 0, 0, 0, 0, 1);
        let dst = Ipv6Addr::new(0x2001, 0xdb8, 0, 0, 0, 0, 0, 2);
        (src, dst, segment, 0xdf6f)
    }

    /// verifies that the bytes of RFC 1071's numerical example (section 3)
    /// sum to its result, which the RFC reaches in either byte order.
    #[test]
    fn test_sum_rfc1071_example() {
        assert_eq!(0xddf2, sum(&[0x00, 0x01, 0xf2, 0x03, 0xf4, 0xf5, 0xf6, 0xf7]));
    }

    #[test]
    fn test_sum_odd_tail_is_high_byte() {
        assert_eq!(0x0102 + 0x0300, sum(&[1, 2, 3]));
    }

    #[test]
    fn test_sum_odd_tail_after_words_is_high_byte() {
        // 0x0001 + 0xf203 + 0xf4f5 + 0xf600 is 0x2_dcf9, which folds to 0xdcfb.
        assert_eq!(0xdcfb, sum(&[0x00, 0x01, 0xf2, 0x03, 0xf4, 0xf5, 0xf6]));
    }

    /// verifies that runs of the word 0x0100 as long as full segments sum to
    /// their count of words times 0x0100, folded, an odd tail being one more.
    #[test]
    fn test_sum_long_runs_of_one_word() {
        let run = [1u8, 0].repeat(710);
        // 710 words are 0x2_c600, which folds to 0xc602.
        assert_eq!(0xc602, sum(&run));
        // 268 words and the tail are 0x1_0d00, which folds to 0x0d01.
        assert_eq!(0x0d01, sum(&run[..537]));
    }

    #[test]
    fn test_sum_slices_odd_start_is_low_byte() {
        assert_eq!(0x0102 + 0x0300, sum_slices([&[1u8][..], &[2, 3]]));
        assert_eq!(0x0102 + 0x0300, sum_slices([&[1u8][..], &[], &[2], &[3]]));
        assert_eq!(0, sum_slices([]));
    }

    /// verifies that a run as long as a full segment, cut at odd offsets into
    /// slices hundreds of bytes long, sums as the whole run.
    #[test]
    fn test_sum_slices_long_run_cut_at_odd_offsets() {
        let run: Vec<u8> = (0..1420u32).map(|i| (i * 151 + 7) as u8).collect();
        let slices = [&run[..1], &run[1..538], &run[538..1001], &run[1001..]];
        assert_eq!(sum(&run), sum_slices(slices));
    }

    #[test]
    fn test_sum_slices_odd_start_keeps_carries() {
        // The second slice sums to 0x1_0000_feff unfolded: a swap of its low
        // 16 bits would give 0xfffe.
        let data = [0, 0xff, 0xff, 0xff, 0xff, 0xff];
        assert_eq!(0x00ff, sum(&data));
        assert_eq!(0x00ff, sum_slices([&data[..1], &data[1..]]));
    }

    #[test]
    fn test_reduce_two_folds() {
        assert_eq!(0xffff, reduce(0xffff));
        assert_eq!(0x0001, reduce(0x1_0000));
        assert_eq!(0xffff, reduce(0x1_fffe));
        assert_eq!(0xffff, reduce(0xffff_ffff));
    }

    #[test]
    fn test_plus_minus_match_c_at_edges() {
        let edges = [0u16, 1, 2, 0x7fff, 0x8000, 0xfffe, 0xffff];
        for a in edges {
            for b in edges {
                assert_eq!(c_plus(a, b), plus(a, b), "plus {a:#x} {b:#x}");
                assert_eq!(c_minus(a, b), minus(a, b), "minus {a:#x} {b:#x}");
            }
        }
    }

    #[test]
    fn test_plus_minus_all_ones_is_identity() {
        assert_eq!(0xffff, plus(0xffff, 0));
        assert_eq!(0xffff, minus(0xffff, 0));
        assert_eq!(0x0001, plus(0xffff, 1));
        assert_eq!(0xfffe, minus(0xffff, 1));
        assert_eq!(0, minus(0xffff, 0xffff));
    }

    #[test]
    fn test_update_unchanged_word_keeps_checksum_value() {
        for c in [0x0001u16, 0x1234, 0xfffe] {
            assert_eq!(c, update(c, 0xabcd, 0xabcd));
        }
    }

    #[test]
    fn test_update_zero_and_all_ones_corners() {
        assert_eq!(0x0000, update(0xffff, 0x1234, 0x1234));
        assert_eq!(0xffff, update_no_zero(0xffff, 0x1234, 0x1234));
        // Inner sum all-ones: plain stores zero, no-zero stores all-ones.
        assert_eq!(0x0000, update(0x0000, 0x0000, 0x0000));
        assert_eq!(0xffff, update_no_zero(0x0000, 0x0000, 0x0000));
    }

    #[test]
    fn test_internet_checksum_matches_explicit_pseudo_header() {
        let segment = [0x12, 0x34, 0x00, 0x35, 0x00, 0x0b, 0x00, 0x00, 1, 2, 3];
        let (src, dst) = (Ipv4Addr::new(10, 0, 0, 1), Ipv4Addr::new(192, 168, 1, 2));
        let mut bytes = [0u8; 12 + 11];
        bytes[0..4].copy_from_slice(&src.octets());
        bytes[4..8].copy_from_slice(&dst.octets());
        bytes[9] = 17;
        bytes[10..12].copy_from_slice(&(segment.len() as u16).to_be_bytes());
        bytes[12..].copy_from_slice(&segment);
        let cksum = InternetChecksum::new4(src, dst, 17, segment.len())
            .write(&segment)
            .finish();
        assert_eq!(!sum(&bytes), cksum);

        let (src, dst) = (Ipv6Addr::new(0x2001, 0xdb8, 0, 0, 0, 0, 0, 1), Ipv6Addr::LOCALHOST);
        let mut bytes = [0u8; 40 + 11];
        bytes[0..16].copy_from_slice(&src.octets());
        bytes[16..32].copy_from_slice(&dst.octets());
        bytes[32..36].copy_from_slice(&(segment.len() as u32).to_be_bytes());
        bytes[39] = 17;
        bytes[40..].copy_from_slice(&segment);
        let cksum = InternetChecksum::new6(src, dst, 17, segment.len())
            .write(&segment)
            .finish();
        assert_eq!(!sum(&bytes), cksum);
    }

    #[test]
    fn test_pseudo_sums_ipv4_ipv6() {
        assert_eq!(
            fold(0x0a00 + 0x0001 + 0xc0a8 + 0x0102 + 6 + 40),
            u16::from_be(fold(pseudo_sum_ipv4([10, 0, 0, 1], [192, 168, 1, 2], 6, 40)))
        );
        let src = [1u8; 16];
        let dst = [2u8; 16];
        let expected = 8 * 0x0101 + 8 * 0x0202 + 1 + 0x0002 + 17;
        assert_eq!(
            fold(expected),
            u16::from_be(fold(pseudo_sum_ipv6(src, dst, 17, 0x1_0002)))
        );
    }

    #[test]
    fn test_internet_checksum_new4_known_tcp_segment() {
        let (src, dst, segment, cksum) = known_tcp_ipv4();
        assert_eq!(
            cksum,
            InternetChecksum::new4(src, dst, 6, segment.len())
                .write(&segment)
                .finish()
        );
    }

    #[test]
    fn test_internet_checksum_new6_known_udp_datagram() {
        let (src, dst, segment, cksum) = known_udp_ipv6();
        assert_eq!(
            cksum,
            InternetChecksum::new6(src, dst, 17, segment.len())
                .write(&segment)
                .finish()
        );
    }

    #[test]
    fn test_internet_checksum_new4_is_valid_known_tcp_segment() {
        let (src, dst, mut segment, cksum) = known_tcp_ipv4();
        segment[16..18].copy_from_slice(&cksum.to_be_bytes());
        assert!(
            InternetChecksum::new4(src, dst, 6, segment.len())
                .write(&segment)
                .is_valid()
        );

        segment[25] ^= 1;
        assert!(
            !InternetChecksum::new4(src, dst, 6, segment.len())
                .write(&segment)
                .is_valid()
        );
    }

    #[test]
    fn test_internet_checksum_new6_is_valid_known_udp_datagram() {
        let (src, dst, mut segment, cksum) = known_udp_ipv6();
        segment[6..8].copy_from_slice(&cksum.to_be_bytes());
        assert!(
            InternetChecksum::new6(src, dst, 17, segment.len())
                .write(&segment)
                .is_valid()
        );

        assert!(
            !InternetChecksum::new6(Ipv6Addr::LOCALHOST, dst, 17, segment.len())
                .write(&segment)
                .is_valid()
        );
    }

    /// verifies that RFC 1071's numerical example (section 3) written in two
    /// parts, split at any byte and with an empty write between them, gives
    /// the complement of its result.
    #[test]
    fn test_internet_checksum_rfc1071_example_split_at_every_byte() {
        let bytes = [0x00, 0x01, 0xf2, 0x03, 0xf4, 0xf5, 0xf6, 0xf7];
        for at in 0..=bytes.len() {
            let (head, tail) = bytes.split_at(at);

            let cksum = InternetChecksum::new().write(head).write(&[]).write(tail).finish();

            assert_eq!(!0xddf2, cksum, "split at {at}");
        }
    }

    /// verifies that a run of carry-heavy bytes as long as a full segment,
    /// written in chunks of mostly odd widths, gives the checksum of one
    /// write.
    ///
    /// The all-ones bytes make the sums of the chunks at odd offsets carry
    /// past 16 bits.
    #[test]
    fn test_internet_checksum_odd_chunks_keep_carries() {
        let mut run = [0xffu8; 1421];
        run[0] = 0;
        let whole = InternetChecksum::new().write(&run).finish();
        for width in [1, 3, 7, 31, 127, 129, 535, 1420] {
            let mut chunked = InternetChecksum::new();

            for chunk in run.chunks(width) {
                chunked.write(chunk);
            }

            assert_eq!(whole, chunked.finish(), "chunk width {width}");
        }
    }

    proptest! {
        #![proptest_config(testing::config())]

        #[test]
        fn test_sum_matches_c_up_to_byte_swap(data in vec(any::<u8>(), 0..=300)) {
            prop_assert_eq!(c_csum(&data).swap_bytes(), sum(&data));
        }

        #[test]
        fn test_sum_slices_equals_sum_of_concatenation(
            data in vec(any::<u8>(), 0..=300),
            cuts in vec(any::<Index>(), 0..=8),
        ) {
            prop_assert_eq!(sum(&data), sum_slices(split(&data, &cuts)));
        }

        /// verifies that a segment over either family, written in slices cut
        /// anywhere, verifies as one write of it does.
        #[test]
        fn test_internet_checksum_split_writes_verify_as_one_write(
            family in testing::family(),
            addrs in any::<([u8; 16], [u8; 16])>(),
            protocol in any::<u8>(),
            data in vec(any::<u8>(), 8..=300),
            checksummed in any::<bool>(),
            cuts in vec(any::<Index>(), 0..=8),
        ) {
            let ((src, dst), mut data) = (addrs, data);
            let start = family.checksum(src, dst, protocol, data.len());
            if checksummed {
                // UDP's checksum field; any word of the segment would do.
                data[6..8].fill(0);
                let cksum = start.clone().write(&data).finish();
                data[6..8].copy_from_slice(&cksum.to_be_bytes());
            }
            let mut one_write = start.clone();
            one_write.write(&data);
            let valid = one_write.is_valid();
            let mut split_writes = start;

            for part in split(&data, &cuts) {
                split_writes.write(part);
            }

            prop_assert!(valid || !checksummed);
            prop_assert_eq!(valid, split_writes.is_valid());
            prop_assert_eq!(one_write.finish(), split_writes.finish());
        }

        #[test]
        fn test_partial_sum_folds_like_16_bit_words(data in vec(any::<u8>(), 0..=300)) {
            let words: u64 = data
                .chunks(2)
                .map(|pair| u64::from(u16::from_ne_bytes([pair[0], *pair.get(1).unwrap_or(&0)])))
                .sum();
            prop_assert_eq!(fold(words), fold(partial_sum(&data)));
        }

        #[test]
        fn test_plus_minus_match_c(a in any::<u16>(), b in any::<u16>()) {
            prop_assert_eq!(c_plus(a, b), plus(a, b));
            prop_assert_eq!(c_minus(a, b), minus(a, b));
        }

        #[test]
        fn test_update_matches_c_dscp_form(cksum in any::<u16>(), old in any::<u16>(), new in any::<u16>()) {
            prop_assert_eq!(!c_plus(c_minus(!cksum, old), new), update(cksum, old, new));
        }

        #[test]
        fn test_update_no_zero_matches_c_mss_form(cksum in any::<u16>(), old in any::<u16>(), new in any::<u16>()) {
            let inner = c_plus(c_minus(!cksum, old), new);
            let expected = if inner == 0xffff { inner } else { !inner };
            prop_assert_eq!(expected, update_no_zero(cksum, old, new));
            prop_assert_ne!(0, update_no_zero(cksum, old, new));
        }

        #[test]
        fn test_update_equals_full_recompute_modulo_zero_sign(
            data in vec(any::<u8>(), 12..=64),
            new in any::<u16>(),
        ) {
            let mut data = data;
            data[10..12].fill(0);
            let full = !sum(&data);
            let old = u16::from_be_bytes([data[8], data[9]]);
            let updated = update(full, old, new);
            data[8..10].copy_from_slice(&new.to_be_bytes());
            prop_assert!(testing::same_checksum(updated, !sum(&data)));
        }

        #[test]
        fn test_update_bytes_of_an_address_equals_full_recompute_modulo_zero_sign(
            family in testing::family(),
            addrs in any::<([u8; 16], [u8; 16])>(),
            new in any::<[u8; 16]>(),
            protocol in any::<u8>(),
            segment in vec(any::<u8>(), 0..=300),
        ) {
            let (src, dst) = addrs;
            let len = match family {
                Family::V4 => 4,
                Family::V6 => 16,
            };
            let full = family.checksum(src, dst, protocol, segment.len()).write(&segment).finish();
            let updated = update_bytes(full, &src[..len], &new[..len]);
            let recomputed = family.checksum(new, dst, protocol, segment.len()).write(&segment).finish();
            prop_assert!(testing::same_checksum(recomputed, updated));
        }

        #[test]
        fn test_update_bytes_equals_sequential_word_updates(
            cksum in any::<u16>(),
            old in vec(any::<u8>(), 16),
            new in vec(any::<u8>(), 16),
            long in any::<bool>(),
        ) {
            let len = if long { 16 } else { 4 };
            let (old, new) = (&old[..len], &new[..len]);
            let mut expected = cksum;
            let mut expected_no_zero = cksum;
            for (o, n) in old.chunks(2).zip(new.chunks(2)) {
                let (o, n) = (u16::from_be_bytes([o[0], o[1]]), u16::from_be_bytes([n[0], n[1]]));
                expected = update(expected, o, n);
                expected_no_zero = update_no_zero(expected_no_zero, o, n);
            }
            prop_assert_eq!(expected, update_bytes(cksum, old, new));
            // Each step of the word-by-word form may pick the other sign of zero.
            prop_assert!(testing::same_checksum(expected_no_zero, update_bytes_no_zero(cksum, old, new)));
            prop_assert_ne!(0, update_bytes_no_zero(cksum, old, new));
        }
    }
}
