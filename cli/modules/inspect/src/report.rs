use std::collections::{BTreeMap, BTreeSet};

use bytesize::ByteSize;
use unicode_segmentation::UnicodeSegmentation;
use unicode_width::UnicodeWidthStr;
use ync::{display, output};

use crate::{
    fb,
    memory::{MemoryNodes, MemoryTree, node_live},
    wire::common::commonfb::v_1::DevicePipeline,
};

#[derive(Clone, Copy, Default, PartialEq, Eq)]
enum Style {
    #[default]
    Plain,
    Dim,
    Bold,
    Warning,
    Error,
}

impl Style {
    fn paint(self, text: &str, colored: bool) -> String {
        if !colored {
            return text.to_string();
        }
        match self {
            Self::Plain => text.to_string(),
            Self::Dim => output::paint_dim(text),
            Self::Bold => output::paint_bold(text),
            Self::Warning => output::paint_warning(text),
            Self::Error => output::paint_error(text),
        }
    }
}

struct Span {
    text: String,
    style: Style,
}

impl Span {
    fn new(text: impl Into<String>, style: Style) -> Self {
        Self { text: text.into(), style }
    }
}

struct Field {
    label: &'static str,
    value: String,
    style: Style,
}

impl Field {
    fn new(label: &'static str, value: impl Into<String>) -> Self {
        Self {
            label,
            value: value.into(),
            style: Style::Plain,
        }
    }

    fn width(&self) -> usize {
        self.label.width() + usize::from(!self.label.is_empty()) + self.value.width()
    }
}

struct Record {
    kind: &'static str,
    prefix: String,
    name: String,
    fields: Vec<Field>,
    tree: bool,
    dimmed: bool,
}

impl Record {
    fn new(kind: &'static str, name: impl Into<String>, fields: Vec<Field>) -> Self {
        Self {
            kind,
            prefix: String::new(),
            name: name.into(),
            fields,
            tree: false,
            dimmed: false,
        }
    }

    fn name_width(&self) -> usize {
        self.prefix.width() + self.name.width()
    }

    fn field_group(&self) -> &'static str {
        if self.tree { "memory" } else { self.kind }
    }
}

pub fn render(response: fb::InspectResponse<'_>, memory: bool) {
    let Some(info) = response.instance_info() else {
        output::empty(format_args!("No instance information found."));
        return;
    };

    let colored = output::stdout_is_terminal() && output::is_colored();
    let groups = vec![
        memory_records(info, memory, colored),
        device_records(info),
        pipeline_records(info),
        function_records(info),
        module_records(info),
    ];

    let width = display::terminal_width().filter(|&width| width > 0);
    let header = format!("YANET  instance {}  NUMA {}", info.instance_idx(), info.numa_idx());
    let report = format_report(&header, &groups, width, colored);
    print!("{report}");
}

fn bytes(value: u64) -> String {
    ByteSize::b(value).display().iec().to_string()
}

/// Escaped control characters keep names from injecting terminal commands
/// or creating extra report lines.
fn name(value: &str) -> String {
    let mut escaped = String::new();
    for ch in value.chars() {
        if ch.is_control() {
            escaped.extend(ch.escape_default());
        } else {
            escaped.push(ch);
        }
    }
    escaped
}

fn list(values: impl IntoIterator<Item = String>, separator: &str) -> String {
    let mut values = values.into_iter();
    let Some(mut list) = values.next() else {
        return "-".into();
    };
    for value in values {
        list.push_str(separator);
        list.push_str(&value);
    }
    list
}

fn nonempty(records: Vec<Record>, kind: &'static str) -> Vec<Record> {
    if records.is_empty() {
        vec![Record::new(kind, "-", vec![Field::new("", "none")])]
    } else {
        records
    }
}

