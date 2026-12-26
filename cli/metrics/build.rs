use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../..", "controlplane/ynfb/v1/metrics.fbs")
        .serialize(&["common.metricsfb.v1.Label", "common.metricsfb.v1.Histogram"])
        .compile()
}
