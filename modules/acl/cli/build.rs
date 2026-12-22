use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    let protos = [
        "modules/acl/controlplane/aclpb/v1/acl.proto",
        "modules/acl/controlplane/aclpb/v1/transport.proto",
    ];
    ync_build::client("../../..", &protos)
        .with(|builder| {
            let mut builder = builder;
            for name in ["Tcp", "Udp", "Icmp", "IcmpTypes"] {
                builder = builder.message_attribute(
                    format!(".modules.acl.controlplane.aclpb.v1.{name}"),
                    "#[derive(serde::Serialize, serde::Deserialize)] #[serde(default, deny_unknown_fields)]",
                );
            }
            for field in ["Tcp.fin", "Tcp.syn", "Tcp.rst", "Tcp.psh", "Tcp.ack", "Tcp.urg", "Tcp.ece", "Tcp.cwr", "Icmp.types"] {
                builder = builder.field_attribute(
                    format!(".modules.acl.controlplane.aclpb.v1.{field}"),
                    r#"#[serde(skip_serializing_if = "Option::is_none")]"#,
                );
            }
            builder
                .message_attribute(
                    ".modules.acl.controlplane.aclpb.v1.Rule",
                    "#[derive(serde::Serialize, serde::Deserialize)] #[serde(default)]",
                )
                .message_attribute(
                    ".modules.acl.controlplane.aclpb.v1.Action",
                    "#[derive(serde::Serialize, serde::Deserialize)]",
                )
                .message_attribute(
                    ".modules.acl.controlplane.aclpb.v1.ShowConfigResponse",
                    "#[derive(serde::Serialize)]",
                )
                .message_attribute(
                    ".modules.acl.controlplane.aclpb.v1.RuleCounter",
                    "#[derive(serde::Serialize)]",
                )
                .field_attribute(
                    ".modules.acl.controlplane.aclpb.v1.Action.kind",
                    "#[serde(serialize_with = \"crate::serialize_action_kind\", deserialize_with = \"crate::deserialize_action_kind\")]",
                )
                .field_attribute(
                    ".modules.acl.controlplane.aclpb.v1.Rule.kind",
                    "#[serde(serialize_with = \"crate::serialize_rule_kind\", deserialize_with = \"crate::deserialize_rule_kind\")]",
                )
        })
        .compile()
}
