use clap::{Args, ValueEnum};
use flatbuffers::FlatBufferBuilder;
use tokio::{
    signal::{self, unix, unix::SignalKind},
    task::JoinSet,
};
use tokio_util::sync::CancellationToken;
use ync::{
    errors::{Error, ErrorKind},
    rpc::FlatRequest,
};

use crate::{
    RingService, fb,
    writer::{RecordWriter, forward_stream, write_records},
};

/// Packet-dump encoding for the captured stream.
#[derive(Debug, Clone, Copy, ValueEnum)]
pub enum DumpOutputFormat {
    /// Simple one-line human-readable output of the packet metadata and
    /// content.
    Text,
    /// Pretty multi-line human-readable output of the packet metadata and
    /// content.
    Pretty,
    /// PCAP Capture File Format.
    Pcap,
    /// PCAP Next Generation (pcapng) Capture File Format.
    PcapNg,
}

/// The output of a capture read.
#[derive(Args, Debug, Clone)]
pub struct CaptureArgs {
    /// Packet-dump encoding for the captured stream.
    ///
    /// Distinct from the global `--format`, which controls how CLI messages
    /// (errors, success, structured data) are rendered.
    ///
    /// Timestamp origin differs by encoding. `text` and `pretty` render an
    /// offset from the first record received, so that record itself reads
    /// zero, and the offset is displayed in a clock-shaped form despite
    /// being relative. `pcap` and `pcap-ng` carry the absolute dataplane
    /// clock value instead.
    ///
    /// Timestamps resolve to a worker's polling round rather than to an
    /// individual packet, so every record captured in one round shares a
    /// single value. Repeated identical timestamps, including several
    /// leading zeros in the relative forms, are expected.
    #[arg(long, short_alias = 'f', value_enum, default_value_t = DumpOutputFormat::Text)]
    pub dump_format: DumpOutputFormat,

    /// Dump output destination.
    #[arg(long, short = 'o')]
    pub output: Option<String>,

    /// The number of packets to capture before exiting.
    #[arg(long)]
    pub num: Option<u64>,
}

/// Reads the records a ring receives from the moment the read starts.
///
/// The records go to the capture's output, a capture file or text. A closed
/// output pipe, an interrupt and the requested number of records end the
/// read; a record the output cannot take fails it. An unknown ring reports
/// not found.
pub async fn read(service: &mut RingService, name: &str, capture: CaptureArgs) -> Result<(), Error> {
    let cancellation_token = CancellationToken::new();

    let mut reader_set = JoinSet::new();
    // Keep at most one complete batch queued behind a slow capture writer.
    let (tx, rx) = tokio::sync::mpsc::channel(1);

    let mut builder = FlatBufferBuilder::new();
    let label = builder.create_string(name);
    let root = fb::ReadRecordsRequest::create(&mut builder, &fb::ReadRecordsRequestArgs { name: Some(label) });
    let request = FlatRequest::finish(builder, root);
    log::trace!("reading ring {name}");
    // A rejected request (including an unknown ring) fails this call before
    // any record is sent: the server returns a trailers-only response, which
    // tonic surfaces as `Err` from this same `await`, just like a unary
    // call.
    let stream = service
        .client()
        .read_records(request)
        .await
        .map_err(service.not_found("read", &format!("ring '{name}'")))?
        .into_inner();
    log::debug!("read acquired the record stream of {name}");

    // Register before the first byte is written, so that a closed output
    // reaches the writer instead of the default SIGPIPE disposition.
    let mut sig_pipe = unix::signal(SignalKind::pipe()).expect("failed to register SIGPIPE handler");

    // Opened once the read is granted, so that a rejected request leaves an
    // existing file alone.
    let output = capture.output.as_deref().unwrap_or("-");
    let dump_writer = RecordWriter::new(capture.dump_format, output)
        .map_err(|err| service.invalid("read", format!("cannot write to '{output}': {err}")))?;

    reader_set.spawn(forward_stream(stream, tx, cancellation_token.clone()));

    // Spawned apart from the readers: only a task spawned on its own hands
    // out a join handle that can be awaited in place.
    let mut write_jh =
        tokio::task::spawn_blocking(move || write_records(dump_writer, rx, capture.num, std::io::stderr()));

    let mut finished = None;
    tokio::select! {
        _ = sig_pipe.recv() => {
            log::debug!("the output pipe is closed, stopping the capture");
            cancellation_token.cancel();
        }
        _ = signal::ctrl_c() => {
            log::debug!("interrupted, stopping the capture");
            cancellation_token.cancel();
        }
        res = &mut write_jh => {
            log::debug!("the writer finished, stopping the capture");
            cancellation_token.cancel();
            finished = Some(res);
        }
    }

    // A capture stopped by a signal leaves the writer running, so wait for
    // it to drain the channel and flush before reporting anything.
    let written = match finished {
        Some(res) => res,
        None => (&mut write_jh).await,
    };

    let mut result = match written {
        Ok(Ok(())) => Ok(()),
        Ok(Err(err)) => Err(write_failed(service, err.to_string())),
        Err(err) => Err(write_failed(service, format!("the writer task failed: {err}"))),
    };

    while let Some(res) = reader_set.join_next().await {
        let failure = match res {
            Ok(Ok(())) => continue,
            Ok(Err(status)) => (service.status("read"))(status),
            Err(err) => write_failed(service, format!("the reader task failed: {err}")),
        };

        if result.is_ok() {
            result = Err(failure);
        } else {
            log::debug!("the capture also failed to read the stream: {}", failure.message());
        }
    }

    result
}

/// Reports a failure of the local capture pipeline, which has no gRPC
/// status of its own.
fn write_failed(service: &RingService, message: String) -> Error {
    Error::new(ErrorKind::Rpc, "read", service.endpoint(), message)
}
