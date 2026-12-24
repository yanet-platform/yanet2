use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../../..", "common/go/xflatbuffers/testdata/messages/messages.fbs")
        .runtime("::ync_rpc")
        .compile()
}