fn memory_records(info: fb::InstanceInfo<'_>, details: bool, unicode: bool) -> Vec<Record> {
    let mut agents: Vec<_> = info.agents().unwrap_or_default().iter().collect();
    agents.sort_by_key(|agent| agent.name().unwrap_or_default());
    let mut rows = Vec::new();
    if let Some(allocator) = info.cp_allocator() {
        rows.push(Record::new(
            "allocator",
            "control-plane",
            vec![
                Field::new("free", bytes(allocator.free_bytes())),
                Field::new("largest", bytes(allocator.largest_free_block_bytes())),
            ],
        ));
        if details {
            rows.extend(pool_records("control-plane", allocator));
        }
    }
    for agent in agents {
        let agent_name = agent.name().unwrap_or_default();
        let mut instances: Vec<_> = agent.instances().unwrap_or_default().iter().collect();
        if instances.is_empty() {
            let mut fields = if details {
                memory_fields("-".into(), "-".into(), false)
            } else {
                Vec::new()
            };
            fields.push(Field::new("instances", "0"));
            rows.push(Record::new("memory", name(agent_name), fields));
        }
        instances.sort_by_key(|instance| (instance.pid(), instance.generation()));
        for instance in instances {
            let limit = instance.memory_limit();
            let free = instance.free_bytes();
            let allocator = instance.allocator();
            let used = limit.saturating_sub(free);
            let mut usage = Field::new("", "-");
            if limit > 0 {
                let percent = u128::from(used) * 100 / u128::from(limit);
                usage.value = format!("{percent}%");
                usage.style = match percent {
                    95.. => Style::Error,
                    80.. => Style::Warning,
                    _ => Style::Plain,
                };
                if percent >= 80 {
                    usage.value.push_str(" !");
                }
            }
            let row = Record::new(
                "memory",
                name(agent_name),
                vec![
                    Field::new("pid", instance.pid().to_string()),
                    Field::new("gen", instance.generation().to_string()),
                    Field::new("used", format!("{} / {}", bytes(used), bytes(limit))),
                    Field::new("free", bytes(free)),
                    Field::new(
                        "largest",
                        allocator
                            .map(|allocator| bytes(allocator.largest_free_block_bytes()))
                            .unwrap_or_else(|| "n/a".into()),
                    ),
                    usage,
                ],
            );
            if details {
                rows.extend(memory_tree_records(
                    row,
                    agent_name,
                    instance.memory_tree().unwrap_or_default(),
                    unicode,
                ));
                if let Some(allocator) = allocator {
                    let owner = format!(
                        "{} pid={} gen={}",
                        name(agent_name),
                        instance.pid(),
                        instance.generation()
                    );
                    rows.extend(pool_records(&owner, allocator));
                }
            } else {
                rows.push(row);
            }
        }
    }
    rows.extend(cp_memory_records(info.cp_memory(), details, unicode));
    nonempty(rows, "memory")
}

/// The controlplane zone backs every context that is not an agent arena;
/// it has no pid, generation or arena limit of its own, only the zone
/// allocator's free byte count and the context tree.
fn cp_memory_records(cp_memory: Option<fb::CPMemoryInfo<'_>>, details: bool, unicode: bool) -> Vec<Record> {
    let Some(cp_memory) = cp_memory else {
        return Vec::new();
    };
    let row = Record::new(
        "memory",
        name("cp"),
        vec![
            Field::new("pid", "-"),
            Field::new("gen", "-"),
            Field::new("used", "-"),
            Field::new("free", bytes(cp_memory.free_bytes())),
            Field::new("", "-"),
        ],
    );
    if details {
        memory_tree_records(row, "cp", cp_memory.memory_tree().unwrap_or_default(), unicode)
    } else {
        vec![row]
    }
}

fn pool_records(owner: &str, allocator: fb::AllocatorInfo<'_>) -> Vec<Record> {
    let mut pools: Vec<_> = allocator.pools().unwrap_or_default().iter().collect();
    pools.sort_by_key(|pool| pool.block_size_bytes());
    pools
        .into_iter()
        .map(|pool| {
            Record::new(
                "pool",
                owner,
                vec![
                    Field::new("size", bytes(pool.block_size_bytes())),
                    Field::new("blocks", pool.free_blocks().to_string()),
                    Field::new(
                        "free",
                        bytes(pool.block_size_bytes().saturating_mul(pool.free_blocks())),
                    ),
                ],
            )
        })
        .collect()
}

fn bindings<'a, I>(pipelines: I) -> String
where
    I: IntoIterator<Item = DevicePipeline<'a>>,
{
    list(
        pipelines.into_iter().map(|pipeline| {
            if pipeline.before_selection() {
                return format!("{} (before selection)", name(pipeline.name().unwrap_or_default()));
            }
            format!(
                "{} (w={})",
                name(pipeline.name().unwrap_or_default()),
                pipeline.weight()
            )
        }),
        ", ",
    )
}

