# Review host tooling

Review host: macOS, GNU Make 3.81, bash 5.3, and `/bin/dash` that accepts `test -ef` (status 0). The authorized project gate is `just dbuild`/`just dtest` (Docker); host go/meson/make runs are not verification evidence (`yanet2-extra/AGENTS.local.md`).

No bash tool in this runtime: shell access comes from `tools.tui.open_terminal` + `tools.tui.write_terminal`. Redirect output to a file under `/Users/moonug/.cache/opencode2/tmp/opencode/` and read it with the `read` tool - the `read` tool cannot open `/tmp`. The terminal occasionally stops accepting commands; sending a lone Ctrl-C then one simple command recovers it. `search()` finds no bash alternative.

Throwaway `meson setup`/`configure` probes in a scratch dir (not the product `build/`) are tool-semantics checks, not host build/test routes.
