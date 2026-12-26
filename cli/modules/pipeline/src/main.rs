//! CLI for YANET "pipeline" module.

use clap::{CommandFactory, Parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use flatbuffers::{FlatBufferBuilder, WIPOffset};
use tonic::codec::CompressionEncoding;
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    completion, display,
    errors::Error,
    output,
    rpc::FlatRequest,
};

mod wire {
    include!(concat!(env!("OUT_DIR"), "/pipeline_client.rs"));
}

use self::wire::{
    common::commonfb::v_1 as common, controlplane::ynfb::v_1 as fb, pipeline_service_client::PipelineServiceClient,
    pipeline_service_server::SERVICE_NAME as PIPELINE_SERVICE,
};

fn client(channel: LayeredChannel) -> PipelineServiceClient<LayeredChannel> {
    PipelineServiceClient::new(channel)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

/// Manages pipelines.
#[derive(Debug, Clone, Parser)]
#[command(version = ync::version(), about)]
#[command(flatten_help = true)]
pub struct Cmd {
    #[clap(subcommand)]
    pub mode: ModeCmd,
    #[command(flatten)]
    pub globals: GlobalArgs,
}

#[derive(Debug, Clone, Parser)]
pub enum ModeCmd {
    /// List all pipelines.
    List,
    /// Show pipeline definition.
    Show(ShowCmd),
    /// Update pipeline configurations.
    Update(UpdateCmd),
    /// Delete pipeline.
    Delete(DeleteCmd),
}

impl ModeCmd {
    pub fn action(&self) -> &'static str {
        match self {
            ModeCmd::List => "list pipelines",
            ModeCmd::Show(..) => "show pipeline",
            ModeCmd::Update(..) => "update pipeline",
            ModeCmd::Delete(..) => "delete pipeline",
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct ShowCmd {
    /// Pipeline name.
    #[arg(long, short = 'n', add = ArgValueCandidates::new(pipeline_candidates))]
    pub name: String,
}

#[derive(Debug, Clone, Parser)]
#[command(after_help = "Examples:\n  yanet-cli pipeline update --name main --functions acl,route")]
pub struct UpdateCmd {
    /// Pipeline name.
    #[arg(long, short = 'n', add = ArgValueCandidates::new(pipeline_candidates))]
    pub name: String,
    /// Pipeline functions.
    #[arg(long, required = true, num_args = 0.., value_delimiter = ',')]
    pub functions: Vec<String>,
}

impl UpdateCmd {
    fn pack<'a>(&self, builder: &mut FlatBufferBuilder<'a>) -> WIPOffset<fb::Pipeline<'a>> {
        let id = pipeline_id(builder, &self.name);
        let functions: Vec<_> = self
            .functions
            .iter()
            .map(|name| {
                let name = builder.create_string(name);
                common::FunctionId::create(builder, &common::FunctionIdArgs { name: Some(name) })
            })
            .collect();
        let functions = builder.create_vector(&functions);
        fb::Pipeline::create(
            builder,
            &fb::PipelineArgs {
                id: Some(id),
                functions: Some(functions),
            },
        )
    }
}

#[derive(Debug, Clone, Parser)]
pub struct DeleteCmd {
    /// Pipeline name.
    #[arg(long, short = 'n', add = ArgValueCandidates::new(pipeline_candidates))]
    pub name: String,
}

fn list_request() -> FlatRequest<fb::ListPipelinesRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = fb::ListPipelinesRequest::create(&mut builder, &fb::ListPipelinesRequestArgs {});
    FlatRequest::finish(builder, root)
}