fn device_records(info: fb::InstanceInfo<'_>) -> Vec<Record> {
    let mut devices: Vec<_> = info.devices().unwrap_or_default().iter().collect();
    devices.sort_by_key(|device| {
        (
            device.index(),
            device.type_().unwrap_or_default(),
            device.name().unwrap_or_default(),
        )
    });
    nonempty(
        devices
            .into_iter()
            .map(|device| {
                Record::new(
                    "device",
                    format!(
                        "#{} {}:{}",
                        device.index(),
                        name(device.type_().unwrap_or_default()),
                        name(device.name().unwrap_or_default())
                    ),
                    vec![
                        Field::new("input", bindings(device.input_pipelines().unwrap_or_default())),
                        Field::new("output", bindings(device.output_pipelines().unwrap_or_default())),
                    ],
                )
            })
            .collect(),
        "device",
    )
}

fn pipeline_records(info: fb::InstanceInfo<'_>) -> Vec<Record> {
    let mut pipelines: Vec<_> = info.pipelines().unwrap_or_default().iter().collect();
    pipelines.sort_by_key(|pipeline| pipeline.name().unwrap_or_default());
    nonempty(
        pipelines
            .into_iter()
            .map(|pipeline| {
                Record::new(
                    "pipeline",
                    name(pipeline.name().unwrap_or_default()),
                    vec![Field::new(
                        "",
                        list(pipeline.functions().unwrap_or_default().iter().map(name), " -> "),
                    )],
                )
            })
            .collect(),
        "pipeline",
    )
}

fn function_records(info: fb::InstanceInfo<'_>) -> Vec<Record> {
    let mut functions: Vec<_> = info.functions().unwrap_or_default().iter().collect();
    functions.sort_by_key(|function| function.name().unwrap_or_default());
    let mut rows = Vec::new();
    for function in functions {
        let mut chains: Vec<_> = function.chains().unwrap_or_default().iter().collect();
        if chains.is_empty() {
            rows.push(Record::new(
                "function",
                name(function.name().unwrap_or_default()),
                vec![Field::new("chains", "-")],
            ));
        }
        chains.sort_by_key(|chain| chain.name().unwrap_or_default());
        for chain in chains {
            let mut row = Record::new(
                "function",
                name(function.name().unwrap_or_default()),
                vec![
                    Field::new("chain", name(chain.name().unwrap_or_default())),
                    Field::new("", format!("w={}", chain.weight())),
                    Field::new(
                        "",
                        list(
                            chain.modules().unwrap_or_default().iter().map(|module| {
                                format!(
                                    "{}:{}",
                                    name(module.type_().unwrap_or_default()),
                                    name(module.name().unwrap_or_default())
                                )
                            }),
                            " -> ",
                        ),
                    ),
                ],
            );
            if chain.weight() == 0 {
                row.dimmed = true;
                row.fields.push(Field::new("", "[disabled]"));
            }
            rows.push(row);
        }
    }
    nonempty(rows, "function")
}

fn module_records(info: fb::InstanceInfo<'_>) -> Vec<Record> {
    let mut configs: BTreeMap<&str, Vec<_>> = BTreeMap::new();
    for config in info.cp_configs().unwrap_or_default() {
        configs
            .entry(config.type_().unwrap_or_default())
            .or_default()
            .push(config);
    }
    for group in configs.values_mut() {
        group.sort_by_key(|config| (config.name().unwrap_or_default(), config.generation()));
    }
    let modules = info.dp_modules().unwrap_or_default();
    let loaded: BTreeSet<_> = modules.iter().map(|module| module.name().unwrap_or_default()).collect();
    let mut rows: Vec<_> = modules
        .iter()
        .enumerate()
        .map(|(idx, module)| {
            let values = configs
                .get(module.name().unwrap_or_default())
                .into_iter()
                .flatten()
                .map(|config| {
                    format!(
                        "{} (gen {})",
                        name(config.name().unwrap_or_default()),
                        config.generation()
                    )
                });
            Record::new(
                "module",
                name(module.name().unwrap_or_default()),
                vec![
                    Field::new("id", idx.to_string()),
                    Field::new("configs", list(values, ", ")),
                ],
            )
        })
        .collect();
    for (kind, configs) in configs {
        if !loaded.contains(kind) {
            for config in configs {
                rows.push(Record::new(
                    "config",
                    format!("{}:{}", name(kind), name(config.name().unwrap_or_default())),
                    vec![Field::new("gen", config.generation().to_string())],
                ));
            }
        }
    }
    nonempty(rows, "module")
}

