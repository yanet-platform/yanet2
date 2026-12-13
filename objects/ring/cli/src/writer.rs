use core::{error::Error, time::Duration};
use std::{
    fs,
    io::{self, Write},
    time::Instant,
};

use pcap_file::{
    DataLink, Endianness,
    pcap::{PcapHeader, PcapPacket, PcapTsResolution, PcapWriter},
    pcapng::{
        PcapNgWriter,
        blocks::{
            Block,
            enhanced_packet::EnhancedPacketBlock,
            interface_description::{InterfaceDescriptionBlock, InterfaceDescriptionOption, InterfaceTsResolution},
            interface_statistics::{InterfaceStatisticsBlock, InterfaceStatisticsOption},
            opt_common::CommonOption,
        },
    },
};
use tokio::sync::mpsc;
use tokio_util::sync::CancellationToken;
use tonic::Status;
use ync::{errors::root_cause, rpc::Streaming};

use crate::{printer, read::DumpOutputFormat, ringpb};

enum CaptureOutput {
    Stdout(io::Stdout),
    File(fs::File),
}

impl CaptureOutput {
    fn new(dst: &str) -> io::Result<CaptureOutput> {
        match dst {
            "-" | "/dev/stdout" => Ok(CaptureOutput::Stdout(io::stdout())),
            _ => Ok(CaptureOutput::File(fs::File::create(dst)?)),
        }
    }
}

impl io::Write for CaptureOutput {
    fn write(&mut self, buf: &[u8]) -> io::Result<usize> {
        match self {
            CaptureOutput::Stdout(stdout) => stdout.write(buf),
            CaptureOutput::File(file) => file.write(buf),
        }
    }

    fn flush(&mut self) -> io::Result<()> {
        match self {
            CaptureOutput::Stdout(stdout) => stdout.flush(),
            CaptureOutput::File(file) => file.flush(),
        }
    }
}

pub struct Text {
    inner: CaptureOutput,
    pretty: bool,
    base_ts: Option<u64>,
}

pub struct Pcap {
    inner: PcapWriter<CaptureOutput>,
}

pub struct PcapNg {
    inner: PcapNgWriter<CaptureOutput>,
    interface_id: u32,
    latest_packet_timestamp: Option<Duration>,
}

pub enum RecordWriter {
    Text(Text),
    Pcap(Pcap),
    PcapNg(PcapNg),
}

/// Header snaplen advertised to PCAP and PCAPNG readers, independent of the
/// configured capture snaplen.
///
/// The producer bounds the captured length of every record to 16 bits, so a
/// record never exceeds it. The PCAP writer refuses an oversized record
/// instead of truncating it; the PCAPNG writer relies on the producer's
/// bound alone.
const HEADER_SNAPLEN: u32 = u16::MAX as u32;

impl RecordWriter {
    pub fn new(fmt: DumpOutputFormat, dst: &str) -> Result<Self, Box<dyn Error>> {
        let output = CaptureOutput::new(dst)?;

        let writer = match fmt {
            DumpOutputFormat::Text => RecordWriter::Text(Text {
                inner: output,
                pretty: false,
                base_ts: None,
            }),
            DumpOutputFormat::Pretty => RecordWriter::Text(Text {
                inner: output,
                pretty: true,
                base_ts: None,
            }),
            DumpOutputFormat::Pcap => {
                let header = PcapHeader {
                    snaplen: HEADER_SNAPLEN,
                    ts_resolution: PcapTsResolution::NanoSecond,
                    endianness: Endianness::Little,
                    ..Default::default()
                };
                let pcap_writer = PcapWriter::with_header(output, header)?;
                RecordWriter::Pcap(Pcap { inner: pcap_writer })
            }
            DumpOutputFormat::PcapNg => {
                let mut pcapng_writer = PcapNgWriter::with_endianness(output, Endianness::Little)?;

                // Create and write an Interface Description Block
                let interface_block = InterfaceDescriptionBlock {
                    linktype: DataLink::ETHERNET,
                    snaplen: HEADER_SNAPLEN,
                    options: vec![InterfaceDescriptionOption::IfTsResol(InterfaceTsResolution::NANO)],
                };

                // Write the interface description block
                pcapng_writer.write_block(&Block::InterfaceDescription(interface_block))?;

                // Interface ID is 0 for the first (and only) interface
                let interface_id = 0u32;

                RecordWriter::PcapNg(PcapNg {
                    inner: pcapng_writer,
                    interface_id,
                    latest_packet_timestamp: None,
                })
            }
        };
        Ok(writer)
    }

