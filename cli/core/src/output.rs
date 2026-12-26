//! Process-global output context and reporting facade.
//!
//! The shared lifecycle installs one backend after parsing CLI flags. Reports
//! read that state, so callers never thread an output reference through their
//! signatures. Each CLI implements [`Format`] for its supported choices;
//! [`CommonFormat`] provides the usual human and JSON pair.

use core::fmt::{self, Arguments, Display, Formatter};
use std::{
    io::{self, IsTerminal},
    sync::OnceLock,
};

use colored::{Color, Colorize};
use erased_serde::Serialize as ErasedSerialize;
use serde::Serialize;

#[cfg(unix)]
use crate::pager::Pager;
use crate::{
    display,
    errors::{Error, ErrorKind},
    logging,
    progress::Progress,
};

/// A user-selectable output format that knows how to build its backend.
///
/// Each CLI declares an enum of supported formats and implements this
/// trait once. `init` then accepts any `F: Format`, so the format-to-
/// backend mapping lives in one place.
pub trait Format {
    /// Construct the `Output` backend for this format choice.
    fn build(self) -> Box<dyn Output>;
}

/// Trait implemented by all output backends.
///
/// Backends are constructed by [`Format::build`] and installed by [`init`].
/// The free-function facade ([`success`], [`failure`], [`data`]) then
/// delegates to the installed instance.
pub trait Output: Send + Sync {
    /// Report a successful mutating operation.
    fn success(&self, action: &str, message: Arguments);

    /// Report a CLI error.
    fn failure(&self, err: &Error);

    /// Output result data.
    ///
    /// An implementation must not call both `payload` and `render`. It may
    /// call either one, or neither. Passing both sides as closures rather
    /// than as values, and honouring that exclusivity, is what lets a
    /// caller hand over two shapes and pay only for the one its backend
    /// uses.
    ///
    /// The thunk's return type carries a lifetime, so the payload may
    /// borrow rather than own — `|| &response.services` and a struct of
    /// borrowed slices are both valid shapes.
    fn data<'a>(&self, payload: &dyn Fn() -> Box<dyn ErasedSerialize + 'a>, render: Box<dyn FnOnce() + 'a>);

    /// Returns `true` if this backend serializes rather than renders.
    ///
    /// [`empty`] and [`empty_with_hint`] consult this on the installed
    /// backend to skip their report on a serializing backend, so a caller
    /// outside a `data` render closure — a hand-rolled streaming command —
    /// gets the same suppression a render-closure caller already gets for
    /// free from [`JsonOutput::data`] never running `render`. Defaults to
    /// `false`; [`JsonOutput`] overrides it.
    fn serializes(&self) -> bool {
        false
    }

    /// Output result data a reader scrolls through, as [`Output::data`] unless
    /// the backend pages it.
    fn paged<'a>(&self, payload: &dyn Fn() -> Box<dyn ErasedSerialize + 'a>, render: Box<dyn FnOnce() + 'a>) {
        self.data(payload, render);
    }
}

/// Human-readable output backend.
///
/// Colors and Unicode symbols are enabled when stderr is a TTY, `NO_COLOR`
/// is not set, and the locale advertises UTF-8.
pub struct HumanOutput {
    is_colored: bool,
    #[cfg_attr(not(unix), allow(dead_code))]
    pager: bool,
}

impl HumanOutput {
    /// Detect terminal capability from the environment.
    pub fn detect() -> Self {
        Self {
            is_colored: is_colored(),
            pager: false,
        }
    }
}

impl Output for HumanOutput {
    fn success(&self, _action: &str, message: Arguments) {
        if self.is_colored {
            eprintln!("{} {message}", "[✓]".green());
        } else {
            eprintln!("[OK] {message}");
        }
    }

