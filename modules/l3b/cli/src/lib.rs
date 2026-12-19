mod document;
pub mod v2;

#[cfg(test)]
mod v2_test;

#[cfg(test)]
use {http_body as _, serde_json as _, tempfile as _, tokio as _};

#[allow(clippy::std_instead_of_core, non_snake_case)]
pub mod l3bpb_v2 {
    tonic::include_proto!("modules.l3b.controlplane.l3bpb.v2");
}

// YAML null and the quoted name "null" have distinct meanings.
fn deserialize_required_string<'de, D: serde::Deserializer<'de>>(deserializer: D) -> Result<String, D::Error> {
    document::scalar::<D, Option<String>>(deserializer)?
        .ok_or_else(|| serde::de::Error::custom("a required string must not be null; quote it for that name"))
}
