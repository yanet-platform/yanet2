//! Pipeline arguments and tabular output for device commands.

use core::str::FromStr;
use std::borrow::Cow;

use clap::Args;
use flatbuffers::{FlatBufferBuilder, WIPOffset};
use tabled::Tabled;

use crate::wire::common::commonfb::v_1 as common;

#[derive(Debug, Clone)]
struct Binding {
    name: String,
    weight: u64,
}

impl FromStr for Binding {
    type Err = String;

    fn from_str(value: &str) -> Result<Self, Self::Err> {
        let (name, weight) = value
            .split_once(':')
            .ok_or_else(|| format!("invalid pipeline format '{value}': expected 'name:weight'"))?;
        let weight = weight
            .parse()
            .map_err(|err| format!("invalid weight in '{value}': {err}"))?;
        Ok(Self { name: name.to_owned(), weight })
    }
}

/// Ordered pipeline assignments for the two directions of a device.
#[derive(Debug, Clone, Args)]
pub struct Bindings {
    /// Pipeline assignments in format "pipeline_name:weight".
    #[arg(long, short = 'i')]
    input: Vec<Binding>,
    /// Pipeline assignments in format "pipeline_name:weight".
    #[arg(long, short = 'o')]
    output: Vec<Binding>,
}

impl Bindings {
    /// Packs the two directions into the enclosing update request.
    pub fn pack<'a>(&self, builder: &mut FlatBufferBuilder<'a>) -> WIPOffset<common::Device<'a>> {
        let mut bindings = |entries: &[Binding]| {
            let offsets: Vec<_> = entries
                .iter()
                .map(|binding| {
                    let name = builder.create_string(&binding.name);
                    common::DevicePipeline::create(
                        builder,
                        &common::DevicePipelineArgs {
                            name: Some(name),
                            weight: binding.weight,
                        },
                    )
                })
                .collect();
            builder.create_vector(&offsets)
        };
        let input = Some(bindings(&self.input));
        let output = Some(bindings(&self.output));
        common::Device::create(builder, &common::DeviceArgs { input, output })
    }
}

/// One row of a device's pipeline bindings table.
pub struct BindingRow<'a> {
    direction: &'static str,
    pipeline: &'a str,
    weight: u64,
}

impl Tabled for BindingRow<'_> {
    const LENGTH: usize = 3;

    fn fields(&self) -> Vec<Cow<'_, str>> {
        vec![
            Cow::Borrowed(self.direction),
            Cow::Borrowed(self.pipeline),
            Cow::Owned(self.weight.to_string()),
        ]
    }

    fn headers() -> Vec<Cow<'static, str>> {
        vec![
            Cow::Borrowed("DIRECTION"),
            Cow::Borrowed("PIPELINE"),
            Cow::Borrowed("WEIGHT"),
        ]
    }
}

/// Flattens a device's input and output pipeline bindings into rows sorted
/// by direction, then pipeline name.
pub fn binding_rows(device: common::Device<'_>) -> Vec<BindingRow<'_>> {
    let mut rows = Vec::new();
    for (direction, bindings) in [("input", device.input()), ("output", device.output())] {
        rows.extend(bindings.unwrap_or_default().iter().map(|binding| BindingRow {
            direction,
            pipeline: binding.name().unwrap_or_default(),
            weight: binding.weight(),
        }));
    }
    rows.sort_by_key(|row| (row.direction, row.pipeline));
    rows
}

#[cfg(test)]
mod tests {
    use clap::Parser;

    use super::*;

    #[derive(Parser)]
    struct Command {
        #[command(flatten)]
        bindings: Bindings,
    }

    /// Verifies that only the display sorts bindings by direction and name.
    #[test]
    fn test_binding_rows_keep_wire_order() {
        let cmd = Command::parse_from(["update", "-i", "b:2", "-i", "a:1", "-o", "a:3"]);
        let mut builder = FlatBufferBuilder::new();
        let device = cmd.bindings.pack(&mut builder);
        builder.finish(device, None);
        let device = flatbuffers::root::<common::Device>(builder.finished_data()).unwrap();
        assert_eq!(Some("b"), device.input().unwrap().get(0).name());
        let rows = binding_rows(device);
        let got: Vec<_> = rows
            .iter()
            .map(|row| (row.direction, row.pipeline, row.weight))
            .collect();
        assert_eq!(vec![("input", "a", 1), ("input", "b", 2), ("output", "a", 3)], got);
    }
}