    fn failure(&self, err: &Error) {
        let Error(err) = err;
        let prefix = if self.is_colored {
            "[✗]".red().to_string()
        } else {
            "[ERR]".to_owned()
        };

        eprintln!("{prefix} {} failed: {}", err.action, err.message);

        if let Some(endpoint) = &err.endpoint {
            eprintln!("    endpoint:  {endpoint}");
        }

        if let Some(service) = &err.service {
            eprintln!("    service:   {service}");
        }

        if let Some(hint) = &err.hint {
            let mut lines = hint.lines();

            if let Some(first) = lines.next() {
                let label = if self.is_colored {
                    "hint:".yellow().to_string()
                } else {
                    "hint:".to_owned()
                };

                eprintln!("    {label}      {first}");

                for continuation in lines {
                    eprintln!("               {continuation}");
                }
            }
        }

        if log::log_enabled!(log::Level::Debug)
            && let (Some(code), Some(msg)) = (&err.raw_code, &err.raw_message)
        {
            eprintln!("    debug:     {code}: {msg}");
        }
    }

    fn data<'a>(&self, _payload: &dyn Fn() -> Box<dyn ErasedSerialize + 'a>, render: Box<dyn FnOnce() + 'a>) {
        render();
    }

    #[cfg(unix)]
    fn paged<'a>(&self, _payload: &dyn Fn() -> Box<dyn ErasedSerialize + 'a>, render: Box<dyn FnOnce() + 'a>) {
        // The terminal check memoizes before stdout turns into the pipe and the
        // pager keeps the terminal width, so renderers see the terminal.
        let _pager = (self.pager && stdout_is_terminal()).then(Pager::start).flatten();

        render();
    }
}

/// JSON output backend.
pub struct JsonOutput;

impl Output for JsonOutput {
    fn success(&self, action: &str, message: Arguments) {
        let message_string = format!("{message}");
        let envelope = SuccessJson {
            ok: true,
            action,
            message: &message_string,
        };
        let json = serde_json::to_string(&envelope).expect("SuccessJson serialization must not fail");

        println!("{json}");
    }

    fn failure(&self, err: &Error) {
        let Error(err) = err;
        let fallback_code = match err.kind {
            ErrorKind::ServiceUnregistered => "NotFound",
            ErrorKind::NotFound => "NotFound",
            ErrorKind::InvalidArgument => "InvalidArgument",
            ErrorKind::Auth => "Unauthenticated",
            ErrorKind::Unavailable => "Unavailable",
            ErrorKind::Rpc => "Unknown",
            ErrorKind::Connection => "Connection",
        };
        let obj = ErrorJson {
            ok: false,
            action: &err.action,
            error: ErrorDetailJson {
                code: err.raw_code.as_deref().unwrap_or(fallback_code),
                kind: err.kind.as_str(),
                message: &err.message,
                endpoint: err.endpoint.as_deref(),
                service: err.service.as_deref(),
            },
        };

        let json = serde_json::to_string(&obj).expect("ErrorJson serialization must not fail");

        println!("{json}");
    }

    fn data<'a>(&self, payload: &dyn Fn() -> Box<dyn ErasedSerialize + 'a>, _render: Box<dyn FnOnce() + 'a>) {
        let payload = payload();
        let json = serde_json::to_string(&payload).expect("payload serialization must not fail");

        println!("{json}");
    }

    fn serializes(&self) -> bool {
        true
    }
}

/// Common format set (`Human` + `Json`) ready to embed in a `clap::Args`.
///
/// CLIs that need additional formats define their own enum and
/// implement `Format` for it instead.
#[derive(Debug, Clone, Copy, PartialEq, Eq, clap::ValueEnum)]
pub enum CommonFormat {
    Human,
    Json,
}

impl Format for CommonFormat {
    fn build(self) -> Box<dyn Output> {
        match self {
            Self::Human => Box::new(HumanOutput::detect()),
            Self::Json => Box::new(JsonOutput),
        }
    }
}

