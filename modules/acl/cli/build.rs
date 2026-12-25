use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::client("../../..", &["modules/acl/controlplane/aclpb/v1/acl.proto"]).compile()?;
    ync_build::flatbuffers("../../..", "modules/acl/controlplane/aclfb/v1/acl.fbs").compile()
}
