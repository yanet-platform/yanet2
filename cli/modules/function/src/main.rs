//! CLI for YANET "function" module.

use core::str::FromStr;

use clap::{CommandFactory, Parser};
use clap_complete::engine::{ArgValueCandidates, CompletionCandidate};
use flatbuffers::{FlatBufferBuilder, WIPOffset};
use tonic::{Status, codec::CompressionEncoding};
use ync::{
    GlobalArgs,
    client::{LayeredChannel, Service},
    completion, display,
    errors::Error,
    output,
    rpc::FlatRequest,
};

mod wire {
    include!(concat!(env!("OUT_DIR"), "/function_client.rs"));
}

use self::wire::{
    common::commonfb::v_1 as common, controlplane::ynfb::v_1 as fb, function_service_client::FunctionServiceClient,
    function_service_server::SERVICE_NAME as FUNCTION_SERVICE,
};

fn client(channel: LayeredChannel) -> FunctionServiceClient<LayeredChannel> {
    FunctionServiceClient::new(channel)
        .send_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Zstd)
        .accept_compressed(CompressionEncoding::Gzip)
}

/// Manages functions.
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
    /// List all functions.
    List,
    /// Show function definition.
    Show(ShowCmd),
    /// Update function configurations.
    Update(UpdateCmd),
    /// Delete function.
    Delete(DeleteCmd),
}

impl ModeCmd {
    fn action(&self) -> &'static str {
        match self {
            Self::List => "list functions",
            Self::Show(..) => "show function",
            Self::Update(..) => "update function",
            Self::Delete(..) => "delete function",
        }
    }
}

#[derive(Debug, Clone, Parser)]
pub struct ShowCmd {
    /// Function name.
    #[arg(long, short = 'n', add = ArgValueCandidates::new(function_candidates))]
    pub name: String,
}

#[derive(Debug, Clone, Parser)]
#[command(
    after_help = "Examples:\n  yanet-cli function update --name my-function \\\n      --chains edge:20=filter:acl,route:ipv4 \\\n      --chains control:10=counter:rx"
)]
pub struct UpdateCmd {
    /// Function name.
    #[arg(long, short = 'n', add = ArgValueCandidates::new(function_candidates))]
    pub name: String,
    /// Chains in format `name:weight=type:name,type:name`.
    #[arg(long, required = true)]
    chains: Vec<FunctionChain>,
}

impl From<&UpdateCmd> for FlatRequest<fb::UpdateFunctionRequest<'static>> {
    fn from(cmd: &UpdateCmd) -> Self {
        let mut builder = FlatBufferBuilder::new();
        let id = function_id(&mut builder, &cmd.name);
        let chains: Vec<_> = cmd.chains.iter().map(|chain| chain.pack(&mut builder)).collect();
        let chains = builder.create_vector(&chains);
        let function = fb::Function::create(&mut builder, &fb::FunctionArgs { id: Some(id), chains: Some(chains) });
        let root = fb::UpdateFunctionRequest::create(
            &mut builder,
            &fb::UpdateFunctionRequestArgs { function: Some(function) },
        );
        Self::finish(builder, root)
    }
}

#[derive(Debug, Clone)]
struct FunctionChain {
    name: String,
    weight: u64,
    modules: Vec<(String, String)>,
}

impl FunctionChain {
    fn pack<'a>(&self, builder: &mut FlatBufferBuilder<'a>) -> WIPOffset<fb::FunctionChain<'a>> {
        let mut modules = Vec::with_capacity(self.modules.len());
        for (kind, name) in &self.modules {
            let kind = builder.create_string(kind);
            let name = builder.create_string(name);
            modules.push(common::ModuleId::create(
                builder,
                &common::ModuleIdArgs { type_: Some(kind), name: Some(name) },
            ));
        }
        let name = builder.create_string(&self.name);
        let modules = builder.create_vector(&modules);
        let chain = fb::Chain::create(
            builder,
            &fb::ChainArgs {
                name: Some(name),
                modules: Some(modules),
            },
        );
        fb::FunctionChain::create(
            builder,
            &fb::FunctionChainArgs {
                chain: Some(chain),
                weight: self.weight,
            },
        )
    }
}

impl FromStr for FunctionChain {
    type Err = String;

    fn from_str(s: &str) -> Result<Self, Self::Err> {
        let (chain, modules) = s
            .split_once('=')
            .ok_or_else(|| format!("invalid chain format: expected 'name:weight=modules', got {s:?}"))?;
        let (name, weight) = chain
            .split_once(':')
            .ok_or_else(|| format!("invalid chain format: expected 'name:weight', got {chain:?}"))?;
        let weight = weight
            .parse()
            .map_err(|e| format!("invalid chain weight {weight:?}: {e}"))?;
        let modules = modules
            .split(',')
            .map(|module| {
                let (kind, name) = module.split_once(':').ok_or_else(|| {
                    format!("invalid module format: expected 'module_type:config_name', got {module:?}")
                })?;
                Ok((kind.to_owned(), name.to_owned()))
            })
            .collect::<Result<_, String>>()?;
        Ok(Self {
            name: name.to_owned(),
            weight,
            modules,
        })
    }
}