/// The output format and pager switch of the global flags.
#[derive(Debug, Clone, Copy)]
pub struct GlobalFormat {
    pub format: CommonFormat,
    /// Whether a human render of [`paged`] data may start a pager.
    pub pager: bool,
}

impl Format for GlobalFormat {
    fn build(self) -> Box<dyn Output> {
        match self.format {
            CommonFormat::Human => Box::new(HumanOutput {
                pager: self.pager,
                ..HumanOutput::detect()
            }),
            CommonFormat::Json => Box::new(JsonOutput),
        }
    }
}

static OUTPUT: OnceLock<Box<dyn Output>> = OnceLock::new();

/// Initialise the logger and selected output backend.
///
/// Call exactly once before any output helper. Panics if called twice or if
/// the logger fails to install.
pub fn init<F: Format>(verbosity: u8, format: F) {
    logging::init(verbosity as usize).expect("logger init failed");
    install(format.build());
}

fn install(backend: Box<dyn Output>) {
    OUTPUT.set(backend).ok().expect("output already initialised");
    colored::control::set_override(is_colored());
}

fn current() -> &'static dyn Output {
    &**OUTPUT
        .get()
        .expect("output not initialised — call `output::init` first")
}

/// Report a successful mutating operation.
///
/// Delegates to the installed backend's [`Output::success`]; the channel
/// and shape are backend-specific.
pub fn success(action: &str, message: Arguments) {
    current().success(action, message);
}

/// Report a CLI error.
///
/// Delegates to the installed backend's [`Output::failure`]; the channel
/// and shape are backend-specific.
pub fn failure(err: &Error) {
    current().failure(err);
}

/// Output result data.
///
/// Delegates to the installed backend's [`Output::data`]. `make_payload`
/// runs only if the backend serializes, and `render` runs only if the
/// backend produces free-form output.
///
/// [`empty`] and [`empty_with_hint`] report an empty result and are
/// ordinary functions, callable from anywhere — including a hand-rolled
/// streaming command with no `render` closure at all. They consult
/// [`Output::serializes`] on the installed backend themselves before
/// printing, so a serializing backend never sees their report regardless of
/// whether the caller sits inside a `data` render closure.
pub fn data<P, MakePayload, Render>(make_payload: MakePayload, render: Render)
where
    MakePayload: Fn() -> P,
    P: Serialize,
    Render: FnOnce(),
{
    let payload = move || -> Box<dyn ErasedSerialize + '_> { Box::new(make_payload()) };

    current().data(&payload, Box::new(render));
}

/// Output result data like [`data`], paging a human render on a terminal
/// unless `--no-pager` is given.
pub fn paged<P, MakePayload, Render>(make_payload: MakePayload, render: Render)
where
    MakePayload: Fn() -> P,
    P: Serialize,
    Render: FnOnce(),
{
    let payload = move || -> Box<dyn ErasedSerialize + '_> { Box::new(make_payload()) };

    current().paged(&payload, Box::new(render));
}

/// Starts a [`Progress`] line for a human on a terminal stderr, to drop
/// before printing the data.
///
/// Verbose runs draw nothing, so the line never interleaves with log lines.
pub fn progress(message: impl Display) -> Progress {
    if current().serializes() || !io::stderr().is_terminal() || log::log_enabled!(log::Level::Debug) {
        return Progress::hidden();
    }

    Progress::start(message.to_string())
}

/// Opens a stream of rows, see [`Rows`].
pub fn rows<Header, Render>(header: Header, render: Render) -> Rows<Header, Render>
where
    Header: FnOnce(),
{
    Rows::new(current().serializes(), header, render)
}

/// Rows that leave one at a time: under a serializing backend each is one
/// JSON line, otherwise a header goes out once before the first row.
pub struct Rows<Header, Render> {
    serializes: bool,
    printed: usize,
    header: Option<Header>,
    render: Render,
}

