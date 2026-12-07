# BMad

YANET2 tracks BMad Core and BMM 6.11.0 for Claude Code, Codex, and OpenCode. Start with the `bmad-help` skill.

`config.user.toml` and `_bmad-output` are intentionally ignored. Point `_bmad-output` at the team's access-controlled artifact store before working with shared planning artifacts.

## Communication language

BMad defaults to English. For a different conversation language, set
`[core]` and `communication_language = "Russian"` in the ignored
`_bmad/custom/config.user.toml`. Leave `document_output_language` unset in
that file to keep documents in English.

From the project checkout, get the effective language with:

```bash
uv run _bmad/scripts/resolve_config.py --project-root "$PWD" --key core.communication_language
```

For skills that still use the YAML settings, use `core.communication_language`
from this resolver instead of the YAML language. If the resolver fails or
the key is absent, use English. Keep the other YAML settings unchanged.