fn memory_fields(total: String, own: String, branch: bool) -> Vec<Field> {
    let mut total = Field::new("total", total);
    total.style = if branch { Style::Bold } else { Style::Plain };
    vec![total, Field::new("own", own)]
}

fn memory_tree_records(mut root: Record, agent_name: &str, nodes: MemoryNodes<'_>, unicode: bool) -> Vec<Record> {
    let tree = MemoryTree::new(nodes);
    let folded_root = match tree.roots.as_slice() {
        &[idx]
            if nodes.get(idx).parent_idx() == u32::MAX && nodes.get(idx).name().unwrap_or_default() == agent_name =>
        {
            Some(idx)
        }
        _ => None,
    };
    if nodes.is_empty() {
        root.name.push_str(" [no contexts]");
    }
    let total = tree
        .roots
        .iter()
        .fold(0u64, |sum, &idx| sum.saturating_add(tree.totals[idx]));
    root.fields.splice(
        0..0,
        memory_fields(
            if nodes.is_empty() { "-".into() } else { bytes(total) },
            folded_root
                .map(|idx| bytes(node_live(nodes.get(idx))))
                .unwrap_or_else(|| "-".into()),
            true,
        ),
    );
    let mut rows = vec![root];

    let roots = folded_root.map(|idx| &tree.children[idx]).unwrap_or(&tree.roots);
    let mut pending: Vec<_> = roots
        .iter()
        .enumerate()
        .rev()
        .map(|(pos, &idx)| (idx, 0, pos + 1 == roots.len()))
        .collect();
    let mut continuation = Vec::new();
    while let Some((idx, depth, last)) = pending.pop() {
        continuation.truncate(depth);
        let node = nodes.get(idx);
        let mut label = name(node.name().unwrap_or_default());
        if node.parent_idx() != u32::MAX && node.parent_idx() as usize >= idx {
            label.push_str(&format!(" [invalid parent #{}]", node.parent_idx()));
        }
        let children = &tree.children[idx];
        let mut row = Record::new(
            "",
            label,
            memory_fields(bytes(tree.totals[idx]), bytes(node_live(node)), !children.is_empty()),
        );
        row.tree = true;
        for &more in &continuation {
            row.prefix.push_str(if more {
                if unicode { "│  " } else { "|  " }
            } else {
                "   "
            });
        }
        row.prefix.push_str(match (unicode, last) {
            (true, false) => "├─ ",
            (true, true) => "└─ ",
            (false, false) => "|- ",
            (false, true) => "`- ",
        });
        rows.push(row);
        continuation.push(!last);
        pending.extend(
            children
                .iter()
                .enumerate()
                .rev()
                .map(|(pos, &child)| (child, depth + 1, pos + 1 == children.len())),
        );
    }
    rows
}