impl<Header, Render> Rows<Header, Render>
where
    Header: FnOnce(),
{
    fn new(serializes: bool, header: Header, render: Render) -> Self {
        Self {
            serializes,
            printed: 0,
            header: Some(header),
            render,
        }
    }

    /// The row can borrow a page that is released before the next call.
    pub fn push<R>(&mut self, row: &R)
    where
        R: Serialize,
        Render: FnMut(&R),
    {
        if self.serializes {
            let json = serde_json::to_string(row).expect("row serialization must not fail");
            println!("{json}");
        } else {
            if let Some(header) = self.header.take() {
                header();
            }
            (self.render)(row);
        }

        self.printed += 1;
    }

    /// Rows pushed so far.
    pub fn printed(&self) -> usize {
        self.printed
    }

    /// Closes the stream, reporting `message` when no row was pushed.
    pub fn finish(self, message: Arguments) {
        if self.printed == 0 {
            empty(message);
        }
    }
}

/// Reports an empty result.
///
/// Suppressed when the installed backend serializes — see
/// [`Output::serializes`] for why that check lives here rather than at
/// each call site. Otherwise printed only when stdout is a terminal: a
/// redirected or piped stdout signals a script rather than a human reading
/// along, and a script gets nothing on either channel, matching the
/// precedent set by `gh`.
///
/// Writes to stderr rather than stdout, matching the
/// [`success`](Output::success)/[`failure`](Output::failure) implementations
/// on [`HumanOutput`] — the only backend `empty` ever prints under: stdout
/// stays reserved for the run's actual rows, so `cmd 2>/dev/null` silences
/// this note along with every other status line instead of leaving a
/// non-data line on stdout.
///
/// The whole line — mark and message alike — is greyed via [`dim`], unlike
/// [`HumanOutput`]'s [`success`](Output::success)/[`failure`](Output::failure),
/// which colour only the mark or the `hint:` label: here the whole line is
/// a note about the absence of payload, not the payload itself.
pub fn empty(message: Arguments) {
    if suppress_empty(current().serializes(), stdout_is_terminal()) {
        return;
    }

    print_empty_line(mark_prefix(), &message.to_string());
}

/// Reports an empty result together with the command that would create one.
///
/// See [`empty`] for the suppression rules and colour rules. The hint line
/// is indented four spaces and prefixed `hint:`, matching [`HumanOutput`]'s
/// [`failure`](Output::failure) detail-line indent (`    endpoint:` /
/// `    service:` / `    hint:`), but stays grey with the rest of the report
/// rather than picking up its yellow `hint:` label.
pub fn empty_with_hint(message: Arguments, hint: Arguments) {
    if suppress_empty(current().serializes(), stdout_is_terminal()) {
        return;
    }

    print_empty_line(mark_prefix(), &message.to_string());
    print_empty_line(HINT_PREFIX, &hint.to_string());
}

/// Prefix of the hint line: the four-space detail indent and the `hint:`
/// label.
const HINT_PREFIX: &str = "    hint: ";

/// Returns the mark prefixing an empty-result line.
///
/// The Unicode en dash when colour is enabled, an ASCII hyphen otherwise —
/// a third mark joining the `[✓]`/`[OK]` and `[✗]`/`[ERR]` fallback pairs
/// [`HumanOutput`]'s [`success`](Output::success)/[`failure`](Output::failure)
/// already use.
fn mark_prefix() -> &'static str {
    if is_colored() { "[–] " } else { "[-] " }
}

/// Returns `true` if an empty-result report should be suppressed.
///
/// `serializes` is the installed backend's [`Output::serializes`] and
/// `stdout_is_terminal` is the caller's [`stdout_is_terminal`] reading. Both
/// are backed by a `OnceLock` — the installed `OUTPUT` and the memoized TTY
/// check — so each is fixed for the life of a `cargo test` binary and can't
/// be flipped per test case. Taking them as plain `bool`s instead lifts the
/// suppression rule out as a pure predicate, letting every combination below
/// be exercised directly with no real terminal or installed backend needed.
fn suppress_empty(serializes: bool, stdout_is_terminal: bool) -> bool {
    serializes || !stdout_is_terminal
}

