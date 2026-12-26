use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    for schema in ["controlplane/ynfb/v1/gateway.fbs", "controlplane/ynfb/v1/auth.fbs"] {
        ync_build::flatbuffers("../..", schema).runtime("::ync_rpc").compile()?;
    }
    Ok(())
}