fn format_report(header: &str, groups: &[Vec<Record>], width: Option<usize>, colored: bool) -> String {
    let limit = width.unwrap_or(usize::MAX);
    let kind_width = groups.iter().flatten().map(|row| row.kind.width()).max().unwrap_or(0);
    let mut name_width = groups
        .iter()
        .flatten()
        .filter(|row| !row.tree)
        .map(Record::name_width)
        .max()
        .unwrap_or(0)
        .min((limit / 3).min(40));
    let mut field_widths: BTreeMap<&str, Vec<usize>> = BTreeMap::new();
    for row in groups.iter().flatten() {
        let widths = field_widths.entry(row.field_group()).or_default();
        widths.resize(widths.len().max(row.fields.len()), 0);
        for (width, field) in widths.iter_mut().zip(&row.fields) {
            *width = (*width).max(field.width());
        }
    }
    if let Some(widths) = field_widths.get("memory") {
        let widths = &widths[..widths.len().min(2)];
        let values_width = widths.iter().sum::<usize>() + widths.len().saturating_sub(1) * 2;
        let available = limit.saturating_sub(kind_width + 4 + values_width);
        name_width = name_width.max(
            groups
                .iter()
                .flatten()
                .filter(|row| row.tree)
                .map(Record::name_width)
                .max()
                .unwrap_or(0)
                .min(available),
        );
    }
    let detail_indent = kind_width + name_width + 4;
    let mut rendered_groups = Vec::new();
    let mut longest = header.width().min(limit);

    for group in groups {
        let mut lines = Vec::new();
        for row in group {
            let compact = limit < 80 && (row.field_group() != "memory" || name_width < 8);
            let widths = &field_widths[row.field_group()];
            // Memory roots and children share their leading columns even when
            // process details wrap onto another line.
            let aligned_widths = if row.field_group() == "memory" {
                &widths[..widths.len().min(2)]
            } else {
                widths
            };
            let align = !compact
                && detail_indent
                    .saturating_add(aligned_widths.iter().sum::<usize>())
                    .saturating_add(aligned_widths.len().saturating_sub(1) * 2)
                    <= limit;
            let value_style = if row.dimmed { Style::Dim } else { Style::Plain };
            let mut prefix = vec![
                Span::new(format!("{:<kind_width$}  ", row.kind), Style::Dim),
                Span::new(&row.prefix, Style::Dim),
                Span::new(&row.name, value_style),
            ];
            let mut fields = Vec::new();
            for (idx, field) in row.fields.iter().enumerate() {
                let mut spans = Vec::new();
                if !field.label.is_empty() {
                    spans.push(Span::new(format!("{} ", field.label), Style::Dim));
                }
                spans.push(Span::new(
                    &field.value,
                    if row.dimmed { Style::Dim } else { field.style },
                ));
                if idx + 1 < row.fields.len() {
                    let padding = if align {
                        widths[idx].saturating_sub(field.width()) + 2
                    } else {
                        2
                    };
                    spans.push(Span::new(" ".repeat(padding), Style::Plain));
                }
                fields.push(spans);
            }
            if compact || row.name_width() > name_width {
                lines.extend(wrap(&[prefix], limit, (kind_width + 2).min(limit / 4)));
                let indent = if compact {
                    (kind_width + 2).min(limit / 4)
                } else {
                    detail_indent
                };
                let mut details = vec![vec![Span::new(" ".repeat(indent), Style::Plain)]];
                details.extend(fields);
                lines.extend(wrap(&details, limit, indent));
            } else {
                prefix.push(Span::new(" ".repeat(name_width - row.name_width() + 2), Style::Plain));
                let mut blocks = vec![prefix];
                blocks.extend(fields);
                lines.extend(wrap(&blocks, limit, detail_indent));
            }
        }
        longest = longest.max(
            lines
                .iter()
                .map(|line| line.iter().map(|s| s.text.width()).sum())
                .max()
                .unwrap_or(0),
        );
        rendered_groups.push(lines);
    }

    let mut out = String::new();
    append_lines(
        &mut out,
        wrap(&[vec![Span::new(header, Style::Bold)]], limit, 0),
        colored,
    );
    let separator = if colored { "─" } else { "-" }.repeat(longest.min(limit));
    for lines in rendered_groups {
        out.push_str(&Style::Dim.paint(&separator, colored));
        out.push('\n');
        append_lines(&mut out, lines, colored);
    }
    out
}

/// Wrapping measures plain graphemes before applying colour, preserving
/// long identifiers and avoiding splits inside a Unicode character cluster.
fn wrap(blocks: &[Vec<Span>], width: usize, indent: usize) -> Vec<Vec<Span>> {
    let mut lines = Vec::new();
    let mut line = Vec::new();
    let mut column = 0;
    for block in blocks {
        // Padding between fields does not force a fitting value onto a new
        // line.
        let mut block_width = 0;
        let mut trim = true;
        for span in block.iter().rev() {
            let text = if trim {
                span.text.trim_end_matches(' ')
            } else {
                &span.text
            };
            block_width += text.width();
            trim &= text.is_empty();
        }
        if block_width <= width.saturating_sub(indent) && column > indent && column.saturating_add(block_width) > width
        {
            finish_line(&mut lines, &mut line);
            line.push(Span::new(" ".repeat(indent), Style::Plain));
            column = indent;
        }
        for span in block {
            for word in span.text.split_inclusive(' ') {
                let word_width = word.trim_end_matches(' ').width();
                if column > indent && column.saturating_add(word_width) > width {
                    finish_line(&mut lines, &mut line);
                    line.push(Span::new(" ".repeat(indent), Style::Plain));
                    column = indent;
                }
                for grapheme in word.graphemes(true) {
                    let size = grapheme.width();
                    if grapheme == " " && column >= width {
                        continue;
                    }
                    if column.saturating_add(size) > width && column > indent {
                        finish_line(&mut lines, &mut line);
                        line.push(Span::new(" ".repeat(indent), Style::Plain));
                        column = indent;
                    }
                    if let Some(last) = line.last_mut().filter(|last| last.style == span.style) {
                        last.text.push_str(grapheme);
                    } else {
                        line.push(Span::new(grapheme, span.style));
                    }
                    column += size;
                }
            }
        }
    }
    finish_line(&mut lines, &mut line);
    lines
}

