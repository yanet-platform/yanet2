//! Read RPCs from the same schema that flatc uses to generate the tables.

use core::{error::Error, fmt::Write};
use std::{
    collections::{BTreeMap, BTreeSet},
    env, fs,
    path::{Path, PathBuf},
    process::Command,
};

use flatbuffers_reflection::reflection::{BaseType, RPCCall, Schema, root_as_schema};
use heck::{ToSnakeCase, ToUpperCamelCase};

use crate::generator::{ClientGenerator, Method};

/// A single entry schema and its transitive includes.
pub struct FlatBuffers {
    root: PathBuf,
    schema: PathBuf,
    runtime: &'static str,
    serialize: &'static [&'static str],
    serialize_bytes: Option<&'static str>,
    extern_paths: BTreeMap<&'static str, &'static str>,
}

/// Starts a build from a schema relative to the repository root.
///
/// Include `<stem>_client.rs` from Cargo's output directory to get both
/// the table modules and the clients.
pub fn flatbuffers(root: impl AsRef<Path>, schema: &str) -> FlatBuffers {
    FlatBuffers {
        root: root.as_ref().to_owned(),
        schema: root.as_ref().join(schema),
        runtime: "::ync::rpc",
        serialize: &[],
        serialize_bytes: None,
        extern_paths: BTreeMap::new(),
    }
}

impl FlatBuffers {
    /// Sets the runtime path for crates below `ync`.
    pub fn runtime(self, runtime: &'static str) -> Self {
        Self { runtime, ..self }
    }

    /// Enables JSON output from the named roots and their nested tables and
    /// structs. Use fully qualified schema names.
    ///
    /// The client crate supplies serde, the FlatBuffers serialize feature and
    /// any enum mappings. Networks, IP addresses and MAC addresses marked
    /// for YAML string input need a client-provided string serializer.
    /// Absent tables serialize as null. Absent vectors and strings default
    /// to empty values. Optional strings marked `json_omit_empty` are
    /// omitted when absent or empty.
    pub fn serialize(self, roots: &'static [&'static str]) -> Self {
        Self { serialize: roots, ..self }
    }

    /// Applies a client encoder to byte vectors in the selected JSON roots.
    pub fn serialize_bytes(self, encoder: &'static str) -> Self {
        Self {
            serialize_bytes: Some(encoder),
            ..self
        }
    }

    /// Uses an existing Rust module for RPC roots in the given namespace.
    ///
    /// The defining crate provides the response table implementation. Nested
    /// fields still use the table types generated together by flatc.
    pub fn extern_path(mut self, namespace: &'static str, module: &'static str) -> Self {
        self.extern_paths.insert(namespace, module);
        self
    }

    fn external_root(&self, name: &str) -> Option<String> {
        let (namespace, table) = name.rsplit_once('.')?;
        let module = self.extern_paths.get(namespace)?;
        Some(format!("{module}::{table}"))
    }

    pub fn compile(self) -> Result<(), Box<dyn Error>> {
        self.compile_to(Path::new(&env::var_os("OUT_DIR").ok_or("missing OUT_DIR")?))
    }

    fn compile_to(&self, out: &Path) -> Result<(), Box<dyn Error>> {
        let version = self.root.join("common/commonfb/flatc-version");
        println!("cargo::rerun-if-changed={}", version.display());
        let version = fs::read_to_string(version)?;
        let output = Command::new("flatc").arg("--version").output()?;
        if !output.status.success()
            || String::from_utf8_lossy(&output.stdout).trim() != format!("flatc version {}", version.trim())
        {
            return Err(format!("expected flatc {}", version.trim()).into());
        }

        let status = Command::new("flatc")
            .args([
                "--rust",
                "--gen-all",
                "--gen-onefile",
                "-b",
                "--schema",
                "--bfbs-builtins",
            ])
            .args(["--bfbs-absolute-paths", "--bfbs-filenames"])
            .arg(&self.root)
            .arg("-I")
            .arg(&self.root)
            .arg("-o")
            .arg(out)
            .arg(&self.schema)
            .status()?;
        if !status.success() {
            return Err(format!("flatc failed for {} with {status}", self.schema.display()).into());
        }

        let stem = self
            .schema
            .file_stem()
            .and_then(|s| s.to_str())
            .ok_or("invalid schema name")?;
        let bytes = fs::read(out.join(format!("{stem}.bfbs")))?;
        let schema = root_as_schema(&bytes)?;
        let runtime = self.runtime;
        strict_verifiers(schema, &out.join(format!("{stem}_generated.rs")), runtime)?;
        for file in schema.fbs_files().ok_or("missing schema dependencies")? {
            println!("cargo::rerun-if-changed={}", file.filename());
        }

        let generator = ClientGenerator::new(runtime);
        let mut buf = format!(
            "#[allow(clippy::derivable_impls, clippy::extra_unused_lifetimes, clippy::missing_safety_doc)]\n\
             mod generated {{ include!(\"{stem}_generated.rs\"); }}\n\
             pub use generated::*;\n"
        );
        serializers(schema, self.serialize, self.serialize_bytes, &mut buf)?;
        let mut responses = BTreeSet::new();
        for service in schema.services().into_iter().flatten() {
            let name = service.name();
            let rust_name = name.rsplit('.').next().unwrap().to_upper_camel_case();
            let mut methods = Vec::new();
            for call in service.calls().into_iter().flatten() {
                let (client_streaming, server_streaming) = streaming(call)?;
                let request = call.request().name();
                let request = self
                    .external_root(request)
                    .unwrap_or_else(|| format!("super::{}", table_path(request)));
                let response = call.response().name();
                let response = self.external_root(response).unwrap_or_else(|| {
                    let table = table_path(response);
                    let path = format!("super::{table}");
                    responses.insert(table);
                    path
                });
                methods.push(Method {
                    wire_name: call.name(),
                    name: call.name().to_snake_case(),
                    request: format!("{runtime}::FlatRequest<{request}<'static>>"),
                    response: format!("{runtime}::FlatResponse<{response}<'static>>"),
                    client_streaming,
                    server_streaming,
                    docs: &[],
                });
            }
            generator.write(name, &rust_name, &[], methods, &mut buf)?;
        }
        for table in responses {
            writeln!(
                buf,
                "impl {runtime}::FlatTable for {table}<'static> {{ type View<'a> = {table}<'a>; }}"
            )?;
        }

        fs::write(out.join(format!("{stem}_client.rs")), buf)?;
        Ok(())
    }
}

