use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../../..", "operators/route/operatorfb/v1/neighbour.fbs")
        .serialize(&[
            "operators.route.operatorfb.v1.NeighbourEntry",
            "operators.route.operatorfb.v1.NeighbourTableInfo",
        ])
        .compile()
}
