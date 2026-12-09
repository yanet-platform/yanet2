use core::error::Error;

/// Wire messages read from rule documents as well as rendered in output.
///
/// They refuse unknown fields: a misspelt key would otherwise read as an
/// omitted one, and `lable: 100` would replace a live rule with label 0.
const DESERIALIZE_MESSAGES: &[&str] = &[
    ".modules.route_mpls.controlplane.routemplspb.v1.Rule",
    ".modules.route_mpls.controlplane.routemplspb.v1.NextHop",
];

/// Scalar fields a rule document may omit, read as their zero value.
///
/// The weight is left out: a zero weight takes no share of the traffic, so a
/// rule must state it.
const DEFAULT_FIELDS: &[&str] = &[
    ".modules.route_mpls.controlplane.routemplspb.v1.NextHop.kind",
    ".modules.route_mpls.controlplane.routemplspb.v1.NextHop.label",
    ".modules.route_mpls.controlplane.routemplspb.v1.NextHop.counter",
];

fn main() -> Result<(), Box<dyn Error>> {
    let mut build = ync_build::client(
        "../../..",
        &["modules/route-mpls/controlplane/routemplspb/v1/routempls.proto"],
    )
    .serialize()
    .with(|builder| builder.enum_attribute(".", "#[derive(serde::Serialize)]"));
    for message in DESERIALIZE_MESSAGES {
        build = build.with(|builder| {
            builder
                .message_attribute(message, "#[derive(serde::Deserialize)]")
                .message_attribute(message, "#[serde(deny_unknown_fields)]")
        });
    }
    for field in DEFAULT_FIELDS {
        build = build.with(|builder| builder.field_attribute(field, "#[serde(default)]"));
    }

    build.compile()
}