/// Keep schema names and declaration order even when Rust escapes a field
/// name and reflection lists fields alphabetically.
fn serializers(
    schema: Schema<'_>,
    roots: &[&str],
    encode_bytes: Option<&str>,
    buf: &mut String,
) -> Result<(), Box<dyn Error>> {
    let objects = schema.objects();
    let mut pending = Vec::new();
    for &name in roots {
        let root = objects
            .iter()
            .find(|object| object.name() == name)
            .ok_or_else(|| format!("unknown FlatBuffers serialization root {name}"))?;
        pending.push(root);
    }

    let mut seen = BTreeSet::new();
    while let Some(object) = pending.pop() {
        if !seen.insert(object.name()) {
            continue;
        }
        let path = table_path(object.name());
        let name = object.name().rsplit('.').next().unwrap();
        let lifetime = if object.is_struct() { "" } else { "<'_>" };
        let mut fields: Vec<_> = object.fields().iter().filter(|field| !field.deprecated()).collect();
        fields.sort_unstable_by_key(|field| field.id());
        let binding = if fields.is_empty() { "state" } else { "mut state" };
        writeln!(
            buf,
            r#"impl ::serde::Serialize for {path}{lifetime} {{
                fn serialize<S>(&self, serializer: S) -> ::core::result::Result<S::Ok, S::Error>
                where S: ::serde::Serializer {{
                    use ::serde::ser::SerializeStruct as _;"#,
        )?;
        let mut count = fields.len().to_string();
        let mut body = String::new();
        for field in fields {
            let name = field.name();
            let accessor = if name == "type" { "type_" } else { name };
            let ty = field.type_();
            if (ty.base_type() == BaseType::Obj || ty.element() == BaseType::Obj)
                && !field.attributes().into_iter().flatten().any(|attr| {
                    matches!(
                        attr.key(),
                        "yaml_network_string" | "yaml_address_string" | "yaml_mac_string"
                    )
                })
            {
                pending.push(objects.get(ty.index() as usize));
            }
            if ty.base_type() == BaseType::String
                && !field.required()
                && field
                    .attributes()
                    .into_iter()
                    .flatten()
                    .any(|attr| attr.key() == "json_omit_empty")
            {
                let optional = format!("optional_{}", field.id());
                writeln!(
                    buf,
                    "let {optional} = self.{accessor}().filter(|value| !value.is_empty());"
                )?;
                write!(count, " - usize::from({optional}.is_none())")?;
                writeln!(
                    body,
                    "if let Some(value) = {optional} {{ state.serialize_field({name:?}, value)?; }}"
                )?;
                continue;
            }
            let default = match ty.base_type() {
                BaseType::Union => return Err(format!("cannot serialize FlatBuffers union {path}.{name}").into()),
                BaseType::String | BaseType::Vector if !field.required() => ".unwrap_or_default()",
                _ => "",
            };
            if let Some(encode) = encode_bytes
                && ty.base_type() == BaseType::Vector
                && ty.element() == BaseType::UByte
                && ty.index() == -1
            {
                writeln!(
                    body,
                    "state.serialize_field({name:?}, &{encode}(self.{accessor}(){default}.bytes()))?;"
                )?;
            } else {
                writeln!(body, "state.serialize_field({name:?}, &self.{accessor}(){default})?;")?;
            }
        }
        writeln!(buf, "let {binding} = serializer.serialize_struct({name:?}, {count})?;")?;
        writeln!(buf, "{body}state.end() }} }}")?;
    }
    Ok(())
}

/// Rejects invalid table headers, null table offsets and unknown union
/// payloads.
///
/// Flatc 26.12.11 treats a table pointing at itself and a short vtable as
/// empty, and skips unknown union tags. Tighten the generated visitors so
/// nested tables get the same checks as roots in a single traversal. Match the
/// counts against the schema to catch template changes when upgrading the
/// compiler.
fn strict_verifiers(schema: Schema<'_>, path: &Path, runtime: &str) -> Result<(), Box<dyn Error>> {
    let tables = schema.objects().iter().filter(|object| !object.is_struct()).count();
    let unions = schema
        .objects()
        .iter()
        .flat_map(|table| table.fields().iter())
        .filter(|field| !field.deprecated() && field.type_().base_type() == BaseType::Union)
        .count();
    // A strict table must be unambiguous in flatc's unqualified impl header.
    let mut limits = BTreeMap::new();
    for object in schema.objects().iter().filter(|object| !object.is_struct()) {
        let name = object.name().rsplit('.').next().unwrap();
        let limit = if object
            .attributes()
            .into_iter()
            .flatten()
            .any(|attr| attr.key() == "reject_unknown_fields")
        {
            object
                .fields()
                .iter()
                .map(|field| field.offset() + 2)
                .max()
                .unwrap_or(4)
        } else {
            u16::MAX
        };
        if let Some(previous) = limits.insert(name, limit)
            && previous != limit
        {
            return Err(format!("ambiguous FlatBuffers field limit for {name}").into());
        }
    }
    let source = fs::read_to_string(path)?;
    let mut output = String::with_capacity(source.len());
    let mut table_count = 0;
    let mut union_count = 0;
    let mut in_union = false;
    let mut limit = None;
    for line in source.lines() {
        match line.trim() {
            header if header.starts_with("impl ::flatbuffers::Verifiable for ") => {
                let name = header["impl ::flatbuffers::Verifiable for ".len()..]
                    .split('<')
                    .next()
                    .unwrap();
                limit = limits.get(name).copied();
            }
            "v.visit_table(pos)?" => {
                let max_len = limit.take().ok_or("missing FlatBuffers table verifier name")?;
                table_count += 1;
                writeln!(output, "{runtime}::verify_table_header(v, pos, {max_len})?;")?;
            }
            start if start.starts_with(".visit_union::<") => in_union = true,
            "_ => Ok(())," if in_union => {
                union_count += 1;
                in_union = false;
                output.push_str(
                    r#"_ => Err(::flatbuffers::InvalidFlatbuffer::InconsistentUnion {
                    field: "payload".into(), field_type: "unknown union tag".into(),
                    error_trace: Default::default(),
                }),
"#,
                );
                continue;
            }
            _ => {}
        }
        writeln!(output, "{line}")?;
    }
    if table_count != tables || union_count != unions || in_union {
        return Err(format!("expected flatc verifiers for {tables} tables and {unions} unions").into());
    }
    fs::write(path, output)?;
    Ok(())
}

fn streaming(call: RPCCall<'_>) -> Result<(bool, bool), Box<dyn Error>> {
    let Some(attr) = call
        .attributes()
        .into_iter()
        .flatten()
        .find(|attr| attr.key() == "streaming")
    else {
        return Ok((false, false));
    };

    match attr.value() {
        Some("server") => Ok((false, true)),
        Some("client") => Ok((true, false)),
        Some("bidi") => Ok((true, true)),
        value => Err(format!("invalid streaming attribute {value:?} on {}", call.name()).into()),
    }
}

/// Flatc splits namespace components before digits (v1 becomes v_1)
/// and leaves table names intact.
fn table_path(name: &str) -> String {
    let Some((namespace, table)) = name.rsplit_once('.') else {
        return name.to_owned();
    };
    let mut path = String::new();
    for component in namespace.split('.') {
        let mut prev = '_';
        for c in component.chars() {
            if (prev.is_ascii_lowercase() && c.is_ascii_digit())
                || ((prev.is_ascii_lowercase() || prev.is_ascii_digit()) && c.is_ascii_uppercase())
            {
                path.push('_');
            }
            path.push(c.to_ascii_lowercase());
            prev = c;
        }
        path.push_str("::");
    }
    path.push_str(table);
    path
}
