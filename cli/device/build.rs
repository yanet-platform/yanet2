use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../..", "controlplane/ynfb/v1/device.fbs")
        .serialize(&["controlplane.ynfb.v1.ListDevicesResponse"])
        .compile()
}