/// Writes one line of an empty-result report to stderr, wrapped to the
/// current stderr width with a hanging indent, and greyed via [`dim`] when
/// colour is enabled.
///
/// `prefix` is the literal lead-in before `text` — [`mark_prefix`] for the
/// mark line, [`HINT_PREFIX`] for the hint line — and its character count
/// becomes the indent for any wrapped continuation line, so a continuation
/// lines up under the first line's own text rather than under the prefix.
///
/// `text` is wrapped in its plain, undimmed form and each resulting line is
/// dimmed afterwards: [`dim`] inserts ANSI escape bytes that must never be
/// counted as display columns.
///
/// When the stderr width is unknown, or too narrow to leave room for the
/// indent, `text` is printed on one unwrapped line, exactly as before this
/// function wrapped at all.
fn print_empty_line(prefix: &str, text: &str) {
    let indent = prefix.chars().count();

    let mut lines = match display::stderr_width() {
        Some(width) if width > indent => display::wrap_words(text, width - indent),
        _ => vec![text.to_string()],
    }
    .into_iter();

    let first = lines.next().expect("wrap_words returns at least one line");
    eprintln!("{}", dim(&format!("{prefix}{first}")));

    let indent = " ".repeat(indent);
    for line in lines {
        eprintln!("{}", dim(&format!("{indent}{line}")));
    }
}

/// Returns `true` if stdout is a terminal, memoized on first call.
///
/// This is the "may I print a line that is not data?" gate for a
/// human-format renderer — the print gate for [`empty`] and
/// [`empty_with_hint`], and for any other renderer deciding whether a
/// reassurance line belongs alongside its data. A caller outside a
/// [`data`] render closure must also consult [`Output::serializes`], as
/// [`empty`] does. It is deliberately independent of [`is_colored`], which
/// reads *stderr* and also folds in `NO_COLOR` — reusing it here would make
/// `NO_COLOR=1` suppress the message outright instead of just its colour.
/// It also answers a different question than
/// [`display::terminal_width`]/[`display::stderr_width`], which assume
/// output is wanted and only report how wide it may be.
pub fn stdout_is_terminal() -> bool {
    static STDOUT_TTY: OnceLock<bool> = OnceLock::new();
    *STDOUT_TTY.get_or_init(|| std::io::stdout().is_terminal())
}

/// Returns `true` if ANSI color and Unicode prefixes should be emitted.
///
/// Detected once from the environment on first call: `NO_COLOR` unset,
/// stderr is a TTY, and the locale advertises UTF-8.
pub fn is_colored() -> bool {
    static COLORED: OnceLock<bool> = OnceLock::new();
    *COLORED.get_or_init(|| {
        let no_color = std::env::var_os("NO_COLOR").is_some();
        let is_tty = std::io::stderr().is_terminal();
        !no_color && is_tty && is_utf8_locale()
    })
}

/// Returns `text` greyed for secondary emphasis when colored output is on.
///
/// Uses the same grey as the CLI's other secondary text and degrades to the
/// plain string when `is_colored` is false, so piped or non-TTY output
/// carries no escape codes.
pub fn dim(text: &str) -> String {
    if is_colored() {
        paint_dim(text)
    } else {
        text.to_string()
    }
}

/// Paints `text` in the secondary grey, without consulting [`is_colored`].
///
/// Call this from a site that has already made its own colour decision,
/// either from an explicit `colored` flag or from an enclosing
/// [`is_colored`] branch. Everyone else should call [`dim`], which makes
/// that decision itself.
pub fn paint_dim(text: &str) -> String {
    text.truecolor(127, 127, 127).to_string()
}

/// Paints bold text after the caller has checked terminal colour support.
pub fn paint_bold(text: &str) -> String {
    text.bold().to_string()
}

