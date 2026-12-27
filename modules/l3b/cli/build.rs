use core::error::Error;

fn main() -> Result<(), Box<dyn Error>> {
    ync_build::flatbuffers("../../..", "modules/l3b/controlplane/l3bfb/v1/l3b.fbs")
        .serialize(&[
            "modules.l3b.controlplane.l3bfb.v1.GetServiceResponse",
            "modules.l3b.controlplane.l3bfb.v1.ListSessionsResponse",
        ])
        .compile()?;
    ync_build::client("../../..", &["modules/l3b/controlplane/l3bpb/v2/l3b.proto"])
        .with(|mut builder| {
            for (message, fields) in [
                ("ObjectRef", &["incarnation"][..]),
                ("RealRef", &["incarnation"]),
                ("RealKey", &["destination_address"]),
                ("PageEnd", &["next_cursor"]),
                ("WorkerStatus", &["worker_id", "publication"]),
                ("CounterValue", &[]),
                ("CounterGroup", &["semantic_id", "accumulation_id", "provenance"]),
                (
                    "PublicationStatusPage",
                    &["accepted_token", "target_publication", "cohort"],
                ),
                ("ReadinessGroup", &["provenance"]),
                ("CleanupStatus", &["provenance"]),
                (
                    "WlcStatus",
                    &[
                        "sample_id",
                        "input_publication",
                        "result_publication",
                        "confirmation_id",
                        "cohort",
                    ],
                ),
                ("QuorumObservation", &["assignment_id", "config_revision", "checker_id"]),
                ("RealRuntime", &["publication"]),
                ("VsRuntime", &["publication", "health_activation_id"]),
                ("VsStatusPage", &["accepted_token"]),
            ] {
                builder = builder.message_attribute(message, "#[derive(serde::Serialize)]");
                for field in fields {
                    builder = builder.field_attribute(
                        format!("{message}.{field}"),
                        r#"#[serde(serialize_with = "crate::v2::serialize_bytes")]"#,
                    );
                }
            }
            builder
        })
        .compile()
}
