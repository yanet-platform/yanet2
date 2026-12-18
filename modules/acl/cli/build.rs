use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    let protos = [
        "modules/acl/controlplane/aclpb/v1/acl.proto",
        "modules/acl/controlplane/aclpb/v1/transport.proto",
    ];
    ync_build::client("../../..", &protos)
        .with(|builder| {
            builder
                .message_attribute(
                    ".modules.acl.controlplane.aclpb.v1.Rule",
                    "#[derive(serde::Serialize, serde::Deserialize)] #[serde(default)]",
                )
                .field_attribute(
                    ".modules.acl.controlplane.aclpb.v1.Rule.transports",
                    "#[serde(skip_serializing, deserialize_with = \"crate::reject_file_transports\")]",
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