/// Paints yellow text after the caller has checked terminal colour support.
pub fn paint_warning(text: &str) -> String {
    text.yellow().to_string()
}

/// Paints `text` in the green reserved for a healthy or accepted state.
pub fn paint_ok(text: &str) -> String {
    text.green().to_string()
}

/// Paints red text after the caller has checked terminal colour support.
pub fn paint_error(text: &str) -> String {
    text.red().to_string()
}

/// A colour of the CLI palette, written by [`Painted`] with the escape codes
/// of `colored` and without a string per value.
#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum Paint {
    /// The secondary grey of [`paint_dim`].
    Dim,
    /// The yellow of [`paint_warning`].
    Warning,
    /// A muted 256-colour green for an accepted state inside dense text.
    SoftOk,
    /// A muted 256-colour red for a refused state inside dense text.
    SoftError,
}

impl Paint {
    /// Wraps a value in this colour when colour is on.
    pub fn when<T>(self, colored: bool, value: T) -> Painted<T> {
        Painted::new(colored.then_some(self), value)
    }

    /// Returns the escape sequence opening this colour, built once so the
    /// truecolor fallback follows `COLORTERM` as `colored` does.
    fn prefix(self) -> &'static str {
        static PREFIXES: OnceLock<[String; 4]> = OnceLock::new();

        let prefixes = PREFIXES.get_or_init(|| {
            let open = |color: Color| format!("\x1B[{}m", color.to_fg_str());

            [
                open(Color::TrueColor { r: 127, g: 127, b: 127 }),
                open(Color::Yellow),
                open(Color::AnsiColor(108)),
                open(Color::AnsiColor(131)),
            ]
        });

        &prefixes[self as usize]
    }
}

/// A value written inside the escape codes of a [`Paint`], or plain.
#[derive(Debug, Clone, Copy)]
pub struct Painted<T> {
    paint: Option<Paint>,
    value: T,
}

impl<T> Painted<T> {
    pub fn new(paint: Option<Paint>, value: T) -> Self {
        Self { paint, value }
    }
}

impl<T: Display> Display for Painted<T> {
    fn fmt(&self, f: &mut Formatter<'_>) -> Result<(), fmt::Error> {
        let Some(paint) = self.paint else {
            return self.value.fmt(f);
        };

        f.write_str(paint.prefix())?;
        self.value.fmt(f)?;
        f.write_str("\x1B[0m")
    }
}

/// Returns `true` if the current locale advertises UTF-8 encoding.
fn is_utf8_locale() -> bool {
    for var in ["LC_ALL", "LC_CTYPE", "LANG"] {
        if let Ok(val) = std::env::var(var) {
            let upper = val.to_uppercase();

            if upper.contains("UTF-8") || upper.contains("UTF8") {
                return true;
            }
        }
    }

    false
}

#[derive(Serialize)]
struct SuccessJson<'a> {
    ok: bool,
    action: &'a str,
    message: &'a str,
}

#[derive(Serialize)]
struct ErrorJson<'a> {
    ok: bool,
    action: &'a str,
    error: ErrorDetailJson<'a>,
}

#[derive(Serialize)]
struct ErrorDetailJson<'a> {
    code: &'a str,
    kind: &'a str,
    message: &'a str,
    #[serde(skip_serializing_if = "Option::is_none")]
    endpoint: Option<&'a str>,
    #[serde(skip_serializing_if = "Option::is_none")]
    service: Option<&'a str>,
}

#[cfg(test)]
mod test {
    use core::cell::{Cell, RefCell};

    use super::*;

    #[test]
    fn test_rows_print_the_header_once_and_render_every_row_when_not_serializing() {
        let headers = Cell::new(0);
        let rendered = RefCell::new(Vec::new());
        let mut rows = Rows::new(
            false,
            || headers.set(headers.get() + 1),
            |row: &u8| rendered.borrow_mut().push(*row),
        );

        rows.push(&1);
        rows.push(&2);

        assert_eq!(2, rows.printed());
        assert_eq!(1, headers.get());
        assert_eq!(vec![1, 2], *rendered.borrow());
    }

