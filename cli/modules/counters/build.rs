use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "controlplane/ynfb/v1/counters.fbs")
        .serialize(&[
            "controlplane.ynfb.v1.CountersByTagsResponse",
            "controlplane.ynfb.v1.WorkerCountersResponse",
            "controlplane.ynfb.v1.PortCountersResponse",
        ])
        .compile()
}
