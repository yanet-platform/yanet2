use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../../..", "operators/route/operatorfb/v1/route.fbs")
        .serialize(&[
            "operators.route.operatorfb.v1.Route",
            "operators.route.operatorfb.v1.MPLSRoute",
            "operators.route.operatorfb.v1.CountMPLSRoutesResponse",
        ])
        .compile()
}
