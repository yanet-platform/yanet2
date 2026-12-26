#[allow(clippy::std_instead_of_core, non_snake_case)]
pub mod pb {
    tonic::include_proto!("controlplane.ynpb.v1");
}

mod function;