    fn write(&mut self, rec: ringpb::Record) -> Result<usize, Box<dyn Error>> {
        match self {
            RecordWriter::Text(writer) => RecordWriter::write_text(writer, rec),
            RecordWriter::Pcap(writer) => RecordWriter::write_pcap(writer, rec),
            RecordWriter::PcapNg(writer) => RecordWriter::write_pcapng(writer, rec),
        }
    }

    fn flush(&mut self) -> Result<(), Box<dyn Error>> {
        match self {
            RecordWriter::Text(writer) => Ok(writer.inner.flush()?),
            RecordWriter::Pcap(writer) => Ok(writer.inner.flush()?),
            RecordWriter::PcapNg(writer) => Ok(writer.inner.get_mut().flush()?),
        }
    }

    /// Records the capture's total of lost records where the format has a
    /// place for it: a pcapng interface statistics block.
    fn write_lost(&mut self, lost: u64) -> Result<(), Box<dyn Error>> {
        let writer = match self {
            RecordWriter::PcapNg(writer) if lost > 0 => writer,
            _ => return Ok(()),
        };
        let Some(timestamp) = writer.latest_packet_timestamp else {
            return Ok(());
        };

        // Like dumpcap, which stores its capture-buffer drops as isb_ifdrop,
        // and names the counters' source in the block comment.
        let stats = InterfaceStatisticsBlock {
            interface_id: writer.interface_id,
            timestamp,
            options: vec![
                InterfaceStatisticsOption::Common(CommonOption::Comment(
                    "Records lost in the pdump capture ring".into(),
                )),
                InterfaceStatisticsOption::IsbIfDrop(lost),
            ],
        };
        writer.inner.write_block(&Block::InterfaceStatistics(stats))?;
        Ok(())
    }

    fn write_text(writer: &mut Text, rec: ringpb::Record) -> Result<usize, Box<dyn Error>> {
        let mut meta = rec
            .meta
            .ok_or_else(|| -> Box<dyn Error> { "pdump record missing metadata".into() })?;

        let ts = match &writer.base_ts {
            None => {
                // Store the timestamp of the first packet in the writer to
                // establish a baseline.
                writer.base_ts = Some(meta.timestamp);
                0
            }
            // Align timestamps relative to the first packet. Records arrive in
            // per-worker arrival order rather than timestamp order, so a record
            // can predate the baseline -- clamp instead of wrapping.
            Some(v) => meta.timestamp.saturating_sub(*v),
        };
        meta.timestamp = ts;

        if writer.pretty {
            printer::pretty_print_metadata(&mut writer.inner, &meta)?;
            printer::pretty_print_ethernet_frame(&mut writer.inner, &rec.data, meta.packet_len)?;
        } else {
            printer::pretty_print_metadata_concise(&mut writer.inner, &meta)?;
            printer::pretty_print_ethernet_frame_concise(&mut writer.inner, &rec.data, meta.packet_len)?;
        }
        Ok(0)
    }

    fn write_pcap(writer: &mut Pcap, rec: ringpb::Record) -> Result<usize, Box<dyn Error>> {
        let meta = rec
            .meta
            .ok_or_else(|| -> Box<dyn Error> { "pdump record missing metadata".into() })?;
        let ts = Duration::from_nanos(meta.timestamp);
        let packet = PcapPacket::new(ts, meta.packet_len, rec.data)?;
        Ok(writer.inner.write_packet(&packet)?)
    }

    fn write_pcapng(writer: &mut PcapNg, rec: ringpb::Record) -> Result<usize, Box<dyn Error>> {
        let meta = rec
            .meta
            .ok_or_else(|| -> Box<dyn Error> { "pdump record missing metadata".into() })?;
        let ts = Duration::from_nanos(meta.timestamp);

        let packet_block = EnhancedPacketBlock {
            interface_id: writer.interface_id,
            timestamp: ts,
            original_len: meta.packet_len,
            data: rec.data.into(),
            options: vec![],
        };

        let written = writer.inner.write_block(&Block::EnhancedPacket(packet_block))?;
        writer.latest_packet_timestamp = writer.latest_packet_timestamp.max(Some(ts));
        Ok(written)
    }
}

/// Minimum interval between running loss reports on stderr.
const LOSS_REPORT_INTERVAL: Duration = Duration::from_secs(1);

/// Failure of the capture's writing side, carried out of the blocking task.
pub type WriteError = Box<dyn Error + Send + Sync>;