    #[test]
    fn test_rows_borrow_each_page_for_one_call() {
        let mut rows = Rows::new(false, || {}, |line: &&str| assert_eq!("entry", *line));
        for _ in 0..2 {
            let page = String::from("entry");
            rows.push(&page.as_str());
        }
        assert_eq!(2, rows.printed());
    }

    #[test]
    fn test_rows_skip_the_header_and_the_renderer_when_serializing() {
        let rendered = Cell::new(0);
        let mut rows = Rows::new(
            true,
            || rendered.set(rendered.get() + 1),
            |_: &u8| rendered.set(rendered.get() + 1),
        );

        rows.push(&1);

        assert_eq!(1, rows.printed());
        assert_eq!(0, rendered.get());
    }

    /// Set on the re-invoked child process to select the direct-call branch
    /// below, instead of re-spawning itself again.
    const REEXEC_ENV: &str = "YANET_CLI_OUTPUT_EMPTY_REEXEC";

    /// `empty`/`empty_with_hint` write nothing to either channel when
    /// stdout is not a terminal.
    ///
    /// `cargo test` intercepts `print!`/`eprint!` above the OS file
    /// descriptor, so a plain in-process call proves nothing about the
    /// real bytes. This re-invokes the test binary as a child process: with
    /// `--nocapture` the child's real stdout/stderr reach the pipes
    /// `Command::output` captures, and those pipes make stdout a non-TTY by
    /// construction, exercising exactly the gate under test. The child's
    /// stdout still carries the test harness's own "running 1 test" /
    /// "test result: …" banner, unrelated to the function under test, so
    /// stderr — which the harness never writes to on a passing run — is
    /// the channel that proves the gate; stdout is checked only for the
    /// absence of the message text itself.
    ///
    /// The `--exact` filter is a literal copy of this test's own path, so a
    /// rename of the function or of `mod test` would make it match nothing
    /// and the child would exit successfully having run zero tests — every
    /// assertion below stays green regardless of the gate. The "running 1
    /// test" check is the positive control that catches that: it fails
    /// unless the filter actually selected this one test.
    #[test]
    fn empty_writes_nothing_when_stdout_is_not_a_tty() {
        const MESSAGE: &str = "no widgets found";
        const HINT: &str = "create one with 'widget create'";

        if std::env::var_os(REEXEC_ENV).is_some() {
            init(0, CommonFormat::Human);
            empty(format_args!("{MESSAGE}"));
            empty_with_hint(format_args!("{MESSAGE}"), format_args!("{HINT}"));
            return;
        }

        let exe = std::env::current_exe().expect("test binary path");
        let output = std::process::Command::new(exe)
            .args([
                "--exact",
                "output::test::empty_writes_nothing_when_stdout_is_not_a_tty",
                "--nocapture",
            ])
            .env(REEXEC_ENV, "1")
            .output()
            .expect("failed to re-invoke the test binary");

        assert!(output.status.success());
        assert!(output.stderr.is_empty());

        let stdout = String::from_utf8(output.stdout).expect("child stdout must be UTF-8");
        assert!(stdout.contains("running 1 test"));
        assert!(!stdout.contains(MESSAGE));
        assert!(!stdout.contains(HINT));
    }

    #[test]
    fn suppress_empty_is_true_for_a_serializing_backend_even_on_a_terminal() {
        assert!(suppress_empty(true, true));
    }

    #[test]
    fn suppress_empty_is_false_only_for_a_non_serializing_backend_on_a_terminal() {
        assert!(!suppress_empty(false, true));
        assert!(suppress_empty(false, false));
        assert!(suppress_empty(true, false));
    }
}