fn pipeline_id<'a>(builder: &mut FlatBufferBuilder<'a>, name: &str) -> WIPOffset<common::PipelineId<'a>> {
    let name = builder.create_string(name);
    common::PipelineId::create(builder, &common::PipelineIdArgs { name: Some(name) })
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.action();
    let mut service = Service::connect_for(&cmd.globals.connection, action, PIPELINE_SERVICE, client).await?;

    match cmd.mode {
        ModeCmd::List => {
            let response = service
                .unary_with(
                    action,
                    list_request(),
                    service.not_found(action, "pipeline service"),
                    async |client, request| client.list(request).await,
                )
                .await?;
            let ids = response.root().ids().unwrap_or_default();
            output::data(
                || ids,
                || {
                    display::print_names(
                        ids.iter().map(|id| id.name().unwrap_or_default()),
                        format_args!("No pipelines found."),
                    )
                },
            );
        }
        ModeCmd::Show(ShowCmd { name }) => {
            let mut builder = FlatBufferBuilder::new();
            let id = pipeline_id(&mut builder, &name);
            let root = fb::GetPipelineRequest::create(&mut builder, &fb::GetPipelineRequestArgs { id: Some(id) });
            let response = service
                .unary_with(
                    action,
                    FlatRequest::finish(builder, root),
                    service.not_found(action, &format!("pipeline '{name}'")),
                    async |client, request| client.get(request).await,
                )
                .await?;
            let pipeline = response.root().pipeline().ok_or_else(|| {
                Error::from_status(
                    tonic::Status::not_found(format!("pipeline {name} not found")),
                    action,
                    service.endpoint(),
                    PIPELINE_SERVICE,
                )
            })?;
            output::data(
                || pipeline,
                || {
                    print!(
                        "{}",
                        serde_yaml::to_string(&pipeline).expect("pipeline YAML serialization must not fail")
                    );
                    if pipeline.functions().unwrap_or_default().is_empty() {
                        output::empty_with_hint(
                            format_args!("No functions found for '{name}'."),
                            format_args!(
                                "create one with 'yanet-cli pipeline update --name <name> --functions <function>'"
                            ),
                        );
                    }
                },
            );
        }
        ModeCmd::Update(update) => {
            let mut builder = FlatBufferBuilder::new();
            let pipeline = update.pack(&mut builder);
            let root = fb::UpdatePipelineRequest::create(
                &mut builder,
                &fb::UpdatePipelineRequestArgs { pipeline: Some(pipeline) },
            );
            service
                .unary(action, FlatRequest::finish(builder, root), async |client, request| {
                    client.update(request).await
                })
                .await?;
            output::success(action, format_args!("Updated pipeline '{}'.", update.name));
        }
        ModeCmd::Delete(DeleteCmd { name }) => {
            let mut builder = FlatBufferBuilder::new();
            let id = pipeline_id(&mut builder, &name);
            let root = fb::DeletePipelineRequest::create(&mut builder, &fb::DeletePipelineRequestArgs { id: Some(id) });
            service
                .unary_with(
                    action,
                    FlatRequest::finish(builder, root),
                    service.not_found(action, &format!("pipeline '{name}'")),
                    async |client, request| client.delete(request).await,
                )
                .await?;
            output::success(action, format_args!("Deleted pipeline '{name}'."));
        }
    }

    Ok(())
}

fn pipeline_candidates() -> Vec<CompletionCandidate> {
    completion::candidates(Cmd::command, client, async move |mut client| {
        let response = client.list(list_request()).await?.into_inner();
        Ok(response
            .root()
            .ids()
            .unwrap_or_default()
            .iter()
            .map(|id| id.name().unwrap_or_default().to_owned())
            .collect())
    })
}

#[cfg(test)]
mod tests {
    use serde_json::json;

    use super::*;

    #[test]
    fn test_pipeline_json_preserves_empty_and_ordered_repeated_functions() {
        for (functions, expected) in [
            (vec![], json!([])),
            (
                vec!["z".into(), "a".into(), "z".into()],
                json!([{"name":"z"},{"name":"a"},{"name":"z"}]),
            ),
        ] {
            let update = UpdateCmd { name: "main".into(), functions };
            let mut builder = FlatBufferBuilder::new();
            let root = update.pack(&mut builder);
            builder.finish_minimal(root);
            let pipeline = flatbuffers::root::<fb::Pipeline>(builder.finished_data()).unwrap();
            assert_eq!(
                json!({"id":{"name":"main"},"functions":expected}),
                serde_json::to_value(pipeline).unwrap()
            );
        }
    }
}