fn finish_line(lines: &mut Vec<Vec<Span>>, line: &mut Vec<Span>) {
    while let Some(last) = line.last_mut() {
        last.text.truncate(last.text.trim_end_matches(' ').len());
        if last.text.is_empty() {
            line.pop();
        } else {
            break;
        }
    }
    if !line.is_empty() {
        lines.push(core::mem::take(line));
    }
}

fn append_lines(out: &mut String, lines: Vec<Vec<Span>>, colored: bool) {
    for line in lines {
        for span in line {
            out.push_str(&span.style.paint(&span.text, colored));
        }
        out.push('\n');
    }
}

#[cfg(test)]
mod test {
    use flatbuffers::FlatBufferBuilder;

    use super::{memory_records, pool_records};
    use crate::fb;

    #[test]
    fn test_pool_records_sort_size_classes_and_preserve_empty_pools() {
        let mut builder = FlatBufferBuilder::new();
        let pools = builder.create_vector(&[fb::AllocatorPoolInfo::new(32, 1), fb::AllocatorPoolInfo::new(8, 0)]);
        let allocator = fb::AllocatorInfo::create(
            &mut builder,
            &fb::AllocatorInfoArgs {
                pools: Some(pools),
                ..Default::default()
            },
        );
        builder.finish_minimal(allocator);
        let allocator = flatbuffers::root::<fb::AllocatorInfo<'_>>(builder.finished_data()).unwrap();
        let rows = pool_records("control-plane", allocator);
        assert_eq!(2, rows.len());
        assert_eq!("0", rows[0].fields[1].value);
        assert_eq!("1", rows[1].fields[1].value);
    }

    #[test]
    fn test_memory_records_show_contexts_and_size_classes_only_with_details() {
        let mut builder = FlatBufferBuilder::new();
        let name = builder.create_string("child");
        let node = fb::MemoryNode::create(
            &mut builder,
            &fb::MemoryNodeArgs {
                name: Some(name),
                parent_idx: u32::MAX,
                balloc_size: 42,
                ..Default::default()
            },
        );
        let tree = builder.create_vector(&[node]);
        let memory = fb::CPMemoryInfo::create(
            &mut builder,
            &fb::CPMemoryInfoArgs {
                free_bytes: 12,
                memory_tree: Some(tree),
            },
        );
        let pools = builder.create_vector(&[fb::AllocatorPoolInfo::new(8, 0)]);
        let allocator = fb::AllocatorInfo::create(
            &mut builder,
            &fb::AllocatorInfoArgs {
                pools: Some(pools),
                ..Default::default()
            },
        );
        let info = fb::InstanceInfo::create(
            &mut builder,
            &fb::InstanceInfoArgs {
                cp_memory: Some(memory),
                cp_allocator: Some(allocator),
                ..Default::default()
            },
        );
        builder.finish_minimal(info);
        let info = flatbuffers::root::<fb::InstanceInfo<'_>>(builder.finished_data()).unwrap();
        let summary = memory_records(info, false, false);
        assert_eq!(2, summary.len());
        assert!(summary.iter().all(|row| !row.tree && row.kind != "pool"));
        let detailed = memory_records(info, true, false);
        assert!(detailed.iter().any(|row| row.tree && row.name == "child"));
        assert!(detailed.iter().any(|row| row.kind == "pool"));
    }
}