#[derive(Debug, Clone, Parser)]
pub struct DeleteCmd {
    /// Function name.
    #[arg(long, short = 'n', add = ArgValueCandidates::new(function_candidates))]
    pub name: String,
}

fn main() -> std::process::ExitCode {
    ync::entrypoint(|cmd: &Cmd| cmd.globals.options(), run)
}

async fn run(cmd: Cmd) -> Result<(), Error> {
    let action = cmd.mode.action();
    let mut service = Service::connect_for(&cmd.globals.connection, action, FUNCTION_SERVICE, client).await?;

    match cmd.mode {
        ModeCmd::List => {
            let response = service
                .unary_with(
                    action,
                    list_request(),
                    service.not_found(action, "requested function"),
                    async |client, request| client.list(request).await,
                )
                .await?;
            let ids = response.root().ids().unwrap_or_default();
            output::data(
                || ids,
                || {
                    display::print_names(
                        ids.iter().map(|id| id.name().unwrap_or_default()),
                        format_args!("No functions found."),
                    )
                },
            );
        }
        ModeCmd::Show(show) => {
            let mut builder = FlatBufferBuilder::new();
            let id = function_id(&mut builder, &show.name);
            let root = fb::GetFunctionRequest::create(&mut builder, &fb::GetFunctionRequestArgs { id: Some(id) });
            let response = service
                .unary_with(
                    action,
                    FlatRequest::finish(builder, root),
                    service.not_found(action, &format!("function '{}'", show.name)),
                    async |client, request| client.get(request).await,
                )
                .await?;
            let function = response.root().function().ok_or_else(|| {
                Error::from_status(
                    Status::not_found(format!("function '{}' not found", show.name)),
                    action,
                    service.endpoint(),
                    FUNCTION_SERVICE,
                )
            })?;
            output::data(
                || function,
                || {
                    print!(
                        "{}",
                        serde_yaml::to_string(&function).expect("function YAML serialization must not fail")
                    );

                    if function.chains().unwrap_or_default().is_empty() {
                        output::empty_with_hint(
                            format_args!("No chains found for '{}'.", show.name),
                            format_args!(
                                "create one with 'yanet-cli function update --name <name> --chains <name:weight=type:name>'"
                            ),
                        );
                    }
                },
            );
        }
        ModeCmd::Update(update) => {
            // Keep the backend precondition error for unresolved modules on
            // upsert.
            service
                .unary(action, FlatRequest::from(&update), async |client, request| {
                    client.update(request).await
                })
                .await?;
            output::success(action, format_args!("Updated function '{}'.", update.name));
        }
        ModeCmd::Delete(delete) => {
            let name = delete.name;
            let mut builder = FlatBufferBuilder::new();
            let id = function_id(&mut builder, &name);
            let root = fb::DeleteFunctionRequest::create(&mut builder, &fb::DeleteFunctionRequestArgs { id: Some(id) });
            service
                .unary_with(
                    action,
                    FlatRequest::finish(builder, root),
                    service.not_found(action, &format!("function '{name}'")),
                    async |client, request| client.delete(request).await,
                )
                .await?;
            output::success(action, format_args!("Deleted function '{name}'."));
        }
    }

    Ok(())
}

fn function_id<'a>(builder: &mut FlatBufferBuilder<'a>, name: &str) -> WIPOffset<common::FunctionId<'a>> {
    let name = builder.create_string(name);
    common::FunctionId::create(builder, &common::FunctionIdArgs { name: Some(name) })
}

fn list_request() -> FlatRequest<fb::ListFunctionsRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = fb::ListFunctionsRequest::create(&mut builder, &fb::ListFunctionsRequestArgs {});
    FlatRequest::finish(builder, root)
}

fn function_candidates() -> Vec<CompletionCandidate> {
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
    use ync::rpc::{Decode, Encode, FlatResponse};

    use super::*;

    #[test]
    fn test_update_preserves_weights_module_order_and_output_field_names() {
        let cmd = UpdateCmd {
            name: "edge".into(),
            chains: vec![
                "active:65535=acl:filter,route:wan".parse().unwrap(),
                "idle:0=forward:f".parse().unwrap(),
            ],
        };
        let request = FlatRequest::from(&cmd);
        let bytes = FlatRequest::encode_request(tonic::Request::new(request)).into_inner();
        // A read and a replacement have the same single-field envelope.
        let response = FlatResponse::<fb::GetFunctionResponse<'static>>::decode_message(bytes).unwrap();
        let function = response.root().function().unwrap();
        let expected = json!({
            "id": { "name": "edge" },
            "chains": [
                { "chain": { "name": "active", "modules": [
                    { "type": "acl", "name": "filter" }, { "type": "route", "name": "wan" }
                ] }, "weight": 65535 },
                { "chain": { "name": "idle", "modules": [{ "type": "forward", "name": "f" }] }, "weight": 0 }
            ]
        });
        assert_eq!(expected, serde_json::to_value(function).unwrap());
    }
}
