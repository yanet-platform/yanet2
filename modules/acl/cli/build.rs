use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "modules/acl/controlplane/aclfb/v1/metrics.fbs")
        .extern_path("common.metricsfb.v1", "::metrics_client::fb")
        .compile()?;
    ync_build::flatbuffers("../../..", "modules/acl/controlplane/aclfb/v1/acl.fbs")
        .serialize(&["modules.acl.controlplane.aclfb.v1.RuleCounter"])
        .compile()
}
