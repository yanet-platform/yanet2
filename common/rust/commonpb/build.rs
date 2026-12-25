use core::error::Error;

/// Messages that gain the ordinary `Serialize`/`Deserialize` derive.
///
/// The address messages, `MACAddress`, and the network messages
/// (`IPPrefix`, `IPv4Prefix`, `IPv6Prefix`, `IPv4Network`,
/// `IPv6Network`) are deliberately absent:
/// `src/lib.rs` hand-writes their `Serialize`/`Deserialize` impls to go
/// straight to and from a plain string, and prost-build's attribute paths are
/// additive, not
/// subtractive -- a blanket `message_attribute(".", ...)` cannot exclude
/// a single message, so every other message is listed here individually
/// instead.
const SERDE_MESSAGES: &[&str] = &[
    ".common.commonpb.v1.ModuleId",
    ".common.commonpb.v1.FunctionId",
    ".common.commonpb.v1.PipelineId",
    ".common.commonpb.v1.Device",
    ".common.commonpb.v1.DevicePipeline",
    ".common.commonpb.v1.IPRange",
];

fn main() -> Result<(), Box<dyn Error>> {
    println!("cargo:rerun-if-changed=../../../common/commonpb/v1/target.proto");
    println!("cargo:rerun-if-changed=../../../common/commonpb/v1/macaddr.proto");
    println!("cargo:rerun-if-changed=../../../common/commonpb/v1/ipaddr.proto");
    println!("cargo:rerun-if-changed=../../../common/commonpb/v1/ipv4addr.proto");
    println!("cargo:rerun-if-changed=../../../common/commonpb/v1/ipv6addr.proto");
    println!("cargo:rerun-if-changed=../../../common/commonpb/v1/iprange.proto");
    println!("cargo:rerun-if-changed=../../../common/commonpb/v1/ipnetwork.proto");
    println!("cargo:rerun-if-changed=../../../common/commonpb/v1/ipprefix.proto");
    println!("cargo:rerun-if-changed=../../../common/commonpb/v1/ipv4prefix.proto");
    println!("cargo:rerun-if-changed=../../../common/commonpb/v1/ipv4network.proto");
    println!("cargo:rerun-if-changed=../../../common/commonpb/v1/ipv6network.proto");
    println!("cargo:rerun-if-changed=../../../common/commonpb/v1/ipv6prefix.proto");

    let mut config = tonic_prost_build::configure()
        .build_server(false)
        // Preserve the protobuf names of oneof variants in JSON.
        .enum_attribute(
            ".",
            "#[derive(serde::Serialize, serde::Deserialize)]#[serde(rename_all = \"snake_case\")]",
        );
    for message in SERDE_MESSAGES {
        config = config.message_attribute(message, "#[derive(serde::Serialize, serde::Deserialize)]");
    }
    config.compile_protos(
        &[
            "common/commonpb/v1/target.proto",
            "common/commonpb/v1/macaddr.proto",
            "common/commonpb/v1/ipaddr.proto",
            "common/commonpb/v1/ipv4addr.proto",
            "common/commonpb/v1/ipv6addr.proto",
            "common/commonpb/v1/iprange.proto",
            "common/commonpb/v1/ipnetwork.proto",
            "common/commonpb/v1/ipprefix.proto",
            "common/commonpb/v1/ipv4prefix.proto",
            "common/commonpb/v1/ipv4network.proto",
            "common/commonpb/v1/ipv6network.proto",
            "common/commonpb/v1/ipv6prefix.proto",
        ],
        &["../../.."],
    )?;
    Ok(())
}