/// Writes captured records and flushes the output when the capture ends.
/// A closed output pipe ends the capture successfully.
///
/// Loss totals go to the diagnostic sink during capture and at its end.
/// In the CLI, a closed stderr pipe can end the capture via SIGPIPE.
pub fn write_records<W>(
    mut writer: RecordWriter,
    mut rx: mpsc::Receiver<ringpb::Record>,
    packet_limit: Option<u64>,
    mut losses: W,
) -> Result<(), WriteError>
where
    W: Write,
{
    let mut count = 0;
    let mut lost = 0_u64;
    let mut reported_at: Option<Instant> = None;
    let captured = loop {
        if let Some(limit) = packet_limit
            && count >= limit
        {
            log::debug!("stopping writer because the packet capture limit has been reached: {limit}");

            break Ok(());
        }

        let Some(rec) = rx.blocking_recv() else {
            break Ok(());
        };

        if rec.lost_before > 0 {
            lost = lost.saturating_add(rec.lost_before);
            if reported_at.is_none_or(|at| at.elapsed() >= LOSS_REPORT_INTERVAL) {
                let _ = writeln!(losses, "lost {lost} records so far");
                reported_at = Some(Instant::now());
            }
        }

        if let Err(err) = writer.write(rec) {
            break Err(("failed to write record", err));
        };

        count += 1;
    };

    let finalized = captured.and_then(|()| {
        writer
            .write_lost(lost)
            .map_err(|err| ("failed to write capture statistics", err))
    });
    let result = finalized.and(writer.flush().map_err(|err| ("failed to flush the output", err)));

    if lost > 0 {
        let _ = writeln!(losses, "lost {lost} records in this capture");
    }

    match result {
        Ok(()) => Ok(()),
        Err((_, err)) if is_broken_pipe(err.as_ref()) => Ok(()),
        Err((action, err)) => Err(WriteError::from(format!("{action}: {}", root_cause(err.as_ref())))),
    }
}

