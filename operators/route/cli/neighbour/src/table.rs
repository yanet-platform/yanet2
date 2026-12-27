use std::borrow::Cow;

use clap::CommandFactory;
use clap_complete::engine::CompletionCandidate;
use flatbuffers::FlatBufferBuilder;
use tabled::Tabled;
use ync::{completion, display::print_table_from_entries, errors::Error, output, rpc::FlatRequest};

use crate::{Cmd, CreateTableCmd, NeighbourService, RemoveTableCmd, UpdateTableCmd, client, fb};

fn list_request() -> FlatRequest<fb::ListNeighbourTablesRequest<'static>> {
    let mut builder = FlatBufferBuilder::new();
    let root = fb::ListNeighbourTablesRequest::create(&mut builder, &fb::ListNeighbourTablesRequestArgs {});
    FlatRequest::finish(builder, root)
}

pub fn table_candidates() -> Vec<CompletionCandidate> {
    completion::candidates(Cmd::command, client, async move |mut client| {
        let response = client.list_tables(list_request()).await?.into_inner();
        Ok(response
            .root()
            .tables()
            .unwrap_or_default()
            .iter()
            .filter_map(|table| table.name().map(str::to_owned))
            .collect())
    })
}

pub async fn list_tables(service: &mut NeighbourService) -> Result<(), Error> {
    let response = service
        .unary("list tables", list_request(), async |client, request| {
            client.list_tables(request).await
        })
        .await?;

    let tables = response.root().tables().unwrap_or_default();
    output::data(
        || tables,
        || {
            if tables.is_empty() {
                output::empty_with_hint(
                    format_args!("No neighbour tables found."),
                    format_args!(
                        "create one with 'yanet-cli-operator-neighbour table create <name> --default-priority <n>'"
                    ),
                );
                return;
            }

            print_table_from_entries(tables.iter());
        },
    );
    Ok(())
}

pub async fn create_table(service: &mut NeighbourService, cmd: CreateTableCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let args = fb::CreateNeighbourTableRequestArgs {
        name: Some(builder.create_string(&cmd.name)),
        default_priority: cmd.default_priority,
    };
    let root = fb::CreateNeighbourTableRequest::create(&mut builder, &args);
    service
        .unary(
            "create table",
            FlatRequest::finish(builder, root),
            async |client, request| client.create_table(request).await,
        )
        .await?;

    output::success("create table", format_args!("Created table '{}'.", cmd.name));
    Ok(())
}

pub async fn update_table(service: &mut NeighbourService, cmd: UpdateTableCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let args = fb::UpdateNeighbourTableRequestArgs {
        name: Some(builder.create_string(&cmd.name)),
        default_priority: cmd.default_priority,
    };
    let root = fb::UpdateNeighbourTableRequest::create(&mut builder, &args);
    service
        .unary_with(
            "update table",
            FlatRequest::finish(builder, root),
            service.not_found("update table", &format!("table '{}'", cmd.name)),
            async |client, request| client.update_table(request).await,
        )
        .await?;

    output::success(
        "update table",
        format_args!(
            "Updated table '{}' (default priority {}).",
            cmd.name, cmd.default_priority
        ),
    );
    Ok(())
}

pub async fn remove_table(service: &mut NeighbourService, cmd: RemoveTableCmd) -> Result<(), Error> {
    let mut builder = FlatBufferBuilder::new();
    let name = Some(builder.create_string(&cmd.name));
    let root = fb::RemoveNeighbourTableRequest::create(&mut builder, &fb::RemoveNeighbourTableRequestArgs { name });
    service
        .unary_with(
            "remove table",
            FlatRequest::finish(builder, root),
            service.not_found("remove table", &format!("table '{}'", cmd.name)),
            async |client, request| client.remove_table(request).await,
        )
        .await?;

    output::success("remove table", format_args!("Removed table '{}'.", cmd.name));
    Ok(())
}

impl Tabled for fb::NeighbourTableInfo<'_> {
    const LENGTH: usize = 4;

    fn fields(&self) -> Vec<Cow<'_, str>> {
        vec![
            Cow::Borrowed(self.name().unwrap_or_default()),
            Cow::Owned(self.default_priority().to_string()),
            Cow::Owned(self.entry_count().to_string()),
            Cow::Owned(self.built_in().to_string()),
        ]
    }

    fn headers() -> Vec<Cow<'static, str>> {
        vec![
            Cow::Borrowed("NAME"),
            Cow::Borrowed("DEFAULT PRIORITY"),
            Cow::Borrowed("ENTRIES"),
            Cow::Borrowed("BUILT-IN"),
        ]
    }
}
