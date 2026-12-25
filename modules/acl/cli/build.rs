use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "modules/acl/controlplane/aclfb/v1/metrics.fbs").compile()?;
    ync_build::flatbuffers("../../..", "modules/acl/controlplane/aclfb/v1/acl.fbs").compile()
}
