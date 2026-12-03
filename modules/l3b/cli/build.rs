use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    // The v2 messages carry ACL rules by their full proto name. That package is
    // generated into its own module and the reference is rewritten to it, so
    // the v2 code does not depend on how deep the two packages nest.
    //
    // The v1 messages derive `Serialize`: they are printed as JSON by the
    // existing commands. The v2 messages are rendered by hand, and a oneof
    // enum has no `Serialize` of its own.
    ync_build::client("../../..", &["modules/l3b/controlplane/l3bpb/v2/l3b.proto"])
        .with(|builder| builder.extern_path(".modules.acl.controlplane.aclpb.v1", "crate::aclpb_v1"))
        .compile()?;

    // The ACL rules are a structured part of the Service policy document, so
    // the rule messages derive the same serde mapping the ACL CLI uses. The
    // shared network and range messages already carry hand-written or derived
    // impls, so a rule's YAML is the native grammar of section 14.
    ync_build::client("../../..", &["modules/acl/controlplane/aclpb/v1/acl.proto"])
        .with(|builder| {
            let mut builder = builder
                .message_attribute(
                    ".modules.acl.controlplane.aclpb.v1.Rule",
                    "#[derive(serde::Serialize, serde::Deserialize)] #[serde(default)]",
                )
                .message_attribute(
                    ".modules.acl.controlplane.aclpb.v1.Action",
                    "#[derive(serde::Serialize, serde::Deserialize)] #[serde(default)]",
                )
                .field_attribute(
                    ".modules.acl.controlplane.aclpb.v1.Action.kind",
                    "#[serde(serialize_with = \"crate::serialize_action_kind\", deserialize_with = \"crate::deserialize_action_kind\")]",
                )
                .field_attribute(
                    ".modules.acl.controlplane.aclpb.v1.Rule.fragment",
                    "#[serde(default, skip_serializing_if = \"Option::is_none\")]",
                )
                // The counter is a required string, so an unquoted null must
                // reject instead of becoming the text `null`.
                .field_attribute(
                    ".modules.acl.controlplane.aclpb.v1.Rule.counter",
                    "#[serde(deserialize_with = \"crate::deserialize_required_string\")]",
                );
            // An empty repeated field means the same as an absent one, so it
            // is left out of the document instead of printed as `[]`.
            for field in [
                "actions",
                "devices",
                "vlan_ranges",
                "sources4",
                "sources6",
                "destinations4",
                "destinations6",
                "proto_ranges",
                "src_port_ranges",
                "dst_port_ranges",
            ] {
                builder = builder.field_attribute(
                    format!(".modules.acl.controlplane.aclpb.v1.Rule.{field}"),
                    "#[serde(default, skip_serializing_if = \"Vec::is_empty\", deserialize_with = \"crate::deserialize_null_as_empty\")]",
                );
            }
            builder
        })
        .compile()?;

    ync_build::client("../../..", &["modules/l3b/controlplane/l3bpb/v1/l3b.proto"])
        .with(|builder| builder.message_attribute(".", "#[derive(Serialize)]"))
        .compile()
}