/// Reports whether the output went away, which ends a capture piped into a
/// consumer that stopped reading.
///
/// The pcap writers render every failure as one fixed text, so the cause
/// chain decides.
fn is_broken_pipe(err: &(dyn Error + 'static)) -> bool {
    root_cause(err)
        .downcast_ref::<io::Error>()
        .is_some_and(|err| err.kind() == io::ErrorKind::BrokenPipe)
}

/// Forwards records to the writer until the stream ends or the capture is
/// cancelled. A closed channel is a finished writer, not a failure.
pub async fn forward_stream(
    mut stream: Streaming<ringpb::Record>,
    tx: mpsc::Sender<ringpb::Record>,
    done: CancellationToken,
) -> Result<(), Status> {
    loop {
        tokio::select! {
            biased;
            _ = done.cancelled() => {
                return Ok(());
            }
            message = stream.message() => {
                match message {
                    Err(status) => return Err(status),
                    Ok(None) => return Ok(()),
                    Ok(Some(rec)) => {
                        if let Err(err) = tx.send(rec).await {
                            log::debug!("capture writer is gone, stopping the reader: {err}");
                            return Ok(());
                        };
                    }
                }
            }
        }
    }
}

#[cfg(test)]
mod test {
    use std::thread;

    use pcap_file::{pcap::PcapReader, pcapng::PcapNgReader};
    use tempfile::NamedTempFile;

    use super::*;

    /// Writes a 60-byte and a 1500-byte record in the given format to a fresh
    /// temporary file and returns the file with the payloads written.
    ///
    /// The file is removed when the returned handle is dropped.
    fn write_two_records(fmt: DumpOutputFormat) -> (NamedTempFile, Vec<Vec<u8>>) {
        let file = NamedTempFile::new().expect("must create a temp file");
        let path = file.path().to_str().expect("temp path must be valid UTF-8");
        let mut writer = RecordWriter::new(fmt, path).expect("must open");

        let mut payloads = Vec::new();
        for len in [60, 1500] {
            let record = ringpb::Record {
                meta: Some(ringpb::RecordMeta {
                    packet_len: len as u32,
                    ..Default::default()
                }),
                data: vec![0xAB; len],
                lost_before: 0,
            };
            payloads.push(record.data.clone());
            writer.write(record).expect("must write the record");
        }
        writer.flush().expect("must flush");
        (file, payloads)
    }

    #[test]
    fn test_pcap_has_fixed_header_snaplen_and_keeps_records_intact() {
        let (file, payloads) = write_two_records(DumpOutputFormat::Pcap);

        let mut reader = PcapReader::new(file.reopen().expect("must reopen")).expect("must parse the pcap header");
        assert_eq!(reader.header().snaplen, HEADER_SNAPLEN);

        let mut packets = Vec::new();
        while let Some(packet) = reader.next_packet() {
            packets.push(packet.expect("must parse the record").data().to_vec());
        }
        assert_eq!(packets, payloads);
    }

    #[test]
    fn test_pcapng_has_fixed_header_snaplen_and_keeps_records_intact() {
        let (file, payloads) = write_two_records(DumpOutputFormat::PcapNg);

        let mut reader = PcapNgReader::new(file.reopen().expect("must reopen")).expect("must parse the pcapng header");
        let mut packets = Vec::new();
        while let Some(block) = reader.next_block() {
            if let (Block::EnhancedPacket(packet), _) = block.expect("must parse block") {
                packets.push(packet.data.into_owned());
            }
        }
        assert_eq!(reader.interfaces()[0].snaplen, HEADER_SNAPLEN);
        assert_eq!(packets, payloads);
    }

    /// Returns an empty record with valid metadata that carries only the
    /// given loss count.
    fn lossy_record(lost_before: u64) -> ringpb::Record {
        ringpb::Record {
            meta: Some(ringpb::RecordMeta::default()),
            data: Vec::new(),
            lost_before,
        }
    }

    /// Writes (timestamp in nanoseconds, loss count) pairs to a fresh capture
    /// and reads back its interface statistics blocks.
    fn pcapng_statistics(records: &[(u64, u64)]) -> Vec<InterfaceStatisticsBlock<'static>> {
        let file = NamedTempFile::new().expect("must create a temp file");
        let path = file.path().to_str().expect("temp path must be valid UTF-8");
        let writer = RecordWriter::new(DumpOutputFormat::PcapNg, path).expect("must open");
        let (tx, rx) = mpsc::channel(records.len());
        for &(timestamp, lost_before) in records {
            let record = ringpb::Record {
                meta: Some(ringpb::RecordMeta { timestamp, ..Default::default() }),
                lost_before,
                ..Default::default()
            };
            tx.try_send(record).expect("must accept the record");
        }
        drop(tx);
        write_records(writer, rx, None, io::sink()).expect("must write the records");

        let mut reader = PcapNgReader::new(file.reopen().expect("must reopen")).expect("must parse the pcapng header");
        let mut blocks = Vec::new();
        while let Some(block) = reader.next_block() {
            if let (Block::InterfaceStatistics(stats), _) = block.expect("must parse block") {
                blocks.push(stats.into_owned());
            }
        }
        blocks
    }

    #[test]
    fn test_pcapng_records_total_lost_in_one_statistics_block() {
        let [stats] = pcapng_statistics(&[(0, 3), (0, 0), (0, 5)])
            .try_into()
            .expect("one statistics block");
        let comment = CommonOption::Comment("Records lost in the pdump capture ring".into());
        assert!(stats.options.contains(&InterfaceStatisticsOption::Common(comment)));
        assert!(stats.options.contains(&InterfaceStatisticsOption::IsbIfDrop(8)));
        assert_eq!(2, stats.options.len());
    }

    #[test]
    fn test_pcapng_loss_total_saturates() {
        let [stats] = pcapng_statistics(&[(10, u64::MAX), (20, 1)])
            .try_into()
            .expect("one statistics block");
        assert!(stats.options.contains(&InterfaceStatisticsOption::IsbIfDrop(u64::MAX)));
    }

    #[test]
    fn test_pcapng_statistics_use_latest_capture_timestamp_for_out_of_order_records() {
        let [stats] = pcapng_statistics(&[(10, 0), (35, 0), (20, 4)])
            .try_into()
            .expect("one statistics block");
        assert_eq!(Duration::from_nanos(35), stats.timestamp);
    }

    #[test]
    fn test_pcapng_without_losses_has_no_statistics_block() {
        assert!(pcapng_statistics(&[(10, 0), (20, 0)]).is_empty());
    }

    #[test]
    fn test_pcapng_failed_record_ends_capture_without_appending_statistics() {
        let file = NamedTempFile::new().expect("must create a temp file");
        let path = file.path().to_str().expect("temp path must be valid UTF-8");
        let writer = RecordWriter::new(DumpOutputFormat::PcapNg, path).expect("must open");
        let (tx, rx) = mpsc::channel(2);
        tx.try_send(lossy_record(3)).expect("must accept the record");
        tx.try_send(ringpb::Record::default()).expect("must accept the record");
        drop(tx);
        write_records(writer, rx, None, io::sink()).expect_err("missing metadata must end the capture");

        let mut reader = PcapNgReader::new(file.reopen().expect("must reopen")).expect("must parse the header");
        let mut packets = 0;
        while let Some(block) = reader.next_block() {
            match block.expect("must parse block").0 {
                Block::EnhancedPacket(_) => packets += 1,
                Block::InterfaceStatistics(_) => panic!("incomplete capture has a statistics block"),
                _ => {}
            }
        }
        assert_eq!(1, packets);
    }

    #[test]
    fn test_write_records_reports_running_total_once_per_interval_and_final_total() {
        let writer = RecordWriter::new(DumpOutputFormat::Pcap, "/dev/null").expect("must open");
        let (tx, rx) = mpsc::channel(3);
        for lost_before in [3, 0, 5] {
            tx.try_send(lossy_record(lost_before)).expect("must accept the record");
        }
        drop(tx);
        let mut losses = Vec::new();

        write_records(writer, rx, None, &mut losses).expect("must write the records");

        assert_eq!(
            concat!("lost 3 records so far\n", "lost 8 records in this capture\n",),
            String::from_utf8(losses).expect("losses must be UTF-8")
        );
    }

    #[test]
    fn test_write_records_reports_running_total_again_after_the_interval() {
        let writer = RecordWriter::new(DumpOutputFormat::Pcap, "/dev/null").expect("must open");
        let (tx, rx) = mpsc::channel(1);
        let mut losses = Vec::new();

        thread::scope(|scope| {
            let capture = scope.spawn(|| write_records(writer, rx, None, &mut losses));
            tx.blocking_send(lossy_record(1)).expect("the writer must run");
            // Taking the second record frees the slot for the third only after
            // the first loss report and its timestamp are complete.
            tx.blocking_send(lossy_record(0)).expect("the writer must run");
            tx.blocking_send(lossy_record(0)).expect("the writer must run");
            thread::sleep(LOSS_REPORT_INTERVAL);
            tx.blocking_send(lossy_record(2)).expect("the writer must run");
            drop(tx);
            capture
                .join()
                .expect("the writer must not panic")
                .expect("must write the records");
        });

        assert_eq!(
            concat!(
                "lost 1 records so far\n",
                "lost 3 records so far\n",
                "lost 3 records in this capture\n",
            ),
            String::from_utf8(losses).expect("losses must be UTF-8")
        );
    }

    #[test]
    fn test_write_records_without_losses_reports_nothing() {
        let writer = RecordWriter::new(DumpOutputFormat::Pcap, "/dev/null").expect("must open");
        let (tx, rx) = mpsc::channel(1);
        tx.try_send(lossy_record(0)).expect("must accept the record");
        drop(tx);
        let mut losses = Vec::new();

        write_records(writer, rx, None, &mut losses).expect("must write the record");

        assert!(losses.is_empty());
    }

    #[test]
    fn test_write_records_reports_an_output_that_cannot_take_records() {
        let writer = RecordWriter::new(DumpOutputFormat::Text, "/dev/full").expect("must open");
        let (tx, rx) = mpsc::channel(1);
        tx.try_send(ringpb::Record {
            meta: Some(ringpb::RecordMeta::default()),
            data: Vec::new(),
            lost_before: 0,
        })
        .expect("must accept the record");
        drop(tx);

        let err = write_records(writer, rx, None, io::sink()).expect_err("a full output must fail the capture");

        assert!(err.to_string().starts_with("failed to write record: "), "{err}");
    }

    #[test]
    fn test_broken_pipe_is_recognised_through_a_wrapper() {
        let piped = pcap_file::pcap::PcapWriteError::Io(io::Error::from(io::ErrorKind::BrokenPipe));
        let full = pcap_file::pcap::PcapWriteError::Io(io::Error::from(io::ErrorKind::StorageFull));

        assert!(is_broken_pipe(&piped));
        assert!(!is_broken_pipe(&full));
    }

    /// Verifies that a record the writer cannot encode ends the capture with
    /// an error instead of a log line.
    #[test]
    fn test_write_records_reports_a_failed_record() {
        let writer = RecordWriter::new(DumpOutputFormat::Pcap, "/dev/null").expect("must open");
        let (tx, rx) = mpsc::channel(1);
        tx.try_send(ringpb::Record {
            meta: None,
            data: Vec::new(),
            lost_before: 0,
        })
        .expect("must accept the record");
        drop(tx);

        let err =
            write_records(writer, rx, None, io::sink()).expect_err("a record without metadata must fail the capture");

        assert_eq!("failed to write record: pdump record missing metadata", err.to_string());
    }
}
