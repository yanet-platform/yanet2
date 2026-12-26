use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::client(
        "../../..",
        &[
            "controlplane/ynpb/v1/device.proto",
            "controlplane/ynpb/v1/function.proto",
            "controlplane/ynpb/v1/pipeline.proto",
            "controlplane/ynpb/v1/inspect.proto",
            "controlplane/ynpb/v1/memory.proto",
            "controlplane/ynpb/v1/counters.proto",
        ],
    )
    .runtime("::ync_rpc")
    .serialize()
    .compile()
}
